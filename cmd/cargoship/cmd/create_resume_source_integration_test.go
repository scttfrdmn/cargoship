//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// interruptedCreateUpload uploads src under prefix with `create upload`, then
// turns the completed upload into an interrupted one: its final manifest becomes
// the partial manifest a run stopped after storing everything would have saved.
// It returns the upload ID.
func (e *uploadEmulator) interruptedCreateUpload(t *testing.T, src, prefix string) string {
	t.Helper()
	ctx := context.Background()
	before := map[string]bool{}
	for _, m := range e.manifestsUnder(t, prefix) {
		before[m.UploadID] = true
	}
	out, err := e.createUpload(t, src, "--prefix", prefix)
	require.NoError(t, err, out)
	var m *manifest.Manifest
	for _, got := range e.manifestsUnder(t, prefix) {
		if !before[got.UploadID] {
			m = got
		}
	}
	require.NotNil(t, m, "the upload of %s wrote no manifest", src)
	data, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:  aws.String(manifest.UploadKey(prefix, m.UploadID, manifest.PartialManifestFileNameGZ)),
		Body: bytes.NewReader(data)})
	require.NoError(t, err)
	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	return m.UploadID
}

// resumeSourceTree writes a small source tree whose file names carry tag.
func resumeSourceTree(t *testing.T, tag string, n int) string {
	t.Helper()
	files := map[string]string{}
	for i := 0; i < n; i++ {
		files[fmt.Sprintf("%s-%02d.txt", tag, i)] = fmt.Sprintf("cargoship-test %s file %d\n", tag, i)
	}
	return writeSourceTree(t, files)
}

// TestCreateUpload_ResumeOnlyThisSourcesUpload pins #1435. `create upload
// --resume DIR` took the newest partial manifest under the prefix, whichever
// source it recorded, from the first 1,000 keys only, and the pipeline never
// compared the partial manifest's source with the one it scanned. Resuming
// with another directory finished the first directory's upload with the second
// one's files in it, and exited 0.
func TestCreateUpload_ResumeOnlyThisSourcesUpload(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	srcA := resumeSourceTree(t, "a", 6)
	srcB := resumeSourceTree(t, "b", 3)
	final := func(prefix, id string) bool {
		_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))})
		return err == nil
	}

	t.Run("another source's upload is not auto-detected", func(t *testing.T) {
		const prefix = "resume-src-other"
		idA := e.interruptedCreateUpload(t, srcA, prefix)
		out, err := e.createUpload(t, srcB, "--prefix", prefix, "--resume")
		require.Error(t, err, "resuming %s must not finish the upload of %s:\n%s", srcB, srcA, out)
		assert.Contains(t, err.Error(), "no interrupted upload of")
		assert.False(t, final(prefix, idA), "upload %s of %s must stay unfinished", idA, srcA)
	})

	t.Run("--upload-id of another source's upload is refused", func(t *testing.T) {
		const prefix = "resume-src-explicit"
		idA := e.interruptedCreateUpload(t, srcA, prefix)
		out, err := e.createUpload(t, srcB, "--prefix", prefix, "--resume", "--upload-id", idA)
		require.Error(t, err, "resuming %s must not finish the upload of %s:\n%s", srcB, srcA, out)
		assert.Contains(t, err.Error(), "refusing to resume")
		assert.Contains(t, err.Error(), filepath.ToSlash(srcA))
		assert.False(t, final(prefix, idA), "upload %s of %s must stay unfinished", idA, srcA)
	})

	t.Run("this source's upload is resumed, not a newer one of another source", func(t *testing.T) {
		const prefix = "resume-src-newest"
		idB := e.interruptedCreateUpload(t, srcB, prefix)
		idA := e.interruptedCreateUpload(t, srcA, prefix) // newer
		out, err := e.createUpload(t, srcB, "--prefix", prefix, "--resume")
		require.NoError(t, err, out)
		assert.True(t, final(prefix, idB), "the upload of %s (%s) must be the one resumed", srcB, idB)
		assert.False(t, final(prefix, idA), "the upload of %s (%s) must stay unfinished", srcA, idA)
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, idB)
		require.NoError(t, err)
		assert.Len(t, m.Files, 3)
	})

	t.Run("found beyond the first 1,000 keys", func(t *testing.T) {
		const prefix = "resume-src-paged"
		idB := e.interruptedCreateUpload(t, srcB, prefix)
		// 1,000 objects of another upload, listed before idB's partial manifest.
		for i := 0; i < 1000; i++ {
			_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key:  aws.String(manifest.UploadKey(prefix, "00000000-filler", fmt.Sprintf("obj-%04d", i))),
				Body: bytes.NewReader(nil)})
			require.NoError(t, err)
		}
		out, err := e.createUpload(t, srcB, "--prefix", prefix, "--resume")
		require.NoError(t, err, out)
		assert.True(t, final(prefix, idB), "the upload of %s (%s) must be found and resumed", srcB, idB)
	})
}
