package cdr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"siprec-server/pkg/database"
	"siprec-server/pkg/pii"
	"siprec-server/pkg/siprec"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStore records every successful call and can inject failures or block.
type fakeStore struct {
	mu       sync.Mutex
	calls    []string
	sessions map[string]*database.Session
	parts    map[string][]*database.Participant
	streams  map[string][]*database.Stream
	cdrs     map[string]*database.CDR
	counts   map[string]int

	// failures are returned, in order, by the next calls (any method).
	failures []error
	attempts int
	// block, when non-nil, makes every call wait until it is closed.
	block chan struct{}
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		sessions: map[string]*database.Session{},
		parts:    map[string][]*database.Participant{},
		streams:  map[string][]*database.Stream{},
		cdrs:     map[string]*database.CDR{},
		counts:   map[string]int{},
	}
}

func (f *fakeStore) enter(ctx context.Context) error {
	f.mu.Lock()
	block := f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if len(f.failures) > 0 {
		err := f.failures[0]
		f.failures = f.failures[1:]
		return err
	}
	return nil
}

func (f *fakeStore) StartCall(ctx context.Context, s *database.Session, ps []*database.Participant) error {
	if err := f.enter(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, opStartCall)
	f.sessions[s.ID] = s
	f.parts[s.ID] = append(f.parts[s.ID], ps...)
	return nil
}

func (f *fakeStore) UpdateCall(ctx context.Context, id string, n int, ps []*database.Participant) error {
	if err := f.enter(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, opUpdateCall)
	f.counts[id] = n
	f.parts[id] = append(f.parts[id], ps...)
	return nil
}

func (f *fakeStore) FinishCall(ctx context.Context, s *database.Session, st []*database.Stream, c *database.CDR) error {
	if err := f.enter(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, opFinishCall)
	if prev, ok := f.sessions[s.ID]; ok {
		prev.Status, prev.EndTime, prev.Duration, prev.RecordingPath = s.Status, s.EndTime, s.Duration, s.RecordingPath
	}
	f.streams[s.ID] = st
	f.cdrs[s.ID] = c
	return nil
}

func (f *fakeStore) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func quietLogger() *logrus.Logger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

func newTestService(store Store, queue, workers int) *CDRService {
	svc := NewCDRService(store, CDRConfig{
		NodeID:           "node-a",
		WriteQueueSize:   queue,
		WriteWorkers:     workers,
		WriteTimeout:     2 * time.Second,
		DrainTimeout:     2 * time.Second,
		StoreRawMetadata: true,
	}, quietLogger())
	if svc.writer != nil {
		svc.writer.backoffMin = time.Millisecond
		svc.writer.backoffMax = 5 * time.Millisecond
	}
	return svc
}

func twoParties() []siprec.Participant {
	return []siprec.Participant{
		{ID: "agent", Name: "Agent 1234", CommunicationIDs: []siprec.CommunicationID{{Value: "sip:1234@pbx.example.com"}}, MediaStreams: []string{"s1"}},
		{ID: "customer", DisplayName: "Customer", CommunicationIDs: []siprec.CommunicationID{{Value: "tel:+15551234567"}}, MediaStreams: []string{"s2"}},
	}
}

func startInfo(recID string) SessionInfo {
	return SessionInfo{
		RecordingSessionID: recID,
		CallID:             "call-" + recID + "@sbc",
		RemoteAddr:         "192.0.2.10:5070",
		LocalAddr:          "[2001:db8::1]:5060",
		Transport:          "TLS",
		MetadataXML:        []byte("<recording/>"),
		SDP:                []byte("v=0"),
		Participants:       twoParties(),
		StartTime:          time.Now().Add(-90 * time.Second),
	}
}

