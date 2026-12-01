//go:build unix

package cmd

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCancelOnSignal: SIGTERM cancels the upload's context and is reported,
// so the upload can save its state and exit 143 (#1244). Before, upload ran on
// context.Background() and a signal killed it mid-run, saving nothing.
func TestCancelOnSignal(t *testing.T) {
	ctx, caught, stop := cancelOnSignal(context.Background())
	defer stop()
	require.Nil(t, caught())

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("SIGTERM did not cancel the context")
	}
	assert.Equal(t, syscall.SIGTERM, caught())
}

// TestCancelOnSignal_StopReleases: after stop the context is done and no
// signal is reported.
func TestCancelOnSignal_StopReleases(t *testing.T) {
	ctx, caught, stop := cancelOnSignal(context.Background())
	stop()
	stop() // idempotent
	<-ctx.Done()
	assert.Nil(t, caught())
}
