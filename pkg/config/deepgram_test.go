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