func TestLifecyclePersistsWholeCallInOrder(t *testing.T) {
	store := newFakeStore()
	svc := newTestService(store, 100, 1)

	dir := t.TempDir()
	leg0 := filepath.Join(dir, "call1leg0.wav")
	require.NoError(t, os.WriteFile(leg0, make([]byte, 1234), 0o600))

	info := startInfo("rec1")
	info.CallingParticipantID = "customer"
	require.NoError(t, svc.StartSession(info))

	ucid := "ucid-1"
	require.NoError(t, svc.UpdateSession("rec1", CDRUpdate{UCID: &ucid}))

	more := append(twoParties(), siprec.Participant{ID: "supervisor", Name: "Sup"})
	require.NoError(t, svc.SyncParticipants("rec1", more, "customer"))

	require.NoError(t, svc.SetStreams("rec1", []StreamInfo{
		{StreamID: info.CallID + "_leg0", Label: "leg0", RecordingPath: leg0, Codec: "PCMU", SampleRate: 8000, Channels: 1},
		{StreamID: info.CallID + "_leg1", Label: "leg1", RecordingPath: filepath.Join(dir, "call1leg1.wav")},
	}))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	svc.Close()

	assert.Equal(t, []string{opStartCall, opUpdateCall, opFinishCall}, store.snapshot())
	require.Len(t, store.sessions, 1)

	var sess *database.Session
	for _, s := range store.sessions {
		sess = s
	}
	assert.Equal(t, "node-a", sess.NodeID)
	assert.Equal(t, "rec1", sess.SessionID)
	assert.Equal(t, info.CallID, sess.CallID)
	assert.Equal(t, "tls", sess.Transport, "transport is lowercased")
	assert.Equal(t, "192.0.2.10", sess.SourceIP)
	assert.Equal(t, 5070, sess.SourcePort)
	assert.Equal(t, "2001:db8::1", sess.LocalIP)
	assert.Equal(t, 5060, sess.LocalPort)
	require.NotNil(t, sess.MetadataXML)
	assert.Equal(t, "<recording/>", *sess.MetadataXML)
	assert.Equal(t, "completed", sess.Status)
	assert.Equal(t, leg0, sess.RecordingPath, "first leg when there is no combined file")
	require.NotNil(t, sess.Duration)
	assert.GreaterOrEqual(t, *sess.Duration, int64(89))

	parts := store.parts[sess.ID]
	require.Len(t, parts, 3, "the supervisor added by re-INVITE is inserted once")
	byID := map[string]*database.Participant{}
	for _, p := range parts {
		byID[p.ParticipantID] = p
	}
	assert.Equal(t, "callee", byID["agent"].Type)
	assert.Equal(t, "caller", byID["customer"].Type)
	assert.Equal(t, "unknown", byID["supervisor"].Type)
	assert.Equal(t, "Agent 1234", *byID["agent"].DisplayName, "falls back to Name")
	assert.Equal(t, "sip:1234@pbx.example.com", *byID["agent"].AOR)
	assert.Equal(t, 3, store.counts[sess.ID])

	streams := store.streams[sess.ID]
	require.Len(t, streams, 2)
	assert.Equal(t, info.CallID+"_leg0", streams[0].StreamID)
	assert.Equal(t, leg0, *streams[0].RecordingPath)
	assert.Equal(t, "PCMU", *streams[0].Codec)

	c := store.cdrs[sess.ID]
	require.NotNil(t, c)
	assert.Equal(t, sess.ID, c.SessionID, "cdr.session_id is the sessions UUID, not the recording ID")
	assert.Equal(t, "node-a", c.NodeID)
	assert.Equal(t, "completed", c.Status)
	assert.Equal(t, "tel:+15551234567", *c.CallerID)
	assert.Equal(t, "sip:1234@pbx.example.com", *c.CalleeID)
	assert.Equal(t, "ucid-1", *c.UCID)
	assert.Equal(t, 3, c.ParticipantCount)
	assert.Equal(t, 2, c.StreamCount)
	require.NotNil(t, c.RecordingSize)
	assert.EqualValues(t, 1234, *c.RecordingSize)
	assert.Equal(t, "PCMU", *c.Codec)
}

func TestCombinedRecordingPathWins(t *testing.T) {
	store := newFakeStore()
	svc := newTestService(store, 10, 1)
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	combined := "/rec/call1.wav"
	require.NoError(t, svc.UpdateSession("rec1", CDRUpdate{RecordingPath: &combined}))
	require.NoError(t, svc.SetStreams("rec1", []StreamInfo{{StreamID: "c_leg0", RecordingPath: "/rec/leg0.wav"}}))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	svc.Close()

	for id, c := range store.cdrs {
		assert.Equal(t, combined, c.RecordingPath)
		assert.Equal(t, combined, store.sessions[id].RecordingPath)
	}
}

func TestRolesWithoutExplicitSignalStayUnknown(t *testing.T) {
	store := newFakeStore()
	svc := newTestService(store, 10, 1)
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	svc.Close()

	for id, ps := range store.parts {
		for _, p := range ps {
			assert.Equal(t, "unknown", p.Type, "participant order must not be taken as caller/callee")
		}
		assert.Nil(t, store.cdrs[id].CallerID)
		assert.Nil(t, store.cdrs[id].CalleeID)
	}
}

