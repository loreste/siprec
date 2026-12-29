package cdr

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"siprec-server/pkg/database"
	"siprec-server/pkg/siprec"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// Store is the persistence the CDR service needs; *database.Repository
// satisfies it. Each method is one transaction and must be idempotent, since
// the async writer retries it after transient failures.
type Store interface {
	StartCall(ctx context.Context, session *database.Session, participants []*database.Participant) error
	UpdateCall(ctx context.Context, sessionID string, participantCount int, newParticipants []*database.Participant) error
	FinishCall(ctx context.Context, session *database.Session, streams []*database.Stream, cdr *database.CDR) error
}

// SessionInfo describes a new recording session at INVITE time.
type SessionInfo struct {
	RecordingSessionID string // from rs-metadata; the key for all later calls
	CallID             string // SIP Call-ID
	RemoteAddr         string // "host:port" of the SRC
	LocalAddr          string // "host:port" the INVITE arrived on, if known
	Transport          string
	MetadataXML        []byte
	SDP                []byte
	Participants       []siprec.Participant
	// CallingParticipantID is the participant ID known to be the caller,
	// e.g. from Oracle's callingParty extension. Optional.
	CallingParticipantID string
	StartTime            time.Time
}

// StreamInfo describes one recorded leg at teardown.
type StreamInfo struct {
	StreamID      string // per-stream ID "<Call-ID>_<label>"
	Label         string
	RecordingPath string
	Codec         string
	SampleRate    int
	Channels      int
	StartTime     time.Time // first RTP packet; zero if unknown
}

// activeCall is the in-memory state of a call between INVITE and BYE.
type activeCall struct {
	cdr          *database.CDR
	participants []*database.Participant // as persisted (PII-redacted)
	seen         map[string]bool         // participant IDs already persisted
	streams      []StreamInfo
}

// StartSession opens the in-memory CDR for a call and queues the sessions
// row and initial participants for the database. It never blocks on the
// database.
func (c *CDRService) StartSession(info SessionInfo) error {
	if info.RecordingSessionID == "" {
		return fmt.Errorf("recording session ID is required")
	}
	start := info.StartTime
	if start.IsZero() {
		start = time.Now()
	}
	start = start.UTC()

	c.mutex.Lock()
	defer c.mutex.Unlock()

	if _, exists := c.activeCDRs[info.RecordingSessionID]; exists {
		return fmt.Errorf("CDR already active for session: %s", info.RecordingSessionID)
	}

	sessionUUID := uuid.NewString()
	transport := strings.ToLower(strings.TrimSpace(info.Transport))
	sourceIP, sourcePort := splitAddr(info.RemoteAddr)
	localIP, localPort := splitAddr(info.LocalAddr)

	seen := map[string]bool{}
	participants := c.toDBParticipants(info.Participants, info.CallingParticipantID, start, seen)

	call := &activeCall{
		cdr: &database.CDR{
			ID:               uuid.NewString(),
			SessionID:        sessionUUID,
			NodeID:           c.nodeID,
			CallID:           info.CallID,
			StartTime:        start,
			Transport:        transport,
			SourceIP:         sourceIP,
			ParticipantCount: len(info.Participants),
			Status:           "active",
			CreatedAt:        start,
			UpdatedAt:        start,
		},
		participants: participants,
		seen:         seen,
	}
	c.activeCDRs[info.RecordingSessionID] = call

	c.logger.WithFields(logrus.Fields{
		"session_id": info.RecordingSessionID,
		"call_id":    info.CallID,
		"db_session": sessionUUID,
	}).Info("CDR session started")

	if c.writer == nil {
		return nil
	}

	session := &database.Session{
		ID:           sessionUUID,
		NodeID:       c.nodeID,
		CallID:       info.CallID,
		SessionID:    info.RecordingSessionID,
		Status:       "active",
		Transport:    transport,
		SourceIP:     sourceIP,
		SourcePort:   sourcePort,
		LocalIP:      localIP,
		LocalPort:    localPort,
		StartTime:    start,
		Participants: len(info.Participants),
	}
	if c.storeRawMetadata {
		if len(info.MetadataXML) > 0 {
			xml := c.redactPII(string(info.MetadataXML))
			session.MetadataXML = &xml
		}
		if len(info.SDP) > 0 {
			sdp := string(info.SDP)
			session.SDP = &sdp
		}
	}
	toInsert := cloneParticipants(participants)

	c.writer.enqueue(writeOp{
		kind:      opStartCall,
		sessionID: sessionUUID,
		root:      true,
		run: func(ctx context.Context, s Store) error {
			return s.StartCall(ctx, session, toInsert)
		},
	})
	return nil
}

