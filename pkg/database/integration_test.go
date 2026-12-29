//go:build integration

package database

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests need a PostgreSQL 13+ server reachable through
// SIPREC_TEST_PG_DSN, e.g.
//   postgres://postgres:test@127.0.0.1:55432/siprec_test?sslmode=disable
// The DSN user must be allowed to create schemas and roles. Every test works
// in its own randomly named schema, dropped afterwards. `make test-db` runs
// them against a throwaway container.

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SIPREC_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("SIPREC_TEST_PG_DSN not set")
	}
	return dsn
}

func testLogger() *logrus.Logger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

func randomName(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// adminDB opens a plain connection with the DSN credentials.
func adminDB(t *testing.T) *sql.DB {
	t.Helper()
	pc, err := pgx.ParseConfig(testDSN(t))
	require.NoError(t, err)
	db := stdlib.OpenDB(*pc)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// testConfig builds a Config from the DSN, with a fresh schema that is
// dropped when the test ends.
func testConfig(t *testing.T) Config {
	t.Helper()
	pc, err := pgconn.ParseConfig(testDSN(t))
	require.NoError(t, err)

	schema := randomName("siprec_it_")
	admin := adminDB(t)
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA IF EXISTS " + pgx.Identifier{schema}.Sanitize() + " CASCADE")
	})

	sslMode := "disable"
	if pc.TLSConfig != nil {
		sslMode = "require"
	}
	return Config{
		Host: pc.Host, Port: strconv.Itoa(int(pc.Port)), Database: pc.Database,
		Username: pc.User, Password: pc.Password, Schema: schema,
		SSLMode: sslMode, TargetSessionAttrs: "read-write", ApplicationName: "siprec-it",
		ConnectTimeout: 5 * time.Second, QueryTimeout: 5 * time.Second,
		MaxOpenConns: 5, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, ConnMaxIdleTime: time.Minute,
		AutoMigrate: true, NodeID: "node-it", WriteQueueSize: 10, WriteWorkers: 1,
	}
}

func openTestDB(t *testing.T, cfg Config) *DB {
	t.Helper()
	db, err := Open(context.Background(), cfg, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func tablesIn(t *testing.T, db *sql.DB, schema string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = $1 ORDER BY 1`, schema)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		require.NoError(t, rows.Scan(&n))
		out = append(out, n)
	}
	return out
}

func TestIntegrationMigrateIsIdempotentAndIsolated(t *testing.T) {
	cfg := testConfig(t)
	db := openTestDB(t, cfg)
	ctx := context.Background()

	require.NoError(t, db.Migrate(ctx))
	require.NoError(t, db.Migrate(ctx), "second run is a no-op")
	require.NoError(t, db.CheckSchemaVersion(ctx))

	admin := adminDB(t)
	assert.Equal(t,
		[]string{"cdr", "erased_calls", "events", "participants", "schema_migrations", "sessions", "streams", "transcriptions"},
		tablesIn(t, admin, cfg.Schema))

	var n int
	require.NoError(t, admin.QueryRow(`SELECT count(*) FROM `+pgx.Identifier{cfg.Schema, "schema_migrations"}.Sanitize()).Scan(&n))
	assert.Equal(t, LatestSchemaVersion(), n)

	var leaked int
	require.NoError(t, admin.QueryRow(`
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name IN ('sessions','participants','streams','cdr','events','transcriptions','schema_migrations')
	`).Scan(&leaked))
	assert.Zero(t, leaked, "nothing is created in the public schema")
}

func TestIntegrationFailedMigrationLeavesNoTrace(t *testing.T) {
	cfg := testConfig(t)
	db := openTestDB(t, cfg)
	ctx := context.Background()

	migs, err := builtinMigrations()
	require.NoError(t, err)
	broken := append(append([]migration(nil), migs...), migration{
		version: len(migs) + 1,
		name:    "broken",
		sql:     "CREATE TABLE half_applied (id INT); ALTER TABLE sessions ADD COLUMN extra TEXT; SELECT * FROM no_such_table;",
	})

	err = db.migrate(ctx, broken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rolled back")
	assert.Contains(t, err.Error(), "no_such_table")

	admin := adminDB(t)
	assert.NotContains(t, tablesIn(t, admin, cfg.Schema), "half_applied")
	var hasExtra bool
	require.NoError(t, admin.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = 'sessions' AND column_name = 'extra')`, cfg.Schema).Scan(&hasExtra))
	assert.False(t, hasExtra)

	require.NoError(t, db.CheckSchemaVersion(ctx), "the good migrations before the broken one stay applied")

	// The connection used for migrating went back to the pool with its
	// statement_timeout restored.
	var timeout string
	for i := 0; i < cfg.MaxOpenConns; i++ {
		require.NoError(t, db.SQL().QueryRow("SHOW statement_timeout").Scan(&timeout))
		assert.Equal(t, "5s", timeout)
	}
}

