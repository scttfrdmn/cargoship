//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// files2798 is a source whose top holds files named like the objects an
// upload stores of its own, a manifest and a chunk, as any source may.
var files2798 = map[string]string{
	"a.txt":               "cargoship-test 2798 a\n",
	"manifest.json":       "{\"cargoship-test\": 2798}\n",
	"shard-0/chunk-1.tar": "cargoship-test 2798 not a chunk\n",
}

// TestRestore_AFileInTheCleanedRootIsReadByItsFormatsLayout pins #2798 and
// its review. A direct upload from v0.31.0 to v0.43.x to x//y, of format
// 2.2, stored each file directly in its root under the prefix as path.Join
// cleaned it, x/y/uploads/<id>/<path>, whatever its name: one at the top of
// the source named manifest.json or shard-0/chunk-1.tar is the upload's own
// file there, and the version restores it. No release of format 2.3 stored
// a file there, so a 2.3 manifest that records one, as a version planted
// under x//y to read another upload's manifest or chunk does, is read as
// typed, where nothing was stored, and restore fails.
func TestRestore_AFileInTheCleanedRootIsReadByItsFormatsLayout(t *testing.T) {
	for _, tc := range []struct {
		version string
		read    bool
	}{
		{version: "2.2", read: true},
		{version: "2.3"},
	} {
		t.Run("format "+tc.version, func(t *testing.T) {
			e := newUploadEmulator(t)
			top := fmt.Sprintf("cleaned-root-2798-%d", time.Now().UnixNano())
			prefix := top + "//y"
			id := e.uploadedIDWith(t, writeSourceTree(t, files2798), prefix, "--force-direct-upload")
			e.inTheCleanedRoot2798(t, prefix, id, tc.version)

			if tc.read {
				assert.Equal(t, files2798, restoredTree(t, e, prefix, id), "the version restores the source")
				return
			}
			out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, t.TempDir(), "--all",
				"--region", testRegion)
			require.Error(t, err, "a 2.3 manifest's key in the cleaned root was read there:\n%s", out)
			assert.Contains(t, err.Error()+out, prefix+"/"+top+"/y/uploads/"+id+"/",
				"it is read as typed, where nothing was stored")
		})
	}
}

// inTheCleanedRoot2798 lays direct upload id under prefix out as a direct
// upload from v0.31.0 to v0.43.x did, and records it so at format version:
// each file directly in its root under the prefix path.Join cleaned, with
// no files/ directory, beside the manifest, which stays where it is.
func (e *uploadEmulator) inTheCleanedRoot2798(t *testing.T, prefix, id, version string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.True(t, m.IsDirectUpload())
	for i := range m.Files {
		f := &m.Files[i]
		before := strings.Replace(path.Clean(f.S3Key), "/uploads/"+id+"/files/", "/uploads/"+id+"/", 1)
		require.NotEqual(t, f.S3Key, before)
		got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(f.S3Key)})
		require.NoError(t, err)
		body, err := io.ReadAll(got.Body)
		require.NoError(t, got.Body.Close())
		require.NoError(t, err)
		e.deleteKeys(t, f.S3Key)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(before),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
		f.S3Key = before
	}
	m.Version = version
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}
