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
				// Review round 1: the manifest stored can't be read here, so
				// what this run stored can't be checked against it, and the
				// upload isn't said to be complete, nor a resume to say so.
				assert.ErrorContains(t, result.Errors[0], "but it couldn't be read to check it against what this run "+
					"stored")
				assert.ErrorContains(t, result.Errors[0], "run `cargoship verify --deep s3://b/uploads/u` on the upload")
				assert.NotContains(t, result.Errors[0].Error(), "the upload is complete")
				assert.NotContains(t, result.Errors[0].Error(), "Run the resume again")
				assert.NotContains(t, result.Errors[0].Error(), "another upload")
			}
		})
	}
}

// TestCheckLanded pins #3154's review, round 1, in unit: what a resume
// stored is checked against the manifest stored at its key, object by
// object. One the manifest names with other bytes, or with nothing to tell
// them by, differs; one it doesn't name is left, with its size.
func TestCheckLanded(t *testing.T) {
	const prefix, bucket = "p", "b"
	chunk := func(id int, sum string, size int64) manifest.ChunkEntry {
		return manifest.ChunkEntry{ID: id, S3Key: fmt.Sprintf("uploads/u/shard-0/chunk-%d.tar.zst", id), Checksum: sum,
			CompressedSize: size}
	}
	key := func(id int) string { return fmt.Sprintf("p/uploads/u/shard-0/chunk-%d.tar.zst", id) }
	ours := &manifest.Manifest{Prefix: prefix, Chunks: []manifest.ChunkEntry{chunk(0, "a", 10), chunk(1, "b", 11),
		chunk(2, "c", 12), chunk(3, "d", 13)},
		Files: []manifest.FileEntry{{Path: "x", S3Key: "p/uploads/u/files/x", ObjectETag: `"e1"`, Size: 5},
			{Path: "y", S3Key: "p/uploads/u/files/y", ObjectETag: `"e2"`, Size: 6}}}
	stored := &manifest.Manifest{Prefix: prefix, Chunks: []manifest.ChunkEntry{chunk(0, "a", 10), chunk(1, "B", 11),
		chunk(2, "", 12)},
		Files: []manifest.FileEntry{{Path: "x", S3Key: "p/uploads/u/files/x", ObjectETag: `"e1"`, Size: 5},
			{Path: "y", S3Key: "p/uploads/u/files/y", ObjectETag: `"other"`, Size: 6}}}
	sent := []string{key(0), key(1), key(2), key(3), "p/uploads/u/files/x", "p/uploads/u/files/y"}
	l := checkLanded(sent, ours, stored, prefix, bucket)
	assert.Equal(t, []string{key(1), key(2), "p/uploads/u/files/y"}, l.differ,
		"other bytes, a record with nothing to tell them by, and another ETag")
	assert.Equal(t, []string{key(3)}, l.unnamed, "a chunk the manifest stored doesn't name")
	assert.Equal(t, []int64{13}, l.unnamedSizes)

	l = checkLanded([]string{key(0), "p/uploads/u/files/x"}, ours, stored, prefix, bucket)
	assert.Empty(t, l.differ, "the same bytes, by checksum and by ETag")
	assert.Empty(t, l.unnamed)

	// A manifest that couldn't be read names nothing that can be told, so
	// all this run stored is said, with its bytes and first keys.
	p := &Pipeline{config: &PipelineConfig{S3Bucket: bucket}}
	all := checkLanded(sent, ours, nil, prefix, bucket)
	assert.Equal(t, ". This run stored 6 object(s), 57 bytes, which that manifest may not name, and which are billed: "+
		"s3://b/"+key(0)+", s3://b/"+key(1)+", s3://b/"+key(2)+" (and 3 more)", p.landedSent(all))
	assert.Empty(t, p.landedSent(landedCheck{}))
}