func TestIntegrationConcurrentMigrate(t *testing.T) {
	cfg := testConfig(t)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		db := openTestDB(t, cfg)
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = db.Migrate(context.Background())
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		assert.NoError(t, err)
	}
}

func TestIntegrationCheckSchemaVersionOnEmptySchema(t *testing.T) {
	cfg := testConfig(t)
	db := openTestDB(t, cfg)
	err := db.CheckSchemaVersion(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_AUTO_MIGRATE=true")
}

func TestIntegrationLeastPrivilegeRole(t *testing.T) {
	cfg := testConfig(t)
	admin := adminDB(t)

	role := randomName("siprec_role_")
	password := `p@ss/w:rd 'q' \x`
	roleIdent := pgx.Identifier{role}.Sanitize()
	_, err := admin.Exec(fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", roleIdent, `p@ss/w:rd ''q'' \x`))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA IF EXISTS " + pgx.Identifier{cfg.Schema}.Sanitize() + " CASCADE")
		_, _ = admin.Exec("DROP ROLE IF EXISTS " + roleIdent)
	})
	cfg.Username, cfg.Password = role, password

	// Without CREATE on the database, siprec cannot create its schema and
	// says how to fix it.
	db := openTestDB(t, cfg)
	err = db.Migrate(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CREATE SCHEMA")

	// Once a DBA creates the schema for the role, migrations succeed.
	_, err = admin.Exec(fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s", pgx.Identifier{cfg.Schema}.Sanitize(), roleIdent))
	require.NoError(t, err)
	require.NoError(t, db.Migrate(context.Background()))
	assert.Contains(t, tablesIn(t, admin, cfg.Schema), "sessions")
}

func TestIntegrationCallLifecycleAndGDPR(t *testing.T) {
	cfg := testConfig(t)
	db := openTestDB(t, cfg)
	ctx := context.Background()
	require.NoError(t, db.Migrate(ctx))
	repo := NewRepository(db, testLogger())

	str := func(s string) *string { return &s }
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	callID := "a84b4c76e66710@sbc.example.com"

	session := &Session{
		ID: uuid.NewString(), NodeID: cfg.NodeID, CallID: callID, SessionID: "rec-session-1",
		Transport: "tls", SourceIP: "192.0.2.10", SourcePort: 5061, StartTime: start,
		MetadataXML: str("<recording/>"), SDP: str("v=0"), Participants: 2,
	}
	parts := []*Participant{
		{ID: uuid.NewString(), ParticipantID: "p1", Type: "caller", AOR: str("tel:+15551234567"), JoinTime: start},
		{ID: uuid.NewString(), ParticipantID: "p2", Type: "callee", AOR: str("sip:agent@pbx"), DisplayName: str("Agent")},
	}
	require.NoError(t, repo.StartCall(ctx, session, parts))
	require.NoError(t, repo.StartCall(ctx, session, parts), "retrying a committed op is harmless")

	require.NoError(t, repo.UpdateCall(ctx, session.ID, 3, []*Participant{
		{ID: uuid.NewString(), ParticipantID: "p3", Type: "observer"},
		{ID: uuid.NewString(), ParticipantID: "p1"}, // already known: ignored
	}))

	end := start.Add(time.Minute)
	dur := int64(60)
	final := &Session{ID: session.ID, Status: "completed", EndTime: &end, Duration: &dur,
		RecordingPath: "/var/lib/siprec/recordings/a84b4c76e66710.wav", Participants: 3}
	streams := []*Stream{
		{ID: uuid.NewString(), StreamID: callID + "_leg0", Label: "leg0", Codec: str("PCMU"), RecordingPath: str("/r/leg0.wav"), StartTime: start},
		{ID: uuid.NewString(), StreamID: callID + "_leg1", Label: "leg1", RecordingPath: str("/r/leg1.wav"), StartTime: start},
	}
	cdr := &CDR{
		ID: uuid.NewString(), NodeID: cfg.NodeID, CallID: callID, StartTime: start, EndTime: &end,
		Duration: &dur, RecordingPath: final.RecordingPath, Transport: "tls", SourceIP: "192.0.2.10",
		ParticipantCount: 3, StreamCount: 2, Status: "completed",
		CallerID: str("tel:+15551234567"), CalleeID: str("sip:agent@pbx"),
		UCID: str("00FA080018803B69810C6D"), GenesysInteractionID: str("gen-42"), AvayaVDN: str("4000"),
	}
	require.NoError(t, repo.FinishCall(ctx, final, streams, cdr))
	require.NoError(t, repo.FinishCall(ctx, final, streams, cdr), "retrying a committed op is harmless")

	got, err := repo.GetSessionByCallID(callID)
	require.NoError(t, err)
	assert.Equal(t, session.ID, got.ID)
	assert.Equal(t, "completed", got.Status)
	assert.Equal(t, "node-it", got.NodeID)
	assert.Equal(t, 3, got.Participants)
	assert.Equal(t, final.RecordingPath, got.RecordingPath)
	assert.Equal(t, 5061, got.SourcePort)
	assert.Zero(t, got.LocalPort, "NULL maps back to zero")
	assert.True(t, got.StartTime.Equal(start))
	require.NotNil(t, got.EndTime)
	assert.True(t, got.EndTime.Equal(end))

	ps, err := repo.GetParticipantsBySession(session.ID)
	require.NoError(t, err)
	require.Len(t, ps, 3)
	types := map[string]string{}
	for _, p := range ps {
		types[p.ParticipantID] = p.Type
	}
	assert.Equal(t, map[string]string{"p1": "caller", "p2": "callee", "p3": "observer"}, types)

	ss, err := repo.GetStreamsBySession(session.ID)
	require.NoError(t, err)
	require.Len(t, ss, 2)
	assert.Equal(t, "/r/leg0.wav", *ss[0].RecordingPath)

	gotCDR, err := repo.GetCDRByCallID(callID)
	require.NoError(t, err)
	assert.Equal(t, session.ID, gotCDR.SessionID)
	assert.Equal(t, "tel:+15551234567", *gotCDR.CallerID)
	assert.Equal(t, "00FA080018803B69810C6D", *gotCDR.UCID)
	require.NotNil(t, gotCDR.GenesysInteractionID)
	assert.Equal(t, "gen-42", *gotCDR.GenesysInteractionID)
	require.NotNil(t, gotCDR.AvayaVDN)
	assert.Equal(t, "4000", *gotCDR.AvayaVDN)

	found, total, err := repo.SearchSessions(SessionFilters{NodeID: cfg.NodeID, Status: "completed", Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, found, 1)

	// Transcripts are searchable through the generated tsvector column.
	require.NoError(t, repo.CreateTranscription(ctx, &Transcription{
		SessionID: session.ID, StreamID: str(callID + "_leg0"), Provider: "test", Language: "en-US",
		Text: "I would like to cancel my subscription", StartTime: start, IsFinal: true,
	}))
	var hits int
	require.NoError(t, db.SQL().QueryRow(
		`SELECT count(*) FROM transcriptions WHERE text_search @@ plainto_tsquery('simple', 'cancel subscription')`).Scan(&hits))
	assert.Equal(t, 1, hits)

	require.NoError(t, repo.CreateEvent(ctx, &Event{SessionID: &session.ID, Type: "session_end", Level: "info",
		Message: "done", Source: "test", Metadata: map[string]interface{}{"k": "v"}}))

	// GDPR erase removes everything for the call.
	paths, err := repo.DeleteCallData(callID)
	require.NoError(t, err)
	assert.Equal(t, []string{"/r/leg0.wav", "/r/leg1.wav", final.RecordingPath}, paths)
	_, err = repo.GetSessionByCallID(callID)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = repo.GetCDRByCallID(callID)
	assert.ErrorIs(t, err, ErrNotFound)
	for _, table := range []string{"participants", "streams", "cdr", "transcriptions", "events"} {
		var n int
		require.NoError(t, db.SQL().QueryRow("SELECT count(*) FROM "+table).Scan(&n))
		assert.Zero(t, n, table)
	}
}

func TestIntegrationMarkInterruptedSessionsOnlyTouchesOwnNode(t *testing.T) {
	cfg := testConfig(t)
	db := openTestDB(t, cfg)
	ctx := context.Background()
	require.NoError(t, db.Migrate(ctx))
	repo := NewRepository(db, testLogger())

	for _, node := range []string{"node-a", "node-a", "node-b"} {
		require.NoError(t, repo.CreateSession(ctx, &Session{
			NodeID: node, CallID: uuid.NewString(), SessionID: uuid.NewString(), StartTime: time.Now(),
		}))
	}

	n, err := repo.MarkInterruptedSessions(ctx, "node-a")
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)

	var active int
	require.NoError(t, db.SQL().QueryRow(`SELECT count(*) FROM sessions WHERE status = 'active' AND node_id = 'node-b'`).Scan(&active))
	assert.Equal(t, 1, active, "another node's live calls are untouched")
}

func TestIntegrationConstraintViolationIsPermanent(t *testing.T) {
	cfg := testConfig(t)
	db := openTestDB(t, cfg)
	ctx := context.Background()
	require.NoError(t, db.Migrate(ctx))
	repo := NewRepository(db, testLogger())

	// A CDR for a session that does not exist violates the foreign key.
	err := repo.CreateCDR(ctx, &CDR{SessionID: uuid.NewString(), NodeID: "n", CallID: "c", StartTime: time.Now(), Status: "completed"})
	require.Error(t, err)
	assert.False(t, IsTransient(err))

	// A server that is not there is transient.
	bad := cfg
	bad.Port = "1"
	bad.ConnectTimeout = time.Second
	_, err = Open(ctx, bad, testLogger())
	require.Error(t, err)
	assert.True(t, IsTransient(err))
}

// storeCall writes a finished call with one recorded leg.
func storeCall(t *testing.T, repo *Repository, callID, legPath, combinedPath string, start time.Time) {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	require.NoError(t, repo.StartCall(ctx, &Session{ID: id, NodeID: "n", CallID: callID, SessionID: uuid.NewString(), StartTime: start}, nil))
	require.NoError(t, repo.FinishCall(ctx,
		&Session{ID: id, Status: "completed", RecordingPath: combinedPath},
		[]*Stream{{StreamID: "leg0", Label: "leg0", RecordingPath: &legPath, StartTime: start}},
		&CDR{NodeID: "n", CallID: callID, StartTime: start, Status: "completed", RecordingPath: combinedPath}))
}

func countRows(t *testing.T, db *DB, table string) int {
	t.Helper()
	var n int
	require.NoError(t, db.SQL().QueryRow("SELECT count(*) FROM "+table).Scan(&n))
	return n
}

func TestIntegrationEraseCoversEverySessionOfTheCall(t *testing.T) {
	db := openTestDB(t, testConfig(t))
	require.NoError(t, db.Migrate(context.Background()))
	repo := NewRepository(db, testLogger())

	now := time.Now().UTC()
	storeCall(t, repo, "same@sbc", "/r/old-leg0.wav", "/r/old.wav", now.Add(-time.Hour))
	storeCall(t, repo, "same@sbc", "/r/new-leg0.wav", "/r/new.wav", now.Add(-time.Minute))
	storeCall(t, repo, "other@sbc", "/r/other-leg0.wav", "/r/other.wav", now.Add(-time.Minute))

	paths, err := repo.DeleteCallData("same@sbc")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"/r/old-leg0.wav", "/r/old.wav", "/r/new-leg0.wav", "/r/new.wav"}, paths)
	assert.Equal(t, 1, countRows(t, db, "sessions"), "the other call is untouched")
	assert.Equal(t, 1, countRows(t, db, "streams"))
}

