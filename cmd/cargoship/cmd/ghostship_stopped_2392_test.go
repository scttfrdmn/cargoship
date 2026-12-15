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
	"time"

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

// TestHeartbeatContext_2392 pins the context a cycle's heartbeat is written
// on: one the agent's doesn't cancel, before the write or during it (the
// #2392 review), with the live bound, and the stop bound from when the
// agent's context is done.
//
// Round 2: the bounds are pinned at their values, 2 minutes live and 10
// seconds stopping (the test compared the deadline with the constant
// itself), and a bound that ends the write is its context's cause, which
// the warning logs.
func TestHeartbeatContext_2392(t *testing.T) {
	agent, cancel := context.WithCancel(context.Background())
	ctx, done := heartbeatContext(agent)
	deadline, ok := ctx.Deadline()
	assert.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(2*time.Minute), deadline, time.Second, "a live agent's write has 2 minutes")
	done()
	assert.Error(t, ctx.Err(), "its own cancel ends it")
	assert.NotErrorAs(t, context.Cause(ctx), new(*heartbeatBoundError), "no bound ended it")
	assert.NoError(t, agent.Err())

	const stop = 50 * time.Millisecond
	during, done := heartbeatContextWithin(agent, time.Hour, stop)
	defer done()
	cancel() // a signal during the write
	assert.NoError(t, during.Err(), "the agent's cancel doesn't end the write at once")
	assert.Eventually(t, func() bool { return during.Err() != nil }, 5*time.Second, 5*time.Millisecond,
		"it ends the write the stop bound later")
	assertStopBound(t, during, stop)

	before, done2 := heartbeatContextWithin(agent, time.Hour, stop) // a signal before it
	defer done2()
	assert.NoError(t, before.Err())
	assert.Eventually(t, func() bool { return before.Err() != nil }, 5*time.Second, 5*time.Millisecond)
	assertStopBound(t, before, stop)

	// heartbeatContext's own stop bound: a write begun once the agent is
	// stopping has 10 seconds.
	stopping, done3 := heartbeatContext(agent)
	defer done3()
	deadline, ok = stopping.Deadline()
	assert.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(10*time.Second), deadline, time.Second, "a stopping agent's write has 10 seconds")
}

// assertStopBound checks that ctx was ended by its stop bound, stop, and
// that the warning of a write it ended says the agent was stopping.
func assertStopBound(t *testing.T, ctx context.Context, stop time.Duration) {
	t.Helper()
	var bound *heartbeatBoundError
	if assert.ErrorAs(t, context.Cause(ctx), &bound) {
		assert.True(t, bound.stopping)
		assert.Equal(t, stop, bound.bound)
	}
	assert.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
	sdk := fmt.Errorf("put writer status: operation error S3: PutObject, %w", ctx.Err())
	got := fmt.Sprint(heartbeatFailure(sdk, context.Cause(ctx), true))
	assert.Contains(t, got, "stopping true")
	assert.Contains(t, got, "cause the agent was stopping, and its heartbeat ran out of its "+stop.String()+" stop bound", got)
}

// TestHeartbeatFailure_2392 pins the warning's fields of a write that failed
// on its own, with no bound to blame.
func TestHeartbeatFailure_2392(t *testing.T) {
	err := errors.New("put writer status: access denied")
	assert.Equal(t, []any{"err", err, "stopping", false}, heartbeatFailure(err, nil, false))
	live := &heartbeatBoundError{bound: 2 * time.Minute}
	assert.Equal(t, []any{"err", err, "stopping", false, "cause", "the heartbeat ran out of its 2m0s bound"},
		heartbeatFailure(err, live, false))
}