// SyncParticipants records a refreshed participant list (re-INVITE/UPDATE):
// it updates the participant count and persists participants not seen before.
func (c *CDRService) SyncParticipants(recordingSessionID string, participants []siprec.Participant, callingParticipantID string) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	call, ok := c.activeCDRs[recordingSessionID]
	if !ok {
		return fmt.Errorf("CDR not found for session: %s", recordingSessionID)
	}

	added := c.toDBParticipants(participants, callingParticipantID, time.Now().UTC(), call.seen)
	call.participants = append(call.participants, added...)
	call.cdr.ParticipantCount = len(participants)
	call.cdr.UpdatedAt = time.Now()

	if c.writer == nil {
		return nil
	}
	sessionUUID := call.cdr.SessionID
	count := len(participants)
	toInsert := cloneParticipants(added)
	c.writer.enqueue(writeOp{
		kind:      opUpdateCall,
		sessionID: sessionUUID,
		run: func(ctx context.Context, s Store) error {
			return s.UpdateCall(ctx, sessionUUID, count, toInsert)
		},
	})
	return nil
}

// SetStreams attaches the recorded legs to the active call; they are
// persisted by EndSession.
func (c *CDRService) SetStreams(recordingSessionID string, streams []StreamInfo) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	call, ok := c.activeCDRs[recordingSessionID]
	if !ok {
		return fmt.Errorf("CDR not found for session: %s", recordingSessionID)
	}
	call.streams = append([]StreamInfo(nil), streams...)
	return nil
}

// EndSession finalizes the call's CDR and queues the streams, the final
// session state and the CDR as one transaction. The in-memory CDR is always
// released, whatever happens to the database write.
func (c *CDRService) EndSession(sessionID string, status string, errorMessage *string) error {
	c.mutex.Lock()
	call, exists := c.activeCDRs[sessionID]
	if exists {
		delete(c.activeCDRs, sessionID)
		// Close no longer sees this call, so it must wait for finish below
		// before it closes the writer. finish touches the disk, so it runs
		// outside the mutex.
		c.ending.Add(1)
		defer c.ending.Done()
	}
	c.mutex.Unlock()

	if !exists {
		return fmt.Errorf("CDR not found for session: %s", sessionID)
	}
	c.finish(sessionID, call, status, status, errorMessage, 0)
	return nil
}

// finish builds the final rows for a call that is no longer in activeCDRs
// (so no other goroutine touches it) and queues them. wait > 0 allows
// waiting that long for queue space (shutdown only); 0 never blocks.
func (c *CDRService) finish(recordingSessionID string, call *activeCall, cdrStatus, sessionStatus string, errorMessage *string, wait time.Duration) {
	now := time.Now().UTC()
	cdr := call.cdr
	cdr.EndTime = &now
	duration := int64(now.Sub(cdr.StartTime).Seconds())
	if duration < 0 {
		duration = 0
	}
	cdr.Duration = &duration
	cdr.Status = cdrStatus
	cdr.ErrorMessage = errorMessage
	cdr.UpdatedAt = now

	streams := make([]*database.Stream, 0, len(call.streams))
	for _, si := range call.streams {
		streams = append(streams, toDBStream(si, cdr.StartTime, now))
	}
	if cdr.StreamCount < len(streams) {
		cdr.StreamCount = len(streams)
	}
	if cdr.RecordingPath == "" && len(call.streams) > 0 {
		cdr.RecordingPath = call.streams[0].RecordingPath
	}
	if cdr.Codec == nil && len(call.streams) > 0 && call.streams[0].Codec != "" {
		codec := call.streams[0].Codec
		cdr.Codec = &codec
	}
	if cdr.SampleRate == nil && len(call.streams) > 0 && call.streams[0].SampleRate > 0 {
		rate := call.streams[0].SampleRate
		cdr.SampleRate = &rate
	}
	if cdr.CallerID == nil {
		cdr.CallerID = partyID(call.participants, "caller")
	}
	if cdr.CalleeID == nil {
		cdr.CalleeID = partyID(call.participants, "callee")
	}
	if cdr.RecordingPath != "" {
		if info, err := os.Stat(cdr.RecordingPath); err == nil {
			size := info.Size()
			cdr.RecordingSize = &size
		}
	}

	c.logger.WithFields(logrus.Fields{
		"session_id":     recordingSessionID,
		"cdr_id":         cdr.ID,
		"duration":       duration,
		"status":         cdrStatus,
		"streams":        len(streams),
		"recording_size": cdr.RecordingSize,
	}).Info("CDR session ended")

	if c.writer == nil {
		c.logger.WithField("session_id", recordingSessionID).Debug("Database not configured, CDR not persisted")
		return
	}

	session := &database.Session{
		ID:            cdr.SessionID,
		Status:        sessionStatus,
		EndTime:       &now,
		Duration:      &duration,
		RecordingPath: cdr.RecordingPath,
		Participants:  cdr.ParticipantCount,
	}
	c.writer.enqueueWait(writeOp{
		kind:      opFinishCall,
		sessionID: cdr.SessionID,
		final:     true,
		run: func(ctx context.Context, s Store) error {
			return s.FinishCall(ctx, session, streams, cdr)
		},
		onErased: func() { c.discardRecordings(cdr, streams) },
	}, wait)
}

