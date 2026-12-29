//go:build integration

package cdr

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strconv"
	"testing"
	"time"

	"siprec-server/pkg/database"
	"siprec-server/pkg/siprec"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newIntegrationRepo returns a migrated repository in a schema of its own.
func newIntegrationRepo(t *testing.T) (*database.Repository, *database.DB) {
	t.Helper()
	dsn := os.Getenv("SIPREC_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("SIPREC_TEST_PG_DSN not set")
	}
	pc, err := pgconn.ParseConfig(dsn)
	require.NoError(t, err)

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "siprec_it_" + hex.EncodeToString(b)
	sslMode := "disable"
	if pc.TLSConfig != nil {
		sslMode = "require"
	}
	cfg := database.Config{
		Host: pc.Host, Port: strconv.Itoa(int(pc.Port)), Database: pc.Database,
		Username: pc.User, Password: pc.Password, Schema: schema,
		SSLMode: sslMode, TargetSessionAttrs: "any", ApplicationName: "siprec-it",
		ConnectTimeout: 5 * time.Second, QueryTimeout: 5 * time.Second,
		MaxOpenConns: 5, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, ConnMaxIdleTime: time.Minute,
		AutoMigrate: true, NodeID: "node-it", WriteQueueSize: 100, WriteWorkers: 2,
	}

	ctx := context.Background()
	db, err := database.Open(ctx, cfg, quietLogger())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.SQL().Exec("DROP SCHEMA IF EXISTS " + pgx.Identifier{schema}.Sanitize() + " CASCADE")
		_ = db.Close()
	})
	require.NoError(t, db.Migrate(ctx))
	repo := database.NewRepository(db, quietLogger())
	return repo, db
}

// TestIntegrationServiceWithPostgres runs the CDR service and its async
// writer against a real repository (SIPREC_TEST_PG_DSN; see
// pkg/database/integration_test.go) and checks the stored rows.
func TestIntegrationServiceWithPostgres(t *testing.T) {
	repo, _ := newIntegrationRepo(t)
	svc := newTestService(repo, 100, 2)

	callID := "B2B.123@sbc"
	info := SessionInfo{
		RecordingSessionID: "rec-1",
		CallID:             callID,
		RemoteAddr:         "192.0.2.10:5060",
		Transport:          "udp",
		MetadataXML:        []byte("<recording/>"),
		SDP:                []byte("v=0"),
		Participants: []siprec.Participant{
			{ID: siprec.CallingParticipantID, CommunicationIDs: []siprec.CommunicationID{{Value: "tel:+15550001111"}}},
			{ID: "agent", DisplayName: "Agent", CommunicationIDs: []siprec.CommunicationID{{Value: "sip:agent@pbx"}}},
		},
	}
	require.NoError(t, svc.StartSession(info))
	require.NoError(t, svc.SetStreams("rec-1", []StreamInfo{
		{StreamID: callID + "_leg0", Label: "leg0", RecordingPath: "/rec/B2B123leg0.wav", Codec: "PCMA", SampleRate: 8000},
		{StreamID: callID + "_leg1", Label: "leg1", RecordingPath: "/rec/B2B123leg1.wav", Codec: "PCMA", SampleRate: 8000},
	}))
	require.NoError(t, svc.EndSession("rec-1", "completed", nil))

	// A second call still active at shutdown is closed out by Close.
	info2 := info
	info2.RecordingSessionID, info2.CallID = "rec-2", "other@sbc"
	require.NoError(t, svc.StartSession(info2))
	svc.Close()

	sess, err := repo.GetSessionByCallID(callID)
	require.NoError(t, err)
	assert.Equal(t, "completed", sess.Status)
	assert.Equal(t, "rec-1", sess.SessionID)
	assert.Equal(t, "/rec/B2B123leg0.wav", sess.RecordingPath)

	parts, err := repo.GetParticipantsBySession(sess.ID)
	require.NoError(t, err)
	assert.Len(t, parts, 2)

	streams, err := repo.GetStreamsBySession(sess.ID)
	require.NoError(t, err)
	require.Len(t, streams, 2)
	assert.Equal(t, "/rec/B2B123leg1.wav", *streams[1].RecordingPath)

	c, err := repo.GetCDRByCallID(callID)
	require.NoError(t, err)
	assert.Equal(t, sess.ID, c.SessionID)
	assert.Equal(t, "tel:+15550001111", *c.CallerID)
	assert.Equal(t, "sip:agent@pbx", *c.CalleeID)
	assert.Equal(t, 2, c.StreamCount)

	other, err := repo.GetSessionByCallID("other@sbc")
	require.NoError(t, err)
	assert.Equal(t, "terminated", other.Status)
	oc, err := repo.GetCDRByCallID("other@sbc")
	require.NoError(t, err)
	assert.Equal(t, "partial", oc.Status)
}

// TestIntegrationEraseDuringCall erases a call that is still being recorded:
// its end must not store it again, and its recordings must be handed over for
// deletion.
func TestIntegrationEraseDuringCall(t *testing.T) {
	repo, db := newIntegrationRepo(t)
	svc := newTestService(repo, 100, 2)
	discarded := make(chan []string, 1)
	svc.SetErasedCallHandler(func(_ string, paths []string) { discarded <- paths })

	info := startInfo("rec-1")
	require.NoError(t, svc.StartSession(info))
	require.Eventually(t, func() bool {
		_, err := repo.GetSessionByCallID(info.CallID)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)

	paths, err := repo.DeleteCallData(info.CallID)
	require.NoError(t, err)
	assert.Empty(t, paths, "the recordings are not known to the database yet")

	require.NoError(t, svc.SetStreams("rec-1", []StreamInfo{{StreamID: "s0", Label: "leg0", RecordingPath: "/rec/leg0.wav"}}))
	require.NoError(t, svc.EndSession("rec-1", "completed", nil))
	svc.Close()

	select {
	case got := <-discarded:
		assert.Equal(t, []string{"/rec/leg0.wav"}, got)
	default:
		t.Error("the recordings of the erased call were not handed over")
	}
	for _, table := range []string{"sessions", "participants", "streams", "cdr"} {
		var n int
		require.NoError(t, db.SQL().QueryRow("SELECT count(*) FROM "+table).Scan(&n))
		assert.Zero(t, n, table)
	}
}
