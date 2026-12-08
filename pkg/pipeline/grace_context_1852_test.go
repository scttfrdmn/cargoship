package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGraceContext pins the context a rebalance finishes on once its
// manifest is stored (#1852 review, nit 2): its parent's cancellation
// reaches it only after the grace, a run that isn't interrupted isn't
// bounded, and its own cancel ends it at once.
func TestGraceContext(t *testing.T) {
	t.Run("an interrupt ends it after the grace", func(t *testing.T) {
		parent, interrupt := context.WithCancel(context.Background())
		g, cancel := graceContext(parent, 50*time.Millisecond)
		defer cancel()
		interrupt()
		require.NoError(t, g.Err(), "the grace has begun, not ended")
		select {
		case <-g.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the grace never ended")
		}
		assert.ErrorIs(t, g.Err(), context.Canceled)
	})
	t.Run("no interrupt, no bound", func(t *testing.T) {
		g, cancel := graceContext(context.Background(), 10*time.Millisecond)
		defer cancel()
		select {
		case <-g.Done():
			t.Fatal("a run that isn't interrupted was bounded")
		case <-time.After(100 * time.Millisecond):
		}
		cancel()
		assert.ErrorIs(t, g.Err(), context.Canceled)
	})
	t.Run("its cancel ends it during the grace", func(t *testing.T) {
		parent, interrupt := context.WithCancel(context.Background())
		g, cancel := graceContext(parent, time.Hour)
		interrupt()
		cancel()
		assert.ErrorIs(t, g.Err(), context.Canceled)
	})
}
