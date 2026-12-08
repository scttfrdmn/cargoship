package cmd

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCancelOnSignals_StopKeepsAQueuedSignal pins #2038 item 1. stop
// released the signals and closed done without waiting for the handler's
// goroutine, so a signal already delivered, but not yet taken, was lost when
// the goroutine's select picked done, or was recorded only after the caller
// read caught. The command then exited 0 and said nothing of the Ctrl-C.
// stop now waits for the goroutine and keeps a signal still queued, so
// caught reports it.
func TestCancelOnSignals_StopKeepsAQueuedSignal(t *testing.T) {
	// The goroutine and stop race on each run; 500 runs lose one almost
	// surely if stop can lose it.
	for i := range 500 {
		ch := make(chan os.Signal, 1)
		ch <- syscall.SIGINT // delivered before stop, not yet taken
		ctx, caught, stop := cancelOnSignals(context.Background(), ch, func() {})
		stop()
		require.Equal(t, syscall.SIGINT, caught(), "run %d: a signal delivered before stop is caught", i)
		require.Error(t, ctx.Err(), "run %d", i)
	}
}

// TestCancelOnSignals_TheFirstSignalIsCaught pins that a signal the handler
// takes before stop is the one caught, and that the context is cancelled at
// once, not at stop. A second, queued as stop runs, doesn't replace it.
func TestCancelOnSignals_TheFirstSignalIsCaught(t *testing.T) {
	ch := make(chan os.Signal, 1)
	released := make(chan struct{}, 2)
	ctx, caught, stop := cancelOnSignals(context.Background(), ch, func() { released <- struct{}{} })
	ch <- syscall.SIGTERM
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the signal didn't cancel the context")
	}
	select {
	case <-released: // the handler released the signals: a second one ends the process
	case <-time.After(10 * time.Second):
		t.Fatal("the handler didn't release the signals")
	}
	ch <- syscall.SIGINT
	stop()
	assert.Equal(t, syscall.SIGTERM, caught())
}

// TestCancelOnSignals_StopWithNoSignal: stop with nothing delivered
// cancels the context and reports no signal, once however often it runs.
func TestCancelOnSignals_StopWithNoSignal(t *testing.T) {
	ch := make(chan os.Signal, 1)
	ctx, caught, stop := cancelOnSignals(context.Background(), ch, func() {})
	stop()
	stop()
	require.Error(t, ctx.Err())
	assert.Nil(t, caught())
}
