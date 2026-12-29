package config

import (
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestDeepgramUseWebSocket(t *testing.T) {
	for value, want := range map[string]bool{"": true, "true": true, "false": false} {
		t.Setenv("DEEPGRAM_USE_WEBSOCKET", value)
		var cfg DeepgramSTTConfig
		require.NoError(t, loadDeepgramSTTConfig(logrus.New(), &cfg))
		require.Equal(t, want, cfg.UseWebSocket, "DEEPGRAM_USE_WEBSOCKET=%q", value)
	}
}

// Calls are decoded to PCM before they reach the provider.
func TestDeepgramDefaultEncodingMatchesDecodedAudio(t *testing.T) {
	t.Setenv("DEEPGRAM_ENCODING", "")
	var cfg DeepgramSTTConfig
	require.NoError(t, loadDeepgramSTTConfig(logrus.New(), &cfg))
	require.Equal(t, "linear16", cfg.Encoding)
}
