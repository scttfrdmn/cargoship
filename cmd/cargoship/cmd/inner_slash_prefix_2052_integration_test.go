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

// files2052 is the source the #2052 pins upload: flat, as restoredTree and
// snapshotTree take it.
var files2052 = map[string]string{"a.txt": "cargoship-test 2052 a\n", "b.txt": "cargoship-test 2052 b\n"}

// TestUpload_AnInnerDoubleSlashKeepsEveryObjectUnderOneRoot pins #2052 for
// new uploads. s3://b/x//y gives the prefix x//y, and an upload's chunks and
// manifests are keyed under x//y/uploads/<id>/. A direct upload stored its
// files under x/y/uploads/<id>/files/…, so its objects were split across two
// key spaces, and `budget reconcile`, which lists the upload's root, found
// its manifest alone, and left its entry unmeasured. Direct and
// chunked, every object is under the one root now, and the version restores
// the source. A direct upload is recorded at the size S3 stores it at, so
// reconcile finds the ledger in step; a chunked one is recorded on its raw
// size, which the first reconcile measures (#1702).
func TestUpload_AnInnerDoubleSlashKeepsEveryObjectUnderOneRoot(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		inStep     bool
	}{
		{"direct", "--force-direct-upload", true},
		{"chunked", "--direct-upload=false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
			top := fmt.Sprintf("inner-2052-%s-%d", tc.name, time.Now().UnixNano())
			prefix := top + "//y"
			src := writeSourceTree(t, files2052)
			id := e.uploadedIDWith(t, src, prefix, tc.mode, "--project", "p")

			root := manifest.UploadKey(prefix, id, "")
			keys := e.keys(t, top)
			require.NotEmpty(t, keys)
			for _, k := range keys {
				assert.True(t, strings.HasPrefix(k, root), "%s is under the upload's root %s", k, root)
			}
			if tc.inStep {
				out, err := reconcileCLI(t, "p", "--apply")
				require.NoError(t, err, out)
				assert.NotContains(t, out, "manifest_only", "reconcile lists the upload's files")
				assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
				assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.")
			}
			assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the version restores the source")
		})
	}
}

// TestRestore_ADirectUploadUnderAnInnerDoubleSlashStoredBeforeTheFix pins
// #2052's readers. A direct upload before the fix stored and recorded each
// file under the prefix path.Join cleaned, x/y/uploads/<id>/files/…, beside
// its manifest at x//y/uploads/<id>/. The readers scoped that key under the
// prefix again and looked for x//y/x/y/uploads/…: restore failed its
// pre-flight HEAD with a 404, verify --deep found every file missing, and
// delete left the files behind. They read each such file where it is now.
func TestRestore_ADirectUploadUnderAnInnerDoubleSlashStoredBeforeTheFix(t *testing.T) {
	e := newUploadEmulator(t)
	top := fmt.Sprintf("inner-2052-before-%d", time.Now().UnixNano())
	prefix := top + "//y"
	src := writeSourceTree(t, files2052)
	id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload")
	e.asBeforeTheFix2052(t, prefix, id)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the version restores the source")
	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, top), "delete left objects behind:\n%s", out)
}

// asBeforeTheFix2052 lays direct upload id under prefix out as a direct
// upload before #2052 did: each file at its key path.Join-ed, the prefix
// cleaned, and recorded so in the manifest, which stays where it is.
func (e *uploadEmulator) asBeforeTheFix2052(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.True(t, m.IsDirectUpload())
	for i := range m.Files {
		f := &m.Files[i]
		before := path.Clean(f.S3Key)
		if before == f.S3Key {
			continue // stored before the fix already
		}
		got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(f.S3Key)})
		require.NoError(t, err)
		body, err := io.ReadAll(got.Body)
		require.NoError(t, got.Body.Close())
		require.NoError(t, err)
		// Deleted first: the emulator before v0.136.0 kept object bodies in
		// a filesystem, where the two keys were one path (#2142).
		e.deleteKeys(t, f.S3Key)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(before),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
		f.S3Key = before
	}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}
