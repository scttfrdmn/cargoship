package cmd

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestInterruptedError_ExitCode: an interrupted upload exits 128 plus the
// signal number, and its message names --resume (#1244).
func TestInterruptedError_ExitCode(t *testing.T) {
	for _, tc := range []struct {
		sig  os.Signal
		want int
		name string
	}{
		{syscall.SIGINT, ExitInterrupted, "SIGINT"},
		{os.Interrupt, ExitInterrupted, "SIGINT"},
		{syscall.SIGTERM, ExitTerminated, "SIGTERM"},
	} {
		err := fmt.Errorf("wrapped: %w", &InterruptedError{Signal: tc.sig, UploadID: "20261201-abcd1234"})
		assert.Equal(t, tc.want, ExitCode(err), "%v", tc.sig)
		assert.Contains(t, err.Error(), "upload 20261201-abcd1234 interrupted by "+tc.name)
		assert.Contains(t, err.Error(), "--resume")
	}
	assert.Equal(t, 130, ExitInterrupted)
	assert.Equal(t, 143, ExitTerminated)
}

// TestInterruptedRun: a signal makes the run an interruption only if the run
// did not complete. One that arrived after the final manifest was written used
// to report "interrupted … run with --resume" and exit 130, and the next
// --resume then found a completed upload.
func TestInterruptedRun(t *testing.T) {
	ok := &pipeline.Result{Success: true}
	failed := &pipeline.Result{Success: false}
	interrupted := &pipeline.Result{Success: false, Interrupted: true}
	for _, tc := range []struct {
		name   string
		sig    os.Signal
		result *pipeline.Result
		err    error
		want   bool
	}{
		{"signal after a completed run", syscall.SIGINT, ok, nil, false},
		{"SIGTERM after a completed run", syscall.SIGTERM, ok, nil, false},
		{"signal, run interrupted", syscall.SIGINT, interrupted, nil, true},
		{"signal, run failed", syscall.SIGTERM, failed, nil, true},
		{"signal, run returned an error", syscall.SIGINT, failed, errors.New("context canceled"), true},
		{"signal, no result", syscall.SIGINT, nil, errors.New("failed to start stages"), true},
		{"no signal, completed", nil, ok, nil, false},
		{"no signal, failed", nil, failed, nil, false},
		{"no signal, error", nil, nil, errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, interruptedRun(tc.sig, tc.result, tc.err))
		})
	}
}
