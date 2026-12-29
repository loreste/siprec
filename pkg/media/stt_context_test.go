package media

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestContextWithGraceOutlivesCall(t *testing.T) {
	const grace = 200 * time.Millisecond
	callCtx, hangUp := context.WithCancel(context.Background())
	ctx, cancel := contextWithGrace(callCtx, grace)
	defer cancel()

	hungUpAt := time.Now()
	hangUp()
	select {
	case <-ctx.Done():
		require.GreaterOrEqual(t, time.Since(hungUpAt), grace, "cancelled before the grace period")
	case <-time.After(5 * time.Second):
		t.Fatal("not cancelled after the grace period")
	}
}

func TestContextWithGraceCancel(t *testing.T) {
	ctx, cancel := contextWithGrace(context.Background(), time.Hour)
	cancel()
	require.Error(t, ctx.Err())
}
