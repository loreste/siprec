package stt

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// namedProvider reports a real provider's name without contacting its service.
type namedProvider struct {
	name  string
	calls int
}

func (p *namedProvider) Initialize() error { return nil }
func (p *namedProvider) Name() string      { return p.name }
func (p *namedProvider) StreamToText(context.Context, io.Reader, string) error {
	p.calls++
	return nil
}

func TestConfiguredVendorReachesProvider(t *testing.T) {
	for vendor, real := range map[string]Provider{
		"amazon":   &AmazonTranscribeProvider{},
		"azure":    &AzureSpeechProvider{},
		"deepgram": &DeepgramProviderEnhanced{},
		"google":   &GoogleProviderEnhanced{},
		"openai":   &OpenAIProvider{},
	} {
		t.Run(vendor, func(t *testing.T) {
			provider := &namedProvider{name: real.Name()}
			m := NewProviderManager(logrus.New(), vendor, []string{vendor})
			require.NoError(t, m.RegisterProvider(provider))

			require.NoError(t, m.StreamToProvider(context.Background(), "", strings.NewReader("audio"), "call-1"))
			require.NoError(t, m.StreamToProvider(context.Background(), real.Name(), strings.NewReader("audio"), "call-2"))
			require.Equal(t, 2, provider.calls)
		})
	}
}