func TestParticipantRoles(t *testing.T) {
	ps := []siprec.Participant{{ID: siprec.CallingParticipantID}, {ID: "x"}}
	assert.Equal(t, []string{"caller", "callee"}, participantRoles(ps, ""))

	ps = []siprec.Participant{{ID: "a"}, {ID: "b", CalledParty: true}, {ID: "c", CallingParty: true}}
	assert.Equal(t, []string{"unknown", "callee", "caller"}, participantRoles(ps, ""))

	ps = []siprec.Participant{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	assert.Equal(t, []string{"unknown", "caller", "unknown"}, participantRoles(ps, "b"),
		"with more than two parties the callee is not inferred")
}

func TestPIIRedactionAppliesToPersistedIdentities(t *testing.T) {
	store := newFakeStore()
	svc := newTestService(store, 10, 1)
	detector, err := pii.NewPIIDetector(quietLogger(), &pii.Config{
		EnabledTypes:  []pii.PIIType{pii.PIITypePhone},
		RedactionChar: "*",
	})
	require.NoError(t, err)
	svc.SetPIIDetector(detector, true)

	info := startInfo("rec1")
	info.MetadataXML = []byte("<aor>tel:+15551234567</aor>")
	require.NoError(t, svc.StartSession(info))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	svc.Close()

	for id, s := range store.sessions {
		assert.NotContains(t, *s.MetadataXML, "5551234567")
		for _, p := range store.parts[id] {
			if p.AOR != nil {
				assert.NotContains(t, *p.AOR, "5551234567")
			}
		}
	}
}

func TestStoreRawMetadataOff(t *testing.T) {
	store := newFakeStore()
	svc := newTestService(store, 10, 1)
	svc.storeRawMetadata = false
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	svc.Close()
	for _, s := range store.sessions {
		assert.Nil(t, s.MetadataXML)
		assert.Nil(t, s.SDP)
	}
}

func TestEndSessionReleasesMemoryWhenStoreFails(t *testing.T) {
	store := newFakeStore()
	for i := 0; i < 10; i++ {
		store.failures = append(store.failures, &pgconn.PgError{Code: "23514", Message: "check violation"})
	}
	svc := newTestService(store, 10, 1)
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	assert.Empty(t, svc.GetActiveCDRs(), "the active CDR is released even though persistence fails")
	assert.Error(t, svc.EndSession("rec1", "completed", nil), "a second end is reported as unknown")
	svc.Close()
}

func TestDuplicateStartIsRejected(t *testing.T) {
	svc := newTestService(newFakeStore(), 10, 1)
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	assert.Error(t, svc.StartSession(startInfo("rec1")))
	assert.Error(t, svc.StartSession(SessionInfo{}))
	svc.Close()
}

func TestTransientErrorsAreRetried(t *testing.T) {
	store := newFakeStore()
	store.failures = []error{io.ErrUnexpectedEOF, &pgconn.PgError{Code: "57P01"}, io.ErrUnexpectedEOF}
	svc := newTestService(store, 10, 1)
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	svc.Close()

	assert.Equal(t, []string{opStartCall, opFinishCall}, store.snapshot())
	assert.Equal(t, 5, store.attempts, "three failed attempts plus two successes")
}

func TestPermanentRootFailureSkipsDependentWrites(t *testing.T) {
	store := newFakeStore()
	store.failures = []error{&pgconn.PgError{Code: "23505", Message: "duplicate"}}
	svc := newTestService(store, 10, 1)
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	require.NoError(t, svc.SyncParticipants("rec1", twoParties(), ""))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))

	require.NoError(t, svc.StartSession(startInfo("rec2")))
	require.NoError(t, svc.EndSession("rec2", "completed", nil))
	svc.Close()

	assert.Equal(t, 3, store.attempts, "rec1: failed start only; rec2: start + finish")
	assert.Equal(t, []string{opStartCall, opFinishCall}, store.snapshot())
	assert.Empty(t, svc.writer.failedRoots, "bookkeeping is cleared by the final op")
}

