package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestManifestWriteFailed_TakenInAResume pins #3154 in unit: a final
// manifest's write that found another manifest at its key said "upload ID …
// was taken by another upload while this one ran", and on stderr that the
// uploaded chunks can't be restored. Of a resume, whose ID is its upload's
// own, the manifest is the upload's, stored by an earlier run whose write S3
// stored late, or by another resume of it: the upload is complete, and a
// resume run again says so. A fresh upload's is another upload's, as before
// (#1436). Either way the run failed and its objects are left in place.
func TestManifestWriteFailed_TakenInAResume(t *testing.T) {
	exists := fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists,
		responseError(http.StatusPreconditionFailed, "PreconditionFailed"))
	for _, c := range []struct {
		name         string
		resumeMode   bool
		resumeID     string
		want, stderr string
	}{
		{"a fresh upload", false, "", "upload ID u was taken by another upload while this one ran",
			"Error: the final manifest wasn't written, so the uploaded chunks can't be restored"},
		{"a resume", true, "u", "upload u's final manifest was stored while this resume ran, by an earlier run of the upload",
			"Error: this resume's final manifest wasn't written, as the upload's own was stored while it ran"},
		{"a resume that starts over under the upload's ID", false, "u", "upload u's final manifest was stored while this resume ran",
			"Error: this resume's final manifest wasn't written"},
	} {
		t.Run(c.name, func(t *testing.T) {
			getter := &manifestGetter{err: errors.New("cargoship-test 3154: not read")}
			p := &Pipeline{config: &PipelineConfig{S3Client: getter, S3Bucket: "b", UploadID: "u", Quiet: true,
				ResumeMode: c.resumeMode, ResumeUploadID: c.resumeID}}
			result := &Result{Success: true}
			sent := sentManifest
			sent.Taken = true
			stderr := captureStderr(t, func() { p.manifestWriteFailed(context.Background(), result, &sent, false, exists) })

			assert.Zero(t, getter.gets, "the write's own check settled it")
			assert.False(t, result.Success)
			assert.False(t, result.Interrupted)
			assert.True(t, p.uploadIDTaken, "the run's objects are left in place")
			require.Len(t, result.Errors, 1)
			assert.ErrorIs(t, result.Errors[0], manifest.ErrManifestExists)
			assert.ErrorContains(t, result.Errors[0], c.want)
			assert.Contains(t, stderr, c.stderr)
			if c.resumeID != "" {
				assert.ErrorContains(t, result.Errors[0], "Run the resume again: it finds that manifest, and says the "+
					"upload already completed")
				assert.NotContains(t, result.Errors[0].Error(), "another upload")
			}
		})
	}
}
