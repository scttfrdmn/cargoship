package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestGhostshipStopped_2392 pins how ghostship run ends on a signal (#2392
// item 2): a --once cycle the signal stopped exits 130 or 143 with its own
// error; one that failed on its own reports that failure, exit 1, with a
// warning; and the daemon exits as it did, 0, logging the signal.
func TestGhostshipStopped_2392(t *testing.T) {
	stoppedCycle := &cycleInterruptedError{uploadID: "u1", cause: errors.New("terminated signal received")}
	failed := errors.New("put chunk: access denied")
	for _, tc := range []struct {
		name string
		sig  os.Signal
		once bool
		err  error
		code int
		log  string
	}{
		{"no signal", nil, true, failed, ExitError, ""},
		{"no signal, completed", nil, true, nil, ExitOK, ""},
		{"--once, stopped", syscall.SIGTERM, true, fmt.Errorf("source /src: %w", stoppedCycle), ExitTerminated, ""},
		{"--once, stopped by SIGINT", syscall.SIGINT, true, stoppedCycle, ExitInterrupted, ""},
		{"--once, failed on its own", syscall.SIGTERM, true, failed, ExitError, "failed on its own"},
		{"--once, completed", syscall.SIGTERM, true, nil, ExitOK, ""},
		{"daemon", syscall.SIGTERM, false, nil, ExitOK, `msg="ghostship stopped" signal=SIGTERM`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log strings.Builder
			err := ghostshipStopped(slog.New(slog.NewTextHandler(&log, nil)), tc.sig, tc.once, tc.err)
			assert.Equal(t, tc.code, ExitCode(err), "%v", err)
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err, "the cycle's error is kept")
				assert.Equal(t, tc.err.Error(), err.Error(), "and reads as it did")
			}
			if tc.log == "" {
				assert.Empty(t, log.String())
			} else {
				assert.Contains(t, log.String(), tc.log)
			}
			if tc.code == ExitTerminated || tc.code == ExitInterrupted {
				assert.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}