func TestIntegrationEraseFailureDeletesNothing(t *testing.T) {
	db := openTestDB(t, testConfig(t))
	require.NoError(t, db.Migrate(context.Background()))
	repo := NewRepository(db, testLogger())
	storeCall(t, repo, "c@sbc", "/r/leg0.wav", "/r/c.wav", time.Now().Add(-time.Minute))

	// Make the lookup of the per-leg paths fail.
	_, err := db.SQL().Exec("ALTER TABLE streams RENAME COLUMN recording_path TO hidden")
	require.NoError(t, err)
	_, err = repo.DeleteCallData("c@sbc")
	require.Error(t, err)
	for _, table := range []string{"sessions", "streams", "cdr"} {
		assert.Equal(t, 1, countRows(t, db, table), table)
	}
	assert.Zero(t, countRows(t, db, "erased_calls"))

	_, err = db.SQL().Exec("ALTER TABLE streams RENAME COLUMN hidden TO recording_path")
	require.NoError(t, err)
	paths, err := repo.DeleteCallData("c@sbc")
	require.NoError(t, err)
	assert.Equal(t, []string{"/r/c.wav", "/r/leg0.wav"}, paths, "a retry still finds every path")
}

func TestIntegrationPendingWritesCannotRestoreAnErasedCall(t *testing.T) {
	db := openTestDB(t, testConfig(t))
	ctx := context.Background()
	require.NoError(t, db.Migrate(ctx))
	repo := NewRepository(db, testLogger())

	start := time.Now().UTC().Add(-time.Minute)
	pending := &Session{ID: uuid.NewString(), NodeID: "n", CallID: "c@sbc", SessionID: "r", StartTime: start}
	finish := func(id string) error {
		return repo.FinishCall(ctx, &Session{ID: id, Status: "completed"}, nil,
			&CDR{NodeID: "n", CallID: "c@sbc", StartTime: start, Status: "completed"})
	}

	// A missing session row alone does not mean that the call was erased.
	err := finish(pending.ID)
	require.ErrorIs(t, err, ErrNotFound)
	assert.NotErrorIs(t, err, ErrCallErased)
	assert.False(t, IsTransient(err))

	// Erased before its first write reached the database.
	_, err = repo.DeleteCallData("c@sbc")
	require.NoError(t, err)
	err = repo.StartCall(ctx, pending, []*Participant{{ParticipantID: "p"}})
	require.ErrorIs(t, err, ErrCallErased)
	assert.False(t, IsTransient(err))
	require.ErrorIs(t, finish(pending.ID), ErrCallErased)
	for _, table := range []string{"sessions", "participants", "streams", "cdr"} {
		assert.Zero(t, countRows(t, db, table), table)
	}

	// The marker does not store the Call-ID itself.
	var readable bool
	require.NoError(t, db.SQL().QueryRow(`SELECT encode(call_id_hash, 'escape') LIKE '%c@sbc%' FROM erased_calls`).Scan(&readable))
	assert.False(t, readable)

	// A later call that reuses the Call-ID is stored normally.
	storeCall(t, repo, "c@sbc", "/r/leg0.wav", "/r/c.wav", time.Now().UTC().Add(time.Second))
	assert.Equal(t, 1, countRows(t, db, "cdr"))
}

