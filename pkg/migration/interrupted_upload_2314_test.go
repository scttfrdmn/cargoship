package migration

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestInterruptedUpload pins #2314: a migration's upload that a cancel of
// its context stopped failed with "pipeline completed with errors: N
// errors", which wrapped neither the cancel nor the upload ID. The CLI, once
// it caught SIGINT and SIGTERM, couldn't tell such a run from one that
// failed on its own, nor name the upload left in S3. The error names the
// upload and unwraps to the context's cause now; a run that failed on its
// own, or wasn't cancelled, keeps its own failure.
func TestInterruptedUpload(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	why := errors.New("cargoship-test 2314: SIGTERM")
	caused, cancelCause := context.WithCancelCause(context.Background())
	cancelCause(why)
	interrupted := &pipeline.Result{UploadID: "u-2314", Interrupted: true}

	for _, tc := range []struct {
		name   string
		ctx    context.Context
		result *pipeline.Result
		runErr error
		cause  error // nil: not an interruption
	}{
		{"a cancelled run", cancelled, interrupted, nil, context.Canceled},
		{"a run cancelled with a cause", caused, interrupted, nil, why},
		{"a cancelled run whose scan failed with the cancel", cancelled, interrupted, context.Canceled, context.Canceled},
		{"a run that failed on its own as it was cancelled", cancelled, interrupted, errors.New("cargoship-test 2314: scan"), nil},
		{"a run marked interrupted on a live context", context.Background(), interrupted, nil, nil},
		{"a cancelled run that wasn't stopped by it", cancelled, &pipeline.Result{UploadID: "u-2314"}, nil, nil},
		{"no result", cancelled, nil, context.Canceled, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := interruptedUpload(tc.ctx, tc.result, tc.runErr)
			if tc.cause == nil {
				assert.NoError(t, err)
				return
			}
			var stopped *InterruptedUploadError
			require.True(t, errors.As(err, &stopped), "%v", err)
			assert.Equal(t, "u-2314", stopped.UploadID)
			assert.ErrorIs(t, err, tc.cause)
			assert.ErrorContains(t, err, "upload u-2314 interrupted")
		})
	}
}
