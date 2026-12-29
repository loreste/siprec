package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// Repository provides siprec's database operations. All tables live in the
// schema configured on the connection (search_path), so queries use
// unqualified table names.
//
// Writes are idempotent: rows carry application-generated UUIDs and inserts
// use ON CONFLICT DO NOTHING, so the async writer can safely retry a
// transaction whose commit acknowledgement was lost.
type Repository struct {
	db     *DB
	logger *logrus.Logger
}

// NewRepository creates a new repository.
func NewRepository(db *DB, logger *logrus.Logger) *Repository {
	return &Repository{db: db, logger: logger}
}

// ErrNotFound is returned (wrapped) when a requested row does not exist.
var ErrNotFound = errors.New("not found")

// ErrCallErased is returned (wrapped) by StartCall and FinishCall when the
// call was erased (DeleteCallData) before the write reached the database.
// Nothing is written.
var ErrCallErased = errors.New("call data was erased")

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ---------------------------------------------------------------------------
// Call lifecycle (used by the CDR service's async writer)
// ---------------------------------------------------------------------------

// StartCall inserts the session row and its initial participants in one
// transaction. It returns ErrCallErased if the call was erased meanwhile.
func (r *Repository) StartCall(ctx context.Context, session *Session, participants []*Participant) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		// The shared lock makes this wait for a concurrent erase of the same
		// call (and vice versa), so either the erase sees this session or
		// this transaction sees the erase marker.
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, r.eraseLockKey(session.CallID)); err != nil {
			return fmt.Errorf("lock call: %w", err)
		}
		erased, err := callErased(ctx, tx, session.CallID, session.StartTime)
		if err != nil {
			return err
		}
		if erased {
			return fmt.Errorf("start call: %w", ErrCallErased)
		}
		if err := insertSession(ctx, tx, session); err != nil {
			return err
		}
		for _, p := range participants {
			p.SessionID = session.ID
			if err := insertParticipant(ctx, tx, p); err != nil {
				return err
			}
		}
		return nil
	})
}

