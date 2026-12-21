package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestFleetMonitorStopped pins #2613: a `fleet monitor --once` check a signal
// stopped exits 130 or 143, as `ghostship run --once` does (#2392); one that
// judged the fleet before the stop, or failed on its own, reports that; and
// the interval loop, a daemon a stop ends, exits as it did.
func TestFleetMonitorStopped(t *testing.T) {
	stale := errors.New("1 stale writer(s)")
	canceled := fmt.Errorf("list writers: %w", context.Canceled)
	for _, tc := range []struct {
		name string
		sig  os.Signal
		once bool
		err  error
		code int
		want string // in the error; "" for err itself
		warn bool
	}{
		{"--once, stopped by SIGINT", syscall.SIGINT, true, canceled, ExitInterrupted,
			"fleet monitor --once interrupted by SIGINT before its check completed; run it again", false},
		{"--once, stopped by SIGTERM", syscall.SIGTERM, true, canceled, ExitTerminated,
			"fleet monitor --once interrupted by SIGTERM before its check completed; run it again", false},
		{"--once, judged before the stop", syscall.SIGTERM, true, stale, ExitError, "", true},
		{"--once, healthy before the stop", syscall.SIGTERM, true, nil, ExitOK, "", false},
		{"--once, no signal", nil, true, canceled, ExitError, "", false},
		{"the daemon", syscall.SIGTERM, false, nil, ExitOK, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			err := fleetMonitorStopped(slog.New(slog.NewTextHandler(&log, nil)), tc.sig, tc.once, tc.err)
			assert.Equal(t, tc.code, ExitCode(err), "%v", err)
			if tc.want != "" {
				assert.EqualError(t, err, tc.want)
				var stopped *InterruptedError
				assert.True(t, errors.As(err, &stopped))
			} else {
				assert.Equal(t, tc.err, err)
			}
			assert.Equal(t, tc.warn, bytes.Contains(log.Bytes(), []byte("a signal arrived as the check failed on its own")),
				log.String())
		})
	}
}
