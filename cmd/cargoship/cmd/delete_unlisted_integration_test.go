//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// putObject writes body at key in the emulator bucket.
func (e *uploadEmulator) putObject(t *testing.T, key, body string) {
	t.Helper()
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key), Body: strings.NewReader(body)})
	require.NoError(t, err)
}

// TestDelete_RemovesObjectsTheManifestDoesNotName pins #1432: delete listed
// the upload's own uploads/<id>/, but deleted only the keys its manifest
// names. A partial manifest whose DeleteObject failed (a plaintext file list)
// and the chunks of an interrupted run stayed billed, and it still printed
// "Deletion complete!" and exited 0.
func TestDelete_RemovesObjectsTheManifestDoesNotName(t *testing.T) {
	e := newUploadEmulator(t)
	m, url := e.uploadChunked(t, "unlisted")
	root := "unlisted/uploads/" + m.UploadID + "/"
	e.putObject(t, root+manifest.PartialManifestFileNameGZ, "cargoship-test 1432 partial manifest")
	e.putObject(t, root+"shard-0/chunk-orphan.tar.zst", "cargoship-test 1432 orphan chunk")
	e.putObject(t, "unlisted//uploads/"+m.UploadID+"/shard-1/chunk-legacy.tar.zst", "cargoship-test 1432 legacy orphan")

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not in manifest:  3 object(s)", "the dry run must count what the manifest doesn't name")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+root+manifest.PartialManifestFileNameGZ+"\n")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, "unlisted"), "delete left objects under the upload's own prefix:\n%s", out)
	assert.Contains(t, out, "Objects deleted:  5 objects")
}

// TestDelete_KeepsAnUnlistedObjectAnotherUploadNames: an object under the
// upload's prefix that its manifest doesn't name, but another upload's
// manifest does, is that upload's data. Delete removes everything else and
// says what it kept (#1432; the shared-key rule of #1021).
func TestDelete_KeepsAnUnlistedObjectAnotherUploadNames(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "shared1432"
	a, url := e.uploadChunked(t, prefix)
	shared := prefix + "/uploads/" + a.UploadID + "/files/shared.txt"
	orphan := prefix + "/uploads/" + a.UploadID + "/shard-0/chunk-orphan.tar.zst"
	e.putObject(t, shared, "cargoship-test 1432 shared")
	e.putObject(t, orphan, "cargoship-test 1432 orphan")

	// A second upload whose manifest names the shared object as one of its files.
	src := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 1432 b\n"})
	out, err := e.upload(t, src, prefix, "--direct-upload")
	require.NoError(t, err, out)
	var b *manifest.Manifest
	for _, m := range e.manifestsUnder(t, prefix) {
		if m.UploadID != a.UploadID {
			b = m
		}
	}
	require.NotNil(t, b)
	b.Files = append(b.Files, manifest.FileEntry{Path: "shared.txt", Size: int64(len("cargoship-test 1432 shared")), S3Key: shared})
	b.TotalFiles = int64(len(b.Files))
	require.NoError(t, b.UploadToS3(context.Background(), e.s3, true))

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	keys := e.keys(t, prefix)
	assert.Contains(t, keys, shared, "delete removed an object another upload names")
	assert.NotContains(t, keys, orphan, "the orphan chunk no upload names must go")
	for _, k := range keys {
		if strings.HasPrefix(k, prefix+"/uploads/"+a.UploadID+"/") {
			assert.Equal(t, shared, k, "only the shared object may be left")
		}
	}
	// #2988 review, round 5: not marked, as the upload that names it, and
	// its record, count it.
	assert.Contains(t, out, "\n   Kept:             1 object(s)")
	assert.Contains(t, out, b.UploadID, "the upload that names the kept object must be named")
}
