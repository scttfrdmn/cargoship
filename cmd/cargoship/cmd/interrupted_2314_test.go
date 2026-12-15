package cmd

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/migration"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestInterruptedErrors_2314 pins the errors of the commands #2314 gave a
// signal handler, and of a ghostship cycle: each exits as an interruption
// does (130 for SIGINT, 143 for SIGTERM) where it is the command's, names
// what is kept, and names its own way on, never the --resume that only
// upload and create upload take.
func TestInterruptedErrors_2314(t *testing.T) {
	stop := func(sig syscall.Signal, id string) *InterruptedError {
		return &InterruptedError{Signal: sig, UploadID: id}
	}
	for _, tc := range []struct {
		name string
		err  error
		code int
		want []string
	}{
		{"sync", &syncInterruptedError{InterruptedError: stop(syscall.SIGTERM, "u1"), partial: true}, ExitTerminated,
			[]string{"sync upload u1 interrupted by SIGTERM: what it stored so far, its partial manifest and the resume " +
				"state are kept; run `cargoship resume u1` to continue it", "Running the sync again instead uploads the " +
				"changes as a new upload"}},
		{"sync --writer-id", &syncInterruptedError{InterruptedError: stop(syscall.SIGINT, "u1")}, ExitInterrupted,
			[]string{"a sync with --writer-id saves no partial manifest; run `cargoship resume u1` to finish it, " +
				"uploading its changes again"}},
		{"migrate, before the upload", &migrateInterruptedError{InterruptedError: stop(syscall.SIGTERM, "")}, ExitTerminated,
			[]string{"migration interrupted by SIGTERM before it stored anything", "the original archive is kept"}},
		{"migrate", &migrateInterruptedError{InterruptedError: stop(syscall.SIGTERM, "u1")}, ExitTerminated,
			[]string{"upload u1 keeps what it stored, its partial manifest and its local resume state, and the original " +
				"archive is kept", "so it can't be resumed", "`cargoship delete` upload u1"}},
		{"migrate --keep-temp", &migrateInterruptedError{InterruptedError: stop(syscall.SIGINT, "u1"), keepTemp: true,
			tempDir: "/x/cargoship-migrate-1"}, ExitInterrupted,
			[]string{"--keep-temp kept the extracted files in /x/cargoship-migrate-1: run `cargoship resume u1` to " +
				"finish the upload from them"}},
		{"migrate --keep-temp, the directory unknown", &migrateInterruptedError{InterruptedError: stop(syscall.SIGINT, "u1"),
			keepTemp: true}, ExitInterrupted, []string{"--keep-temp kept the extracted files under the --temp-dir"}},
		{"a ghostship cycle", &cycleInterruptedError{uploadID: "u1", cause: errors.New("terminated signal received")},
			ExitError, []string{"cycle upload u1 interrupted (terminated signal received)", "The agent doesn't resume " +
				"it: its next cycle backs up the changes again as a new upload"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.code, ExitCode(tc.err))
			assert.Equal(t, tc.code, ExitCode(fmt.Errorf("wrapped: %w", tc.err)), "wrapped, too")
			for _, w := range tc.want {
				assert.ErrorContains(t, tc.err, w)
			}
			assert.NotContains(t, tc.err.Error(), "--resume")
		})
	}
}

// TestNewMigrateInterruptedError_2314 pins how migrate names the upload a
// signal stopped: the one the migrator's *migration.InterruptedUploadError
// names, and none when the signal came before the upload started.
func TestNewMigrateInterruptedError_2314(t *testing.T) {
	err := newMigrateInterruptedError(syscall.SIGTERM, fmt.Errorf("upload failed: %w",
		&migration.InterruptedUploadError{UploadID: "u-2314", Cause: context.Canceled}), false)
	var stopped *InterruptedError
	require.True(t, errors.As(err, &stopped))
	assert.Equal(t, "u-2314", stopped.UploadID)
	assert.Equal(t, ExitTerminated, ExitCode(err))

	err = newMigrateInterruptedError(syscall.SIGINT, fmt.Errorf("extraction failed: %w", context.Canceled), true)
	require.True(t, errors.As(err, &stopped))
	assert.Empty(t, stopped.UploadID)
	assert.ErrorContains(t, err, "before it stored anything")
}

// TestCycleFailure_Interrupted_2314 pins which failures of a ghostship cycle
// are its interruption: a run the pipeline marked interrupted, on a context
// that is done, and that didn't fail on its own or leave its manifest
// unconfirmed.
func TestCycleFailure_Interrupted_2314(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	interrupted := &pipeline.Result{UploadID: "u1", Interrupted: true,
		Errors: []error{fmt.Errorf("upload interrupted: %w", context.Canceled)}}
	unconfirmed := &pipeline.Result{UploadID: "u1", Interrupted: true,
		Errors: []error{&pipeline.ManifestUnconfirmedError{Bucket: "b", Key: "k"}}}
	for _, tc := range []struct {
		name        string
		ctx         context.Context
		result      *pipeline.Result
		runErr      error
		interrupted bool
	}{
		{"cancelled", cancelled, interrupted, nil, true},
		{"cancelled, with the scan's cancel", cancelled, interrupted, context.Canceled, true},
		{"cancelled, as the scan failed on its own", cancelled, interrupted, errors.New("cargoship-test 2314: scan"), false},
		{"on a live context", context.Background(), interrupted, nil, false},
		{"its manifest unconfirmed", cancelled, unconfirmed, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := cycleFailure(tc.ctx, syncRunParams{}, tc.result, tc.runErr)
			require.Error(t, err)
			var stopped *cycleInterruptedError
			assert.Equal(t, tc.interrupted, errors.As(err, &stopped), "%v", err)
			if tc.interrupted {
				assert.ErrorIs(t, err, context.Canceled)
				assert.Equal(t, "u1", stopped.uploadID)
			}
		})
	}
}
