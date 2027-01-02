//go:build integration && unix

package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// startGhostship runs `cargoship ghostship ARGS...` in the background, and
// returns its output and a channel that receives its error.
func startGhostship(args ...string) (*lockedOut, <-chan error) {
	c := NewGhostshipCmd()
	out := &lockedOut{}
	c.SetOut(out)
	c.SetErr(out)
	c.SetArgs(args)
	c.SilenceErrors, c.SilenceUsage = true, true
	done := make(chan error, 1)
	go func() { done <- c.Execute() }()
	return out, done
}

// TestGhostshipRunOnce_ExitsAsAnInterruption_2392 pins #2392 item 2: a
// `ghostship run --once` that SIGINT or SIGTERM stopped mid-cycle exited 1,
// as a failed cycle does, though exit-codes.md gives 130 and 143 for a run a
// signal stopped, and cron or a systemd timer read it as a failure of the
// backup. It exits 130 or 143 now, with the cycle's own error.
func TestGhostshipRunOnce_ExitsAsAnInterruption_2392(t *testing.T) {
	for _, tc := range []struct {
		sig  syscall.Signal
		name string
		code int
	}{
		{syscall.SIGTERM, "SIGTERM", ExitTerminated},
		{syscall.SIGINT, "SIGINT", ExitInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			base := "ghostship-once-signal-2392-" + tc.name
			stored := pipeline.WriterPrefix(base, "w1")
			endpoint, hold, release := holdingEndpointVia(t, http.DefaultTransport)
			useEndpoint(t, endpoint)
			// Without this, a signal nothing else handles ends the test binary.
			keep := make(chan os.Signal, 1)
			signal.Notify(keep, tc.sig)
			defer signal.Stop(keep)

			out, done := startGhostship("run", src, "s3://"+e.bucket+"/"+base, "--writer-id", "w1", "--once",
				"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir())
			var id string
			require.Eventually(t, func() bool { id = stateUnder(e.bucket, stored); return hold.heldRequests() > 0 && id != "" },
				60*time.Second, 20*time.Millisecond, "the cycle must store its first chunk, and save its state, with a second chunk to hold")
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			require.NoError(t, syscall.Kill(syscall.Getpid(), tc.sig))
			var err error
			select {
			case err = <-done:
			case <-time.After(30 * time.Second):
				release()
				err = <-done
				t.Fatalf("the run didn't stop on %s, and ran on to %v\n%s", tc.name, err, out.String())
			}
			release()

			require.Error(t, err, out.String())
			assert.Equal(t, tc.code, ExitCode(err), "%v", err)
			var stopped *InterruptedError
			require.True(t, errors.As(err, &stopped), "%v", err)
			var cycle *cycleInterruptedError
			require.True(t, errors.As(err, &cycle), "the cycle's error is kept: %v", err)
			assert.ErrorContains(t, err, "cycle upload "+id+" interrupted")
			assert.NotContains(t, err.Error(), "--resume", "ghostship run has no --resume flag")
		})
	}
}

// TestGhostshipRunDaemon_ASignalStopsItWithExit0_2392 pins what #2392 item 2
// keeps for the daemon: a SIGTERM stops it with exit 0, which systemd takes
// as a clean stop, where an exit of 143 is a failed one unless the unit sets
// SuccessExitStatus=143. It logs the signal now, which it didn't. And the
// heartbeat of the cycle the signal stopped is written: it was written on
// the cancelled context, so it failed with "context canceled", and the
// fleet's status never recorded the interruption.
func TestGhostshipRunDaemon_ASignalStopsItWithExit0_2392(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const base = "ghostship-daemon-signal-2392"
	stored := pipeline.WriterPrefix(base, "w1")
	endpoint, hold, release := holdingEndpointVia(t, http.DefaultTransport)
	useEndpoint(t, endpoint)
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)

	out, done := startGhostship("run", src, "s3://"+e.bucket+"/"+base, "--writer-id", "w1",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir())
	var id string
	require.Eventually(t, func() bool { id = stateUnder(e.bucket, stored); return hold.heldRequests() > 0 && id != "" },
		60*time.Second, 20*time.Millisecond, "the cycle must store its first chunk, and save its state, with a second chunk to hold")
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	var err error
	select {
	case err = <-done:
	case <-time.After(60 * time.Second):
		release()
		t.Fatalf("the agent didn't stop on SIGTERM, and ran on to %v\n%s", <-done, out.String())
	}
	release()
	require.NoError(t, err, out.String())
	assert.Equal(t, ExitOK, ExitCode(err))
	assert.Contains(t, out.String(), `msg="ghostship stopped"`)
	assert.Contains(t, out.String(), "signal=SIGTERM")

	assert.NotContains(t, out.String(), "failed to write heartbeat")
	st, found, rerr := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, stored)
	require.NoError(t, rerr)
	require.True(t, found, "the stopped cycle's heartbeat is written:\n%s", out.String())
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK)
	assert.Contains(t, st.Sources[0].LastError, "cycle upload "+id+" interrupted (terminated signal received)",
		"the heartbeat records the interruption")
}
