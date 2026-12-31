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
	mayLand := &pipeline.ManifestWriteInterruptedError{Bucket: "b", Key: "p/uploads/u-2314/manifest.json.gz",
		Err: context.Canceled}
	atTheManifest := &pipeline.Result{UploadID: "u-2314", Interrupted: true,
		Errors: []error{errors.New("cargoship-test 3160: a chunk"), mayLand}}

	for _, tc := range []struct {
		name   string
		ctx    context.Context
		result *pipeline.Result
		runErr error
		cause  error // nil: not an interruption
	}{
		{"a cancelled run", cancelled, interrupted, nil, context.Canceled},
		// #3160: the cancel stopped the write of the final manifest, which
		// S3 may yet store.
		{"a cancelled run whose final manifest may yet be stored", cancelled, atTheManifest, nil, context.Canceled},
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
			if tc.result != atTheManifest {
				assert.Nil(t, stopped.Manifest, "the cancel didn't stop a manifest write")
				return
			}
			assert.Same(t, mayLand, stopped.Manifest, "the cancel stopped the final manifest's write")
			assert.ErrorContains(t, err, "s3://b/p/uploads/u-2314/manifest.json.gz")
		})
	}
}

// TestReviewErrors_2314 pins the errors the #2314 review added: the failure
// of an upload whose final manifest is unconfirmed names the upload and
// unwraps to the pipeline's error, and a failure with KeepTemp names the
// directory that holds the extracted files and unwraps to the failure.
func TestReviewErrors_2314(t *testing.T) {
	u := &pipeline.ManifestUnconfirmedError{Bucket: "b", Key: "p/uploads/u-2314/manifest.json.gz",
		WriteErr: errors.New("cargoship-test 2314: write"), ReadErr: errors.New("cargoship-test 2314: read")}
	err := error(&UnconfirmedUploadError{UploadID: "u-2314", Err: u})
	assert.ErrorContains(t, err, "upload u-2314: the final manifest s3://b/p/uploads/u-2314/manifest.json.gz may or may not be stored")
	var got *pipeline.ManifestUnconfirmedError
	require.True(t, errors.As(err, &got))
	assert.Same(t, u, got)

	kept := &KeptFilesError{Dir: "/x/cargoship-migrate-1", Err: err}
	assert.EqualError(t, kept, err.Error()+"; the extracted files are kept in /x/cargoship-migrate-1")
	var unconfirmed *UnconfirmedUploadError
	require.True(t, errors.As(kept, &unconfirmed), "it unwraps to the failure")
	assert.Equal(t, "u-2314", unconfirmed.UploadID)
}
