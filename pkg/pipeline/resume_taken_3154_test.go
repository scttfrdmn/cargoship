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
// uploaded chunks can't be restored. A resume's ID is its upload's own, so
// that is wrong of a resume. Review round 2: nor does a resume judge the
// manifest it found. It says one was stored at the upload's key, by
// whichever writer, that it is kept and this run deletes nothing, what the
// run sent, and verify --deep before a resume records the upload as
// complete. It reads nothing to say so. A fresh upload's is another
// upload's, as before (#1436). Either way the run failed and its objects
// are left in place.
func TestManifestWriteFailed_TakenInAResume(t *testing.T) {
	exists := fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists,
		responseError(http.StatusPreconditionFailed, "PreconditionFailed"))
	stored := "a final manifest was stored at upload u's key while this resume ran: an earlier run's write that S3 " +
		"stored late, another run of this upload, or another writer. It is kept, and this run deletes nothing. This " +
		"run sent no PUT of a data object. Check it with `cargoship verify --deep s3://b/uploads/u`: if that passes, " +
		"`cargoship resume u` records the upload as complete; if it fails, the files it names won't restore from this " +
		"upload"
	for _, c := range []struct {
		name         string
		resumeMode   bool
		resumeID     string
		want, stderr string
	}{
		{"a fresh upload", false, "", "upload ID u was taken by another upload while this one ran",
			"Error: the final manifest wasn't written, so the uploaded chunks can't be restored"},
		{"a resume", true, "u", stored, "Error: this resume's final manifest wasn't written, as a final manifest was " +
			"stored at the upload's key while it ran"},
		{"a resume that starts over under the upload's ID", false, "u", stored,
			"Error: this resume's final manifest wasn't written, as a final manifest was stored at the upload's key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			getter := &manifestGetter{err: errors.New("cargoship-test 3154: not read")}
			p := &Pipeline{config: &PipelineConfig{S3Client: getter, S3Bucket: "b", UploadID: "u", Quiet: true,
				ResumeMode: c.resumeMode, ResumeUploadID: c.resumeID}}
			result := &Result{Success: true}
			sent := sentManifest
			sent.Taken = true
			stderr := captureStderr(t, func() { p.manifestWriteFailed(context.Background(), result, &sent, false, exists) })

			assert.Zero(t, getter.gets, "the write's own check settled it, and nothing stored is read")
			assert.False(t, result.Success)
			assert.False(t, result.Interrupted)
			assert.True(t, p.uploadIDTaken, "the run's objects are left in place")
			require.Len(t, result.Errors, 1)
			assert.ErrorIs(t, result.Errors[0], manifest.ErrManifestExists)
			assert.ErrorContains(t, result.Errors[0], c.want)
			assert.Contains(t, stderr, c.stderr)
			var typed *ManifestStoredWhileResumingError
			assert.Equal(t, c.resumeID != "", errors.As(result.Errors[0], &typed), "a resume's error has its type")
			if c.resumeID != "" {
				for _, judged := range []string{"the upload is complete", "Run the resume again", "another upload",
					"the upload's own"} {
					assert.NotContains(t, result.Errors[0].Error(), judged)
				}
			}
		})
	}
}

// TestStoredWhileResuming pins what the #3154 review, round 2, has the error
// say of what a resume sent: the count, the bytes its own records know, how
// many it doesn't know the size of, said as unknown, not as 0 bytes, and the
// root their keys are under.
//
// Round 3, 3: those of unknown size are among the count, so it says "K of
// them", not "plus K", which read as more. Round 3, 1: both commands it
// names repeat the trust flags the run was given (Flags): without them,
// verify --deep refuses a chain the run trusted, which reads as the files
// not restoring.
func TestStoredWhileResuming(t *testing.T) {
	const verify = " Those the stored manifest doesn't name stay billed. Check it with `cargoship verify --deep " +
		"s3://b/p/uploads/u`: if that passes, `cargoship resume u` records the upload as complete; if it fails, " +
		"the files it names won't restore from this upload"
	for _, tc := range []struct {
		name     string
		uploaded []string
		sent     string
		unknown  int
		bytes    int64
	}{
		{name: "some of unknown size",
			uploaded: []string{"uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-1/chunk-1.tar.zst",
				"uploads/u/shard-1/chunk-2.tar.zst"}, // the last, the run sent and records nothing of
			sent: "This run sent PUTs for 3 data object(s) under s3://b/p/uploads/u/, 1 of them of unknown size, and " +
				"21 bytes for the rest.", unknown: 1, bytes: 21},
		{name: "none of unknown size",
			uploaded: []string{"uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-1/chunk-1.tar.zst"},
			sent:     "This run sent PUTs for 2 data object(s) under s3://b/p/uploads/u/, 21 bytes.", bytes: 21},
		{name: "each of unknown size",
			uploaded: []string{"uploads/u/shard-1/chunk-2.tar.zst"},
			sent:     "This run sent PUTs for 1 data object(s) under s3://b/p/uploads/u/, each of unknown size.", unknown: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{S3Bucket: "b", S3Prefix: "p", UploadID: "u", ResumeMode: true},
				finalManifest: &manifest.Manifest{Prefix: "p", Chunks: []manifest.ChunkEntry{
					{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", CompressedSize: 10},
					{ID: 1, S3Key: "uploads/u/shard-1/chunk-1.tar.zst", CompressedSize: 11}},
					Files: []manifest.FileEntry{{Path: "x", S3Key: "p/uploads/u/files/x", Size: 5}}}}
			p.uploadedKeys = tc.uploaded
			err := p.storedWhileResuming("final manifest", manifest.ErrManifestExists)
			var e *ManifestStoredWhileResumingError
			require.ErrorAs(t, err, &e)
			assert.Equal(t, len(tc.uploaded), e.Sent)
			assert.Equal(t, tc.bytes, e.Bytes)
			assert.Equal(t, tc.unknown, e.Unknown)
			assert.Equal(t, []string{"s3://b/p/uploads/u/"}, e.Roots)
			assert.ErrorIs(t, err, manifest.ErrManifestExists)
			assert.ErrorContains(t, err, "final manifest: a final manifest was stored at upload u's key while this "+
				"resume ran")
			assert.ErrorContains(t, err, tc.sent+verify)
			assert.NotContains(t, err.Error(), "plus")

			e.Flags = " --trust-plaintext-manifest --trust-manifest-key 'k 1'"
			assert.ErrorContains(t, e, "Check it with `cargoship verify --deep s3://b/p/uploads/u --trust-plaintext-"+
				"manifest --trust-manifest-key 'k 1'`: if that passes, `cargoship resume u --trust-plaintext-manifest "+
				"--trust-manifest-key 'k 1'` records the upload as complete")
		})
	}
}