func TestFullQueueDropsInsteadOfBlocking(t *testing.T) {
	store := newFakeStore()
	store.block = make(chan struct{})
	svc := newTestService(store, 2, 1)

	// rec1's start is taken by the worker and blocks; the queue (2) then
	// holds rec1's finish and rec2's start; rec2's finish is dropped.
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	require.Eventually(t, func() bool { return svc.writer.pending.Load() == 0 }, time.Second, time.Millisecond)
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	require.NoError(t, svc.StartSession(startInfo("rec2")))

	done := make(chan struct{})
	go func() {
		_ = svc.EndSession("rec2", "completed", nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("EndSession blocked on a full queue")
	}

	close(store.block)
	svc.Close()
	assert.Equal(t, []string{opStartCall, opFinishCall, opStartCall}, store.snapshot())
}

func TestDroppedRootSkipsTheRestOfTheCall(t *testing.T) {
	store := newFakeStore()
	store.block = make(chan struct{})
	svc := newTestService(store, 1, 1)

	require.NoError(t, svc.StartSession(startInfo("rec1"))) // taken by the worker, blocks
	require.Eventually(t, func() bool { return svc.writer.pending.Load() == 0 }, time.Second, time.Millisecond)
	require.NoError(t, svc.StartSession(startInfo("filler"))) // fills the queue
	require.NoError(t, svc.StartSession(startInfo("rec2")))   // dropped: root lost
	close(store.block)
	require.Eventually(t, func() bool { return len(store.snapshot()) == 2 }, time.Second, time.Millisecond)

	require.NoError(t, svc.EndSession("rec2", "completed", nil)) // must be skipped
	svc.Close()

	// rec1 and filler are finished by Close (still active); rec2's finish
	// was skipped because its session row was never written.
	assert.Equal(t, []string{opStartCall, opStartCall, opFinishCall, opFinishCall}, store.snapshot())
	assert.Len(t, store.cdrs, 2)
	for _, s := range store.sessions {
		assert.NotEqual(t, "rec2", s.SessionID)
	}
}

func TestCloseTerminatesActiveCallsAndDrains(t *testing.T) {
	store := newFakeStore()
	svc := newTestService(store, 10, 2)
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	require.NoError(t, svc.StartSession(startInfo("rec2")))
	svc.Close()
	svc.Close() // idempotent

	require.Len(t, store.cdrs, 2)
	for id, c := range store.cdrs {
		assert.Equal(t, "partial", c.Status)
		assert.Equal(t, "terminated", store.sessions[id].Status)
		require.NotNil(t, c.ErrorMessage)
		assert.Equal(t, "server shutdown", *c.ErrorMessage)
	}
	assert.Empty(t, svc.GetActiveCDRs())

	// After Close, new writes are dropped, never panicking on closed queues.
	require.NoError(t, svc.StartSession(startInfo("late")))
}

func TestCloseAbandonsWritesWhenDatabaseIsDown(t *testing.T) {
	store := newFakeStore()
	for i := 0; i < 1000; i++ {
		store.failures = append(store.failures, errors.New("connection refused"))
	}
	svc := newTestService(store, 10, 1)
	svc.drainTimeout = 50 * time.Millisecond
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))

	start := time.Now()
	svc.Close()
	assert.Less(t, time.Since(start), time.Second, "Close is bounded by the drain timeout")
	assert.Empty(t, store.snapshot())
}

func TestInMemoryOnlyWithoutStore(t *testing.T) {
	svc := NewCDRService(nil, CDRConfig{}, quietLogger())
	require.NoError(t, svc.StartSession(startInfo("rec1")))
	require.Len(t, svc.GetActiveCDRs(), 1)
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	svc.Close()
}

func TestOpsOfOneCallStayOnOneWorker(t *testing.T) {
	w := &asyncWriter{queues: make([]chan writeOp, 4)}
	first := w.shard("2b0d1c64-0f5e-4a59-9a3e-6c1f2d9f8a10")
	for i := 0; i < 10; i++ {
		assert.Equal(t, first, w.shard("2b0d1c64-0f5e-4a59-9a3e-6c1f2d9f8a10"))
	}
}

func TestSplitAddr(t *testing.T) {
	cases := map[string]struct {
		host string
		port int
	}{
		"192.0.2.1:5060":     {"192.0.2.1", 5060},
		"[2001:db8::1]:5061": {"2001:db8::1", 5061},
		"192.0.2.1":          {"192.0.2.1", 0},
		"[2001:db8::1]":      {"2001:db8::1", 0},
		"":                   {"", 0},
		"host:notaport":      {"host", 0},
	}
	for in, want := range cases {
		h, p := splitAddr(in)
		assert.Equal(t, want.host, h, in)
		assert.Equal(t, want.port, p, in)
	}
}

// blockOn is a logrus hook that parks the goroutine logging a message until
// release is closed, to hold a call at a known point.
type blockOn struct {
	message string
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockOn) Levels() []logrus.Level { return logrus.AllLevels }

func (b *blockOn) Fire(e *logrus.Entry) error {
	if e.Message == b.message {
		b.once.Do(func() {
			close(b.reached)
			<-b.release
		})
	}
	return nil
}

