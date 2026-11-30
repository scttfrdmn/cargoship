//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// runSyncCmd runs `cargoship sync SRC s3://bucket/prefix ARGS...` in-process.
func runSyncCmd(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) error {
	t.Helper()
	var out bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	return c.Execute()
}

// syncUploadIDs returns the upload IDs that have a final manifest under
// prefix, sorted.
func syncUploadIDs(t *testing.T, e *uploadEmulator, prefix string) []string {
	t.Helper()
	var ids []string
	for _, k := range e.keys(t, prefix) {
		rest, ok := strings.CutPrefix(k, prefix+"/uploads/")
		if !ok {
			continue
		}
		if id, name, ok := strings.Cut(rest, "/"); ok && name == manifest.ManifestFileNameGZ {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// touchFile rewrites rel under src with body and a distinct mtime, so the next
// sync sees it as modified.
func touchFile(t *testing.T, src, rel, body string, mtime time.Time) {
	t.Helper()
	p := filepath.Join(src, filepath.FromSlash(rel))
	require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	require.NoError(t, os.Chtimes(p, mtime, mtime))
}

// twoVersionSync syncs src twice (a full v1, then an incremental v2) and
// returns the two upload IDs, oldest first.
func twoVersionSync(t *testing.T, e *uploadEmulator, src, prefix string) (v1, v2 string) {
	t.Helper()
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	ids := syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 1)
	v1 = ids[0]

	touchFile(t, src, "a.txt", "cargoship-test a, version two\n", time.Now().Add(-time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	ids = syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 2)
	for _, id := range ids {
		if id != v1 {
			v2 = id
		}
	}
	m2, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	require.Equal(t, v1, m2.PreviousManifestID, "v2 must be an incremental on v1")
	return v1, v2
}

// TestSync_PreviousManifestReadErrorFailsTheRun pins #992: a previous manifest
// that exists but can't be read (a broken chain, a corrupt or oversized object,
// a 403, throttling) used to print "No previous manifest found" and start a full
// re-upload, or quietly diff against an older version. Only "nothing stored yet"
// is a first sync; anything else fails the run, and --force is the way out.
func TestSync_PreviousManifestReadErrorFailsTheRun(t *testing.T) {
	ctx := context.Background()
	newSrc := func(t *testing.T) string {
		return writeSourceTree(t, map[string]string{
			"a.txt":     "cargoship-test a\n",
			"sub/b.txt": "cargoship-test b\n",
		})
	}

	t.Run("a broken chain fails instead of re-uploading everything", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := newSrc(t)
		prefix := "broken-chain"
		v1, _ := twoVersionSync(t, e, src, prefix)

		_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(prefix + "/uploads/" + v1 + "/" + manifest.ManifestFileNameGZ)})
		require.NoError(t, err)

		touchFile(t, src, "a.txt", "cargoship-test a, version three\n", time.Now().Add(-30*time.Minute))
		err = runSyncCmd(t, e, src, prefix)
		require.Error(t, err, "a chain that can't be resolved must fail the sync, not start a full re-upload")
		assert.Contains(t, err.Error(), "--force")
		assert.Len(t, syncUploadIDs(t, e, prefix), 1, "nothing may be uploaded when the previous manifest is unreadable")

		require.NoError(t, runSyncCmd(t, e, src, prefix, "--force"), "--force must still allow a full re-upload")
		assert.Len(t, syncUploadIDs(t, e, prefix), 2)
	})

	t.Run("an unreadable newest manifest fails instead of diffing against an older one", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := newSrc(t)
		prefix := "corrupt-head"
		_, v2 := twoVersionSync(t, e, src, prefix)

		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key:  aws.String(prefix + "/uploads/" + v2 + "/" + manifest.ManifestFileNameGZ),
			Body: strings.NewReader("cargoship-test not a gzip manifest")})
		require.NoError(t, err)

		touchFile(t, src, "a.txt", "cargoship-test a, version three\n", time.Now().Add(-30*time.Minute))
		err = runSyncCmd(t, e, src, prefix)
		require.Error(t, err, "an unreadable manifest must fail the sync; skipping it diffs against an older version")
		assert.Contains(t, err.Error(), v2, "the error must name the unreadable upload")
		assert.Len(t, syncUploadIDs(t, e, prefix), 2, "nothing may be uploaded")
	})

	t.Run("nothing stored yet is a first sync", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := newSrc(t)
		require.NoError(t, runSyncCmd(t, e, src, "first"))
		require.Len(t, syncUploadIDs(t, e, "first"), 1)
		require.NoError(t, runSyncCmd(t, e, src, "first"), "an unchanged tree is a no-op")
		assert.Len(t, syncUploadIDs(t, e, "first"), 1)
	})
}
