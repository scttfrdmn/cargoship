package cmd

import (
	"context"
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
// --resume then found a completed upload. #2038 review, Low 1: and only if the
// run stopped for it. One that failed on its own as the signal arrived was an
// interruption too, so it exited 130 and said to --resume what its cleanup
// may have removed.
func TestInterruptedRun(t *testing.T) {
	ok := &pipeline.Result{Success: true}
	failed := &pipeline.Result{Success: false}
	interrupted := &pipeline.Result{Success: false, Interrupted: true,
		Errors: []error{fmt.Errorf("upload interrupted: %w", context.Canceled)}}
	unconfirmed := &pipeline.Result{Success: false, Interrupted: true,
		Errors: []error{&pipeline.ManifestUnconfirmedError{WriteErr: errors.New("timeout"), ReadErr: errors.New("timeout")}}}
	canceled := fmt.Errorf("failed to start stages: %w", context.Canceled)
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
		{"signal, run interrupted, with an error", syscall.SIGINT, interrupted, errors.New("scan failed"), true},
		{"signal, run failed on its own", syscall.SIGTERM, failed, nil, false},
		{"signal, run failed on its own with an error", syscall.SIGINT, failed, errors.New("scan failed"), false},
		{"signal, the manifest unconfirmed on its own", syscall.SIGINT, unconfirmed, nil, false},
		{"signal, no result, cancelled", syscall.SIGINT, nil, canceled, true},
		{"signal, no result, failed on its own", syscall.SIGINT, nil, errors.New("failed to start stages"), false},
		{"no signal, completed", nil, ok, nil, false},
		{"no signal, failed", nil, failed, nil, false},
		{"no signal, interrupted", nil, interrupted, nil, false},
		{"no signal, cancelled", nil, nil, canceled, false},
		{"no signal, error", nil, nil, errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, interruptedRun(tc.sig, tc.result, tc.err))
		})
	}
}