// UpdateCall refreshes the participant count after a re-INVITE or UPDATE and
// inserts participants not seen before.
func (r *Repository) UpdateCall(ctx context.Context, sessionID string, participantCount int, newParticipants []*Participant) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET participants = $1, updated_at = $2 WHERE id = $3`,
			participantCount, time.Now().UTC(), sessionID); err != nil {
			return fmt.Errorf("update session participants: %w", err)
		}
		for _, p := range newParticipants {
			p.SessionID = sessionID
			if err := insertParticipant(ctx, tx, p); err != nil {
				return err
			}
		}
		return nil
	})
}

// FinishCall records the end of a call in one transaction: the per-leg
// streams, the final session state, and the CDR. It returns ErrCallErased if
// the session row is gone because the call was erased.
func (r *Repository) FinishCall(ctx context.Context, session *Session, streams []*Stream, cdr *CDR) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		// The session row goes first: its row lock serialises this
		// transaction with a concurrent erase of the call.
		if err := updateSession(ctx, tx, session); err != nil {
			if cdr != nil && errors.Is(err, ErrNotFound) {
				erased, lookupErr := callErased(ctx, tx, cdr.CallID, cdr.StartTime)
				if lookupErr != nil {
					return lookupErr
				}
				if erased {
					return fmt.Errorf("finish call: %w", ErrCallErased)
				}
			}
			return err
		}
		for _, s := range streams {
			s.SessionID = session.ID
			if err := insertStream(ctx, tx, s); err != nil {
				return err
			}
		}
		if cdr != nil {
			cdr.SessionID = session.ID
			if err := insertCDR(ctx, tx, cdr); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkInterruptedSessions closes sessions this node left 'active' (after a
// crash or kill, when no BYE or shutdown could record their end). Only rows
// with this node's node_id are touched, so other servers sharing the
// database are unaffected; DB_NODE_ID must therefore be unique per server.
// It must run before the node accepts calls.
func (r *Repository) MarkInterruptedSessions(ctx context.Context, nodeID string) (int64, error) {
	res, err := r.db.db.ExecContext(ctx, `
		UPDATE sessions SET status = 'terminated', updated_at = $2
		WHERE node_id = $1 AND status = 'active'`, nodeID, time.Now().UTC())
	if err != nil {
		return 0, fmt.Errorf("mark interrupted sessions: %w", err)
	}
	return res.RowsAffected()
}

func (r *Repository) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := r.db.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Single-row writes
// ---------------------------------------------------------------------------

// CreateSession inserts a session row. An empty ID is filled with a new UUID.
func (r *Repository) CreateSession(ctx context.Context, session *Session) error {
	return insertSession(ctx, r.db.db, session)
}

// UpdateSession updates the mutable fields of a session row. It returns
// ErrNotFound if the row does not exist.
func (r *Repository) UpdateSession(ctx context.Context, session *Session) error {
	return updateSession(ctx, r.db.db, session)
}

// CreateParticipant inserts a participant row.
func (r *Repository) CreateParticipant(ctx context.Context, participant *Participant) error {
	return insertParticipant(ctx, r.db.db, participant)
}

// CreateStream inserts a stream row.
func (r *Repository) CreateStream(ctx context.Context, stream *Stream) error {
	return insertStream(ctx, r.db.db, stream)
}

// CreateCDR inserts a CDR row.
func (r *Repository) CreateCDR(ctx context.Context, cdr *CDR) error {
	return insertCDR(ctx, r.db.db, cdr)
}

func insertSession(ctx context.Context, ex execer, s *Session) error {
	now := time.Now().UTC()
	if s.ID == "" {
		s.ID = uuid.NewString()
	}
	if s.Status == "" {
		s.Status = "active"
	}
	if s.Transport == "" {
		s.Transport = "unknown"
	}
	stampCreated(&s.CreatedAt, &s.UpdatedAt, now)

	_, err := ex.ExecContext(ctx, `
		INSERT INTO sessions (
			id, node_id, call_id, session_id, status, transport, source_ip, source_port,
			local_ip, local_port, start_time, end_time, duration, recording_path,
			metadata_xml, sdp, participants, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
		ON CONFLICT (id) DO NOTHING`,
		s.ID, s.NodeID, s.CallID, s.SessionID, s.Status, s.Transport,
		nullString(s.SourceIP), nullInt(s.SourcePort), nullString(s.LocalIP), nullInt(s.LocalPort),
		s.StartTime, s.EndTime, s.Duration, nullString(s.RecordingPath),
		s.MetadataXML, s.SDP, s.Participants, s.CreatedAt, s.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	return nil
}

func updateSession(ctx context.Context, ex execer, s *Session) error {
	s.UpdatedAt = time.Now().UTC()
	res, err := ex.ExecContext(ctx, `
		UPDATE sessions SET
			status = $1, end_time = $2, duration = $3, recording_path = $4,
			participants = $5, updated_at = $6
		WHERE id = $7`,
		s.Status, s.EndTime, s.Duration, nullString(s.RecordingPath),
		s.Participants, s.UpdatedAt, s.ID,
	)
	if err != nil {
		return fmt.Errorf("update session: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("update session: %w", err)
	} else if n == 0 {
		return fmt.Errorf("update session %s: %w", s.ID, ErrNotFound)
	}
	return nil
}

func insertParticipant(ctx context.Context, ex execer, p *Participant) error {
	now := time.Now().UTC()
	if p.ID == "" {
		p.ID = uuid.NewString()
	}
	if p.Type == "" {
		p.Type = "unknown"
	}
	if p.JoinTime.IsZero() {
		p.JoinTime = now
	}
	stampCreated(&p.CreatedAt, &p.UpdatedAt, now)

	_, err := ex.ExecContext(ctx, `
		INSERT INTO participants (
			id, session_id, participant_id, type, name_id, display_name,
			aor, stream_id, join_time, leave_time, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT DO NOTHING`,
		p.ID, p.SessionID, p.ParticipantID, p.Type, p.NameID, p.DisplayName,
		p.AOR, p.StreamID, p.JoinTime, p.LeaveTime, p.CreatedAt, p.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert participant: %w", err)
	}
	return nil
}

func insertStream(ctx context.Context, ex execer, s *Stream) error {
	now := time.Now().UTC()
	if s.ID == "" {
		s.ID = uuid.NewString()
	}
	if s.Mode == "" {
		s.Mode = "separate"
	}
	if s.Direction == "" {
		s.Direction = "sendonly"
	}
	if s.StartTime.IsZero() {
		s.StartTime = now
	}
	stampCreated(&s.CreatedAt, &s.UpdatedAt, now)

	_, err := ex.ExecContext(ctx, `
		INSERT INTO streams (
			id, session_id, stream_id, label, mode, direction, codec, sample_rate,
			channels, recording_path, start_time, end_time, packet_count, byte_count,
			created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT DO NOTHING`,
		s.ID, s.SessionID, s.StreamID, s.Label, s.Mode, s.Direction, s.Codec, s.SampleRate,
		s.Channels, s.RecordingPath, s.StartTime, s.EndTime, s.PacketCount, s.ByteCount,
		s.CreatedAt, s.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert stream: %w", err)
	}
	return nil
}

func insertCDR(ctx context.Context, ex execer, c *CDR) error {
	now := time.Now().UTC()
	if c.ID == "" {
		c.ID = uuid.NewString()
	}
	if c.Transport == "" {
		c.Transport = "unknown"
	}
	stampCreated(&c.CreatedAt, &c.UpdatedAt, now)

	vendorJSON, err := json.Marshal(c.vendorMetadata())
	if err != nil {
		return fmt.Errorf("encode cdr vendor metadata: %w", err)
	}

	_, err = ex.ExecContext(ctx, `
		INSERT INTO cdr (
			id, session_id, node_id, call_id, caller_id, callee_id, start_time, end_time,
			duration, recording_path, recording_size, transcription_id, quality,
			transport, source_ip, codec, sample_rate, participant_count, stream_count,
			status, error_message, billing_code, cost_center, vendor_type, ucid,
			oracle_ucid, conversation_id, cisco_session_id, vendor_metadata,
			created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
			$17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31)
		ON CONFLICT DO NOTHING`,
		c.ID, c.SessionID, c.NodeID, c.CallID, c.CallerID, c.CalleeID, c.StartTime, c.EndTime,
		c.Duration, nullString(c.RecordingPath), c.RecordingSize, c.TranscriptionID, c.Quality,
		c.Transport, nullString(c.SourceIP), c.Codec, c.SampleRate, c.ParticipantCount, c.StreamCount,
		c.Status, c.ErrorMessage, c.BillingCode, c.CostCenter, c.VendorType, c.UCID,
		c.OracleUCID, c.ConversationID, c.CiscoSessionID, string(vendorJSON),
		c.CreatedAt, c.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert cdr: %w", err)
	}
	return nil
}

// CreateEvent inserts an audit event.
func (r *Repository) CreateEvent(ctx context.Context, event *Event) error {
	if event.ID == "" {
		event.ID = uuid.NewString()
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}
	var metadata any
	if event.Metadata != nil {
		b, err := json.Marshal(event.Metadata)
		if err != nil {
			return fmt.Errorf("encode event metadata: %w", err)
		}
		metadata = string(b)
	}
	_, err := r.db.db.ExecContext(ctx, `
		INSERT INTO events (id, session_id, type, level, message, source, source_ip, user_agent, metadata, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (id) DO NOTHING`,
		event.ID, event.SessionID, event.Type, event.Level, event.Message, event.Source,
		event.SourceIP, event.UserAgent, metadata, event.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert event: %w", err)
	}
	return nil
}

// CreateTranscription inserts a transcription row.
func (r *Repository) CreateTranscription(ctx context.Context, t *Transcription) error {
	now := time.Now().UTC()
	if t.ID == "" {
		t.ID = uuid.NewString()
	}
	stampCreated(&t.CreatedAt, &t.UpdatedAt, now)
	_, err := r.db.db.ExecContext(ctx, `
		INSERT INTO transcriptions (
			id, session_id, stream_id, provider, language, text, confidence,
			start_time, end_time, word_count, speaker, is_final, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (id) DO NOTHING`,
		t.ID, t.SessionID, t.StreamID, t.Provider, t.Language, t.Text, t.Confidence,
		t.StartTime, t.EndTime, t.WordCount, t.Speaker, t.IsFinal, t.CreatedAt, t.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert transcription: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Reads (used by GDPR export/erase)
// ---------------------------------------------------------------------------

const sessionColumns = `id, node_id, call_id, session_id, status, transport, source_ip, source_port,
	local_ip, local_port, start_time, end_time, duration, recording_path,
	metadata_xml, sdp, participants, created_at, updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSession(row rowScanner) (*Session, error) {
	s := &Session{}
	var sourceIP, localIP, recordingPath sql.NullString
	var sourcePort, localPort sql.NullInt64
	if err := row.Scan(
		&s.ID, &s.NodeID, &s.CallID, &s.SessionID, &s.Status, &s.Transport,
		&sourceIP, &sourcePort, &localIP, &localPort, &s.StartTime, &s.EndTime,
		&s.Duration, &recordingPath, &s.MetadataXML, &s.SDP, &s.Participants,
		&s.CreatedAt, &s.UpdatedAt,
	); err != nil {
		return nil, err
	}
	s.SourceIP = sourceIP.String
	s.SourcePort = int(sourcePort.Int64)
	s.LocalIP = localIP.String
	s.LocalPort = int(localPort.Int64)
	s.RecordingPath = recordingPath.String
	return s, nil
}

// GetSession retrieves a session by its UUID.
func (r *Repository) GetSession(id string) (*Session, error) {
	ctx, cancel := r.db.queryContext()
	defer cancel()

	s, err := scanSession(r.db.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get session: %w", err)
	}
	return s, nil
}

// GetSessionByCallID retrieves the latest session for a SIP Call-ID.
func (r *Repository) GetSessionByCallID(callID string) (*Session, error) {
	ctx, cancel := r.db.queryContext()
	defer cancel()

	s, err := scanSession(r.db.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+` FROM sessions WHERE call_id = $1 ORDER BY start_time DESC LIMIT 1`, callID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("session for call %s: %w", callID, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get session by call ID: %w", err)
	}
	return s, nil
}

// SessionFilters narrows SearchSessions.
type SessionFilters struct {
	NodeID      string
	CallID      string
	Status      string
	Transport   string
	SourceIP    string
	StartTime   time.Time
	EndTime     time.Time
	MinDuration int64
	MaxDuration int64
	Limit       int
	Offset      int
}

// SearchSessions returns sessions matching the filters, newest first, plus
// the total number of matches.
func (r *Repository) SearchSessions(filters SessionFilters) ([]*Session, int, error) {
	ctx, cancel := r.db.queryContext()
	defer cancel()

	where, args := buildSessionWhere(filters)

	var total int
	// #nosec G202 -- the WHERE clause contains only static fragments and $n placeholders.
	if err := r.db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count sessions: %w", err)
	}

	// #nosec G202 -- the WHERE clause contains only static fragments and $n placeholders.
	query := `SELECT ` + sessionColumns + ` FROM sessions` + where + ` ORDER BY start_time DESC`
	if filters.Limit > 0 {
		args = append(args, filters.Limit)
		query += " LIMIT $" + strconv.Itoa(len(args))
	}
	if filters.Offset > 0 {
		args = append(args, filters.Offset)
		query += " OFFSET $" + strconv.Itoa(len(args))
	}

	rows, err := r.db.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("search sessions: %w", err)
	}
	defer rows.Close()

	var sessions []*Session
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan session: %w", err)
		}
		sessions = append(sessions, s)
	}
	return sessions, total, rows.Err()
}

func buildSessionWhere(f SessionFilters) (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.Replace(cond, "?", "$"+strconv.Itoa(len(args)), 1))
	}
	if f.NodeID != "" {
		add("node_id = ?", f.NodeID)
	}
	if f.CallID != "" {
		add("call_id = ?", f.CallID)
	}
	if f.Status != "" {
		add("status = ?", f.Status)
	}
	if f.Transport != "" {
		add("transport = ?", f.Transport)
	}
	if f.SourceIP != "" {
		add("source_ip = ?", f.SourceIP)
	}
	if !f.StartTime.IsZero() {
		add("start_time >= ?", f.StartTime)
	}
	if !f.EndTime.IsZero() {
		add("start_time <= ?", f.EndTime)
	}
	if f.MinDuration > 0 {
		add("duration >= ?", f.MinDuration)
	}
	if f.MaxDuration > 0 {
		add("duration <= ?", f.MaxDuration)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// GetParticipantsBySession returns the participants of a session (by UUID).
func (r *Repository) GetParticipantsBySession(sessionID string) ([]*Participant, error) {
	ctx, cancel := r.db.queryContext()
	defer cancel()

	rows, err := r.db.db.QueryContext(ctx, `
		SELECT id, session_id, participant_id, type, name_id, display_name,
		       aor, stream_id, join_time, leave_time, created_at, updated_at
		FROM participants WHERE session_id = $1 ORDER BY join_time, participant_id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query participants: %w", err)
	}
	defer rows.Close()

	var out []*Participant
	for rows.Next() {
		p := &Participant{}
		if err := rows.Scan(
			&p.ID, &p.SessionID, &p.ParticipantID, &p.Type, &p.NameID, &p.DisplayName,
			&p.AOR, &p.StreamID, &p.JoinTime, &p.LeaveTime, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan participant: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetStreamsBySession returns the streams of a session (by UUID).
func (r *Repository) GetStreamsBySession(sessionID string) ([]*Stream, error) {
	ctx, cancel := r.db.queryContext()
	defer cancel()

	rows, err := r.db.db.QueryContext(ctx, `
		SELECT id, session_id, stream_id, label, mode, direction, codec, sample_rate,
		       channels, recording_path, start_time, end_time, packet_count, byte_count,
		       created_at, updated_at
		FROM streams WHERE session_id = $1 ORDER BY start_time, stream_id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query streams: %w", err)
	}
	defer rows.Close()

	var out []*Stream
	for rows.Next() {
		s := &Stream{}
		if err := rows.Scan(
			&s.ID, &s.SessionID, &s.StreamID, &s.Label, &s.Mode, &s.Direction, &s.Codec,
			&s.SampleRate, &s.Channels, &s.RecordingPath, &s.StartTime, &s.EndTime,
			&s.PacketCount, &s.ByteCount, &s.CreatedAt, &s.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan stream: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetTranscriptionsBySession returns the transcriptions of a session (by UUID).
func (r *Repository) GetTranscriptionsBySession(sessionID string) ([]*Transcription, error) {
	ctx, cancel := r.db.queryContext()
	defer cancel()

	rows, err := r.db.db.QueryContext(ctx, `
		SELECT id, session_id, stream_id, provider, language, text, confidence,
		       start_time, end_time, word_count, speaker, is_final, created_at, updated_at
		FROM transcriptions WHERE session_id = $1 ORDER BY start_time`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query transcriptions: %w", err)
	}
	defer rows.Close()

	var out []*Transcription
	for rows.Next() {
		t := &Transcription{}
		if err := rows.Scan(
			&t.ID, &t.SessionID, &t.StreamID, &t.Provider, &t.Language, &t.Text, &t.Confidence,
			&t.StartTime, &t.EndTime, &t.WordCount, &t.Speaker, &t.IsFinal, &t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan transcription: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetCDRByCallID returns the latest CDR for a SIP Call-ID.
func (r *Repository) GetCDRByCallID(callID string) (*CDR, error) {
	ctx, cancel := r.db.queryContext()
	defer cancel()

	c := &CDR{}
	var recordingPath, sourceIP sql.NullString
	var vendorJSON []byte
	err := r.db.db.QueryRowContext(ctx, `
		SELECT id, session_id, node_id, call_id, caller_id, callee_id, start_time, end_time,
		       duration, recording_path, recording_size, transcription_id, quality,
		       transport, source_ip, codec, sample_rate, participant_count, stream_count,
		       status, error_message, billing_code, cost_center, vendor_type, ucid,
		       oracle_ucid, conversation_id, cisco_session_id, vendor_metadata,
		       created_at, updated_at
		FROM cdr WHERE call_id = $1 ORDER BY start_time DESC LIMIT 1`, callID).Scan(
		&c.ID, &c.SessionID, &c.NodeID, &c.CallID, &c.CallerID, &c.CalleeID, &c.StartTime, &c.EndTime,
		&c.Duration, &recordingPath, &c.RecordingSize, &c.TranscriptionID, &c.Quality,
		&c.Transport, &sourceIP, &c.Codec, &c.SampleRate, &c.ParticipantCount, &c.StreamCount,
		&c.Status, &c.ErrorMessage, &c.BillingCode, &c.CostCenter, &c.VendorType, &c.UCID,
		&c.OracleUCID, &c.ConversationID, &c.CiscoSessionID, &vendorJSON,
		&c.CreatedAt, &c.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("cdr for call %s: %w", callID, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get cdr by call ID: %w", err)
	}
	c.RecordingPath = recordingPath.String
	c.SourceIP = sourceIP.String
	if len(vendorJSON) > 0 {
		var vm map[string]string
		if err := json.Unmarshal(vendorJSON, &vm); err != nil {
			return nil, fmt.Errorf("decode cdr vendor metadata: %w", err)
		}
		c.setVendorMetadata(vm)
	}
	return c, nil
}

// DeleteCallData removes everything persisted for a SIP Call-ID (GDPR erase),
// across all of its sessions, and returns the distinct recording files those
// rows referenced. Paths and rows are handled in one transaction: on error
// nothing is deleted, so the erase can be retried without losing a path.
//
// Participants, streams, transcriptions and CDRs go with their session via
// ON DELETE CASCADE; events are deleted explicitly because their foreign key
// only nulls the reference.
//
// The erase is also recorded in erased_calls, so that writes still queued or
// being retried on any node cannot bring the call back.
func (r *Repository) DeleteCallData(callID string) ([]string, error) {
	ctx, cancel := r.db.queryContext()
	defer cancel()

	var paths []string
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, r.eraseLockKey(callID)); err != nil {
			return fmt.Errorf("lock call: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO erased_calls (call_id_hash, erased_at) VALUES ($1, $2)
			ON CONFLICT (call_id_hash) DO UPDATE SET erased_at = GREATEST(erased_calls.erased_at, EXCLUDED.erased_at)`,
			callIDHash(callID), time.Now().UTC()); err != nil {
			return fmt.Errorf("record erase: %w", err)
		}
		// Wait for writes of these sessions that are already in progress, so
		// the paths they add are included below.
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM sessions WHERE call_id = $1 FOR UPDATE`, callID); err != nil {
			return fmt.Errorf("lock sessions: %w", err)
		}
		var err error
		if paths, err = recordingPaths(ctx, tx, callID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM events WHERE session_id IN (SELECT id FROM sessions WHERE call_id = $1)`, callID); err != nil {
			return fmt.Errorf("delete events: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM cdr WHERE call_id = $1`, callID); err != nil {
			return fmt.Errorf("delete cdr: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE call_id = $1`, callID); err != nil {
			return fmt.Errorf("delete sessions: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return paths, nil
}

// recordingPaths returns the distinct recording files of every session of a
// call: combined files (sessions, cdr) and per-leg files (streams).
func recordingPaths(ctx context.Context, tx *sql.Tx, callID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT recording_path FROM sessions WHERE call_id = $1 AND recording_path <> ''
		UNION
		SELECT recording_path FROM cdr WHERE call_id = $1 AND recording_path <> ''
		UNION
		SELECT st.recording_path FROM streams st JOIN sessions s ON s.id = st.session_id
		WHERE s.call_id = $1 AND st.recording_path <> ''
		ORDER BY 1`, callID)
	if err != nil {
		return nil, fmt.Errorf("query recording paths: %w", err)
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan recording path: %w", err)
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// callErased reports whether the call was erased at or after start. A later
// call that reuses the same Call-ID is not affected.
func callErased(ctx context.Context, tx *sql.Tx, callID string, start time.Time) (bool, error) {
	var erased bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM erased_calls WHERE call_id_hash = $1 AND erased_at >= $2)`,
		callIDHash(callID), start).Scan(&erased); err != nil {
		return false, fmt.Errorf("check erased calls: %w", err)
	}
	return erased, nil
}

// callIDHash identifies an erased call without storing its Call-ID.
func callIDHash(callID string) []byte {
	sum := sha256.Sum256([]byte(callID))
	return sum[:]
}

// eraseLockKey is the advisory lock key of a call. Advisory locks are
// database-wide, so the key includes siprec's schema.
func (r *Repository) eraseLockKey(callID string) string {
	return "siprec.erase." + r.db.config.Schema + "." + callID
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func stampCreated(created, updated *time.Time, now time.Time) {
	if created.IsZero() {
		*created = now
	}
	if updated.IsZero() {
		*updated = now
	}
}

// nullString maps "" to SQL NULL.
func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nullInt maps 0 to SQL NULL.
func nullInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}