func TestCloseWaitsForCallsThatAreEnding(t *testing.T) {
	store := newFakeStore()
	svc := newTestService(store, 10, 1)
	// EndSession logs this after taking the call out of the active map and
	// before queueing its final write.
	hook := &blockOn{message: "CDR session ended", reached: make(chan struct{}), release: make(chan struct{})}
	svc.logger.AddHook(hook)

	require.NoError(t, svc.StartSession(startInfo("rec1")))
	ended := make(chan error, 1)
	go func() { ended <- svc.EndSession("rec1", "completed", nil) }()
	<-hook.reached

	closed := make(chan struct{})
	go func() {
		svc.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Error("Close returned while a call was still ending")
	case <-time.After(100 * time.Millisecond):
	}
	close(hook.release)
	require.NoError(t, <-ended)
	<-closed

	assert.Equal(t, []string{opStartCall, opFinishCall}, store.snapshot(), "the final write is not lost")
	for _, c := range store.cdrs {
		assert.Equal(t, "completed", c.Status)
	}
}

// countDrops is a logrus hook that counts dropped writes by reason.
type countDrops struct {
	mu       sync.Mutex
	byReason map[string]int
}

func (c *countDrops) Levels() []logrus.Level { return []logrus.Level{logrus.WarnLevel} }

func (c *countDrops) Fire(e *logrus.Entry) error {
	if reason, ok := e.Data["reason"].(string); ok {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.byReason[reason]++
	}
	return nil
}

func TestCloseStopsWaitingOnceTheDrainBudgetIsSpent(t *testing.T) {
	store := newFakeStore()
	store.block = make(chan struct{}) // the database never answers
	svc := newTestService(store, 1, 1)
	svc.drainTimeout = 5 * time.Millisecond
	const calls = 200
	for i := 0; i < calls; i++ {
		require.NoError(t, svc.StartSession(startInfo("rec"+strconv.Itoa(i))))
	}

	drops := &countDrops{byReason: map[string]int{}}
	svc.logger.AddHook(drops)
	svc.Close()

	// Counting waits instead of time keeps this independent of machine load.
	// The first call that finds the queue full uses up the whole budget;
	// every later one must be dropped without waiting.
	assert.LessOrEqual(t, drops.byReason["queue full at shutdown"], 1, "only one call may wait")
	assert.GreaterOrEqual(t, drops.byReason["queue full"], calls-3)
}

func TestDroppedFinishBeforeRootFailureLeavesNoState(t *testing.T) {
	store := newFakeStore()
	store.block = make(chan struct{})
	store.failures = []error{&pgconn.PgError{Code: "23505", Message: "duplicate"}} // for rec1's start
	svc := newTestService(store, 1, 1)

	require.NoError(t, svc.StartSession(startInfo("rec1"))) // running, blocked
	require.Eventually(t, func() bool { return svc.writer.pending.Load() == 0 }, time.Second, time.Millisecond)
	require.NoError(t, svc.StartSession(startInfo("filler")))    // fills the queue
	require.NoError(t, svc.EndSession("rec1", "completed", nil)) // dropped before rec1's start fails
	close(store.block)
	svc.Close()

	assert.Equal(t, []string{opStartCall, opFinishCall}, store.snapshot(), "only filler is written")
	assert.Empty(t, svc.writer.failedRoots)
	assert.Empty(t, svc.writer.trackers)
}

func TestErasedCallIsNotRetriedAndItsRecordingsAreHandedOver(t *testing.T) {
	store := newFakeStore()
	erased := fmt.Errorf("start call: %w", database.ErrCallErased)
	store.failures = []error{io.ErrUnexpectedEOF, erased, erased} // start fails once, then start and finish find the call erased
	svc := newTestService(store, 10, 1)

	var gotCall string
	var gotPaths []string
	handled := 0
	svc.SetErasedCallHandler(func(callID string, paths []string) {
		handled++
		gotCall, gotPaths = callID, paths
	})

	info := startInfo("rec1")
	require.NoError(t, svc.StartSession(info))
	require.NoError(t, svc.SetStreams("rec1", []StreamInfo{
		{StreamID: "c_leg0", RecordingPath: "/rec/leg0.wav"},
		{StreamID: "c_leg1", RecordingPath: "/rec/leg1.wav"},
	}))
	require.NoError(t, svc.EndSession("rec1", "completed", nil))
	svc.Close()

	assert.Equal(t, 3, store.attempts, "an erased call is not retried")
	assert.Empty(t, store.snapshot())
	assert.Equal(t, 1, handled)
	assert.Equal(t, info.CallID, gotCall)
	assert.Equal(t, []string{"/rec/leg0.wav", "/rec/leg1.wav"}, gotPaths, "each file once")
	assert.Empty(t, svc.writer.failedRoots)
	assert.Empty(t, svc.writer.trackers)
}