func TestIntegrationEraseRacingWithStart(t *testing.T) {
	db := openTestDB(t, testConfig(t))
	ctx := context.Background()
	require.NoError(t, db.Migrate(ctx))
	repo := NewRepository(db, testLogger())

	for i := 0; i < 50; i++ {
		callID := fmt.Sprintf("race-%d", i)
		s := &Session{ID: uuid.NewString(), NodeID: "n", CallID: callID, SessionID: "r", StartTime: time.Now().UTC().Add(-time.Second)}
		var wg sync.WaitGroup
		var startErr, eraseErr error
		wg.Add(2)
		go func() { defer wg.Done(); startErr = repo.StartCall(ctx, s, nil) }()
		go func() { defer wg.Done(); _, eraseErr = repo.DeleteCallData(callID) }()
		wg.Wait()
		require.NoError(t, eraseErr)
		if startErr != nil {
			require.ErrorIs(t, startErr, ErrCallErased)
		}
	}
	assert.Zero(t, countRows(t, db, "sessions"), "whichever commits first, no erased call remains")
}

// stallingProxy forwards TCP connections to target until a client sends
// trigger; from then on nothing is forwarded any more, but connections stay
// open, like a server that stopped replying.
func stallingProxy(t *testing.T, target, trigger string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = ln.Close() })

	var stalled atomic.Bool
	forward := func(dst, src net.Conn, fromClient bool) {
		buf := make([]byte, 64*1024)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			if fromClient && bytes.Contains(buf[:n], []byte(trigger)) {
				stalled.Store(true)
			}
			if stalled.Load() {
				continue
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				return
			}
			go func() {
				<-done
				_ = client.Close()
				_ = server.Close()
			}()
			go forward(server, client, true)
			go forward(client, server, false)
		}
	}()
	return ln.Addr().String()
}

func TestIntegrationMigrationCleanupIsBounded(t *testing.T) {
	cfg := testConfig(t)
	if cfg.SSLMode != "disable" {
		t.Skip("needs an unencrypted connection")
	}
	host, port, err := net.SplitHostPort(stallingProxy(t, net.JoinHostPort(cfg.Host, cfg.Port), "pg_advisory_unlock"))
	require.NoError(t, err)
	cfg.Host, cfg.Port = host, port
	db := openTestDB(t, cfg)

	result := make(chan error, 1)
	go func() { result <- db.Migrate(context.Background()) }()
	select {
	case err := <-result:
		assert.NoError(t, err, "the migrations themselves were applied")
	case <-time.After(20 * time.Second):
		t.Fatal("migration cleanup hung on a server that stopped replying")
	}
}
