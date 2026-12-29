package sip

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"siprec-server/pkg/audio"
	"siprec-server/pkg/cdr"
	"siprec-server/pkg/database"
	"siprec-server/pkg/media"
	"siprec-server/pkg/siprec"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// finishedCalls is a cdr.Store that keeps what FinishCall receives.
type finishedCalls struct {
	mu       sync.Mutex
	sessions []*database.Session
	streams  [][]*database.Stream
	cdrs     []*database.CDR
}

func (f *finishedCalls) StartCall(context.Context, *database.Session, []*database.Participant) error {
	return nil
}

func (f *finishedCalls) UpdateCall(context.Context, string, int, []*database.Participant) error {
	return nil
}

func (f *finishedCalls) FinishCall(_ context.Context, s *database.Session, st []*database.Stream, c *database.CDR) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, s)
	f.streams = append(f.streams, st)
	f.cdrs = append(f.cdrs, c)
	return nil
}

// startTwoLegCall registers an active call with two open leg recordings, the
// way an INVITE does.
func startTwoLegCall(t *testing.T, store cdr.Store) (*Handler, *cdr.CDRService, *CallState, map[string]*media.RTPForwarder) {
	t.Helper()
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	handler := &Handler{Logger: logger, Config: &Config{MediaConfig: &media.Config{}}, ActiveCalls: NewShardedMap(4)}
	server := NewCustomSIPServer(logger, handler)
	handler.Server = server
	svc := cdr.NewCDRService(store, cdr.CDRConfig{NodeID: "n"}, logger)
	handler.SetCDRService(svc)

	session := &siprec.RecordingSession{ID: "rec-1", StartTime: time.Now()}
	require.NoError(t, svc.StartSession(cdr.SessionInfo{RecordingSessionID: session.ID, CallID: "call-1"}))

	dir := t.TempDir()
	legs := map[string]*media.RTPForwarder{}
	for _, label := range []string{"leg0", "leg1"} {
		file, err := os.Create(filepath.Join(dir, "call-1"+label+".wav"))
		require.NoError(t, err)
		legs[label] = &media.RTPForwarder{
			Logger: logger, CallUUID: "call-1_" + label, StopChan: make(chan struct{}),
			RecordingPath: file.Name(), RecordingFile: file,
		}
	}
	callState := &CallState{
		CallID: "call-1", State: "connected", RecordingSession: session, LastActivity: time.Now(),
		RTPForwarder:     legs["leg0"],
		RTPForwarders:    []*media.RTPForwarder{legs["leg0"], legs["leg1"]},
		StreamForwarders: map[string]*media.RTPForwarder{"leg0": legs["leg0"], "leg1": legs["leg1"]},
	}
	server.callStates["call-1"] = callState
	server.syncCallToActiveList("call-1", callState)
	return handler, svc, callState, legs
}

func streamPaths(streams []*database.Stream) []string {
	var paths []string
	for _, s := range streams {
		if s.RecordingPath != nil {
			paths = append(paths, *s.RecordingPath)
		}
	}
	return paths
}

func TestFinalizeCallPersistsConvertedRecordingPaths(t *testing.T) {
	store := &finishedCalls{}
	handler, svc, callState, legs := startTwoLegCall(t, store)
	var want []string
	for _, label := range []string{"leg0", "leg1"} {
		f := legs[label]
		// Without an FFmpeg executable the encoder copies the file, which is
		// all this test needs.
		f.AudioEncoder = audio.NewAudioEncoder(&audio.EncoderConfig{Format: audio.FormatMP3}, handler.Logger)
		f.TargetFormat = "mp3"
		want = append(want, f.RecordingPath[:len(f.RecordingPath)-len("wav")]+"mp3")
	}

	handler.Server.finalizeCall("call-1", callState, "terminated")
	svc.Close()

	require.Len(t, store.streams, 1)
	assert.Equal(t, want, streamPaths(store.streams[0]))
	for _, p := range streamPaths(store.streams[0]) {
		assert.FileExists(t, p)
	}
	assert.Equal(t, "completed", store.cdrs[0].Status)
	assert.Equal(t, want[0], store.cdrs[0].RecordingPath)
}

func TestShutdownPersistsEveryLegOfActiveCalls(t *testing.T) {
	store := &finishedCalls{}
	handler, svc, _, legs := startTwoLegCall(t, store)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, handler.Shutdown(ctx))
	assert.Zero(t, handler.GetActiveCallCount())
	svc.Close()

	require.Len(t, store.streams, 1)
	assert.Equal(t, []string{legs["leg0"].RecordingPath, legs["leg1"].RecordingPath}, streamPaths(store.streams[0]))
	assert.Equal(t, "terminated", store.sessions[0].Status)
	assert.Equal(t, "partial", store.cdrs[0].Status)
	for label, f := range legs {
		assert.Nil(t, f.RecordingFile, "%s must be closed", label)
	}
}

func TestShutdownIsBoundedWhenARecordingCannotBeClosed(t *testing.T) {
	store := &finishedCalls{}
	handler, svc, callState, legs := startTwoLegCall(t, store)
	want := []string{legs["leg0"].RecordingPath, legs["leg1"].RecordingPath}

	// leg1 is stuck, e.g. in a slow upload.
	release := make(chan struct{})
	stuck := &blockingStorage{release: release}
	legs["leg1"].Storage = stuck
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	handler.Server.releaseActiveRecordings(ctx)
	assert.Less(t, time.Since(start), 3*time.Second)
	svc.Close()
	require.Len(t, store.streams, 1)
	assert.Equal(t, want, streamPaths(store.streams[0]), "the legs are known even though teardown did not finish")

	close(release)
	callState.finalizeOnce.Do(func() {}) // wait for the teardown goroutine
}

type blockingStorage struct{ release chan struct{} }

func (b *blockingStorage) Upload(string, *siprec.RecordingSession, string) error {
	<-b.release
	return nil
}
func (b *blockingStorage) Delete(string, *siprec.RecordingSession, string) error { return nil }
func (b *blockingStorage) KeepLocalCopy() bool                                   { return true }