// discardRecordings hands the recordings of a call that was erased before
// this final write to the erased-call handler: the erase could not know about
// these files, and no row refers to them.
func (c *CDRService) discardRecordings(cdr *database.CDR, streams []*database.Stream) {
	seen := map[string]bool{"": true}
	var paths []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	add(cdr.RecordingPath)
	for _, s := range streams {
		if s.RecordingPath != nil {
			add(*s.RecordingPath)
		}
	}
	if len(paths) == 0 {
		return
	}

	c.mutex.RLock()
	handler := c.erasedCallHandler
	c.mutex.RUnlock()
	if handler == nil {
		c.logger.WithFields(logrus.Fields{"call_id": cdr.CallID, "paths": paths}).
			Warn("Call was erased but GDPR support is disabled on this node; delete its recordings manually")
		return
	}
	handler(cdr.CallID, paths)
}

// toDBParticipants converts rs-metadata participants that are not yet in
// seen, marking them as seen. Names and AORs go through PII redaction.
// The caller must hold c.mutex.
func (c *CDRService) toDBParticipants(ps []siprec.Participant, callingID string, now time.Time, seen map[string]bool) []*database.Participant {
	roles := participantRoles(ps, callingID)
	var out []*database.Participant
	for i, p := range ps {
		pid := participantKey(p, i)
		if seen[pid] {
			continue
		}
		seen[pid] = true

		dp := &database.Participant{
			ID:            uuid.NewString(),
			ParticipantID: pid,
			Type:          roles[i],
			JoinTime:      now,
		}
		if !p.JoinTime.IsZero() {
			dp.JoinTime = p.JoinTime.UTC()
		}
		if !p.LeaveTime.IsZero() {
			lt := p.LeaveTime.UTC()
			dp.LeaveTime = &lt
		}
		if v := firstNonEmpty(p.DisplayName, p.Name); v != "" {
			v = c.redactPII(v)
			dp.DisplayName = &v
		}
		if p.Name != "" {
			v := c.redactPII(p.Name)
			dp.NameID = &v
		}
		for _, cid := range p.CommunicationIDs {
			if cid.Value != "" {
				v := c.redactPII(cid.Value)
				dp.AOR = &v
				break
			}
		}
		if len(p.MediaStreams) > 0 {
			v := strings.Join(p.MediaStreams, ",")
			dp.StreamID = &v
		}
		out = append(out, dp)
	}
	return out
}

// participantRoles classifies participants as caller, callee or unknown.
// Only explicit signals are used: the CallingParty/CalledParty flags, a
// known calling participant ID (Oracle callingParty extension), or the
// participant synthesized from X-Calling-Participant. When the caller is
// known in a two-party call, the other party is the callee. Participant
// order in rs-metadata is NOT used: vendors differ (Avaya lists the agent
// first, Cisco the caller).
func participantRoles(ps []siprec.Participant, callingID string) []string {
	roles := make([]string, len(ps))
	callerIdx := -1
	for i, p := range ps {
		switch {
		case p.CallingParty,
			callingID != "" && p.ID == callingID,
			p.ID == siprec.CallingParticipantID:
			roles[i] = "caller"
			if callerIdx < 0 {
				callerIdx = i
			}
		case p.CalledParty:
			roles[i] = "callee"
		default:
			roles[i] = "unknown"
		}
	}
	if callerIdx >= 0 && len(ps) == 2 {
		other := 1 - callerIdx
		if roles[other] == "unknown" {
			roles[other] = "callee"
		}
	}
	return roles
}

func participantKey(p siprec.Participant, idx int) string {
	if id := strings.TrimSpace(p.ID); id != "" {
		return id
	}
	return "participant-" + strconv.Itoa(idx+1)
}

// partyID returns the AOR (or display name) of the first participant with role.
func partyID(ps []*database.Participant, role string) *string {
	for _, p := range ps {
		if p.Type != role {
			continue
		}
		if p.AOR != nil {
			v := *p.AOR
			return &v
		}
		if p.DisplayName != nil {
			v := *p.DisplayName
			return &v
		}
	}
	return nil
}

func toDBStream(si StreamInfo, callStart, end time.Time) *database.Stream {
	s := &database.Stream{
		ID:        uuid.NewString(),
		StreamID:  si.StreamID,
		Label:     si.Label,
		StartTime: callStart,
		EndTime:   &end,
	}
	if !si.StartTime.IsZero() {
		s.StartTime = si.StartTime.UTC()
	}
	if s.Label == "" {
		s.Label = si.StreamID
	}
	if si.Codec != "" {
		v := si.Codec
		s.Codec = &v
	}
	if si.SampleRate > 0 {
		v := si.SampleRate
		s.SampleRate = &v
	}
	if si.Channels > 0 {
		v := si.Channels
		s.Channels = &v
	}
	if si.RecordingPath != "" {
		v := si.RecordingPath
		s.RecordingPath = &v
	}
	return s
}

func cloneParticipants(ps []*database.Participant) []*database.Participant {
	out := make([]*database.Participant, len(ps))
	for i, p := range ps {
		cp := *p
		out[i] = &cp
	}
	return out
}

// splitAddr splits "host:port"; a bare host is returned with port 0.
func splitAddr(addr string) (string, int) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", 0
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.Trim(addr, "[]"), 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		port = 0
	}
	return host, port
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
