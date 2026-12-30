package cmd

import (
	"context"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCancelOnSignals_ASignalIsItsContextsCause pins #2991's way of telling
// a stop signal from the handler's own stop: both cancel the run's
// context, and only a signal bounds the budget gate's holds' final writes
// (boundBudgetHolds). The signal is the context's cause, which a child, as
// a cycle's context is of a ghostship agent's, has too; the cause is still
// a cancel, and reads as signal.NotifyContext's does.
func TestCancelOnSignals_ASignalIsItsContextsCause(t *testing.T) {
	for _, tc := range []struct {
		name string
		send os.Signal // sent before stop, nil for none
		want os.Signal
	}{
		{"a signal", syscall.SIGTERM, syscall.SIGTERM},
		{"a stop with none", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan os.Signal, 1)
			ctx, caught, stop := cancelOnSignals(context.Background(), ch, func() {})
			child, cancel := context.WithCancel(ctx)
			defer cancel()
			if tc.send != nil {
				ch <- tc.send
				<-ctx.Done()
			}
			stop()
			require.Error(t, ctx.Err())
			assert.Equal(t, tc.want, caught())
			assert.Equal(t, tc.want, stopSignalOf(ctx), "the run's context")
			assert.Equal(t, tc.want, stopSignalOf(child), "a child of it")
			require.ErrorIs(t, context.Cause(ctx), context.Canceled, "still a cancel")
			if tc.want != nil {
				assert.EqualError(t, context.Cause(ctx), "terminated signal received")
			}
		})
	}
	t.Run("a live context", func(t *testing.T) {
		assert.Nil(t, stopSignalOf(context.Background()))
	})
}
