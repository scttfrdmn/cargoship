//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunedChainBody is n bytes patterned after a fixed prefix: it compresses
// well and starts with no magic number.
func prunedChainBody(tag string, n int) string {
	b := []byte("cargoship-test-pruned-" + tag + "-")
	for len(b) < n {
		b = append(b, byte(len(b)%251))
	}
	return string(b)
}

// rewriteFile replaces path's content and moves its mtime on, so the next
// sync sees it modified.
func rewriteFile(t *testing.T, path, body string, n int) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	mt := time.Now().Add(time.Duration(n) * time.Minute)
	require.NoError(t, os.Chtimes(path, mt, mt))
}

// prunedChainVersions returns the dataset's versions under prefix, oldest
// first, and its dataset ID.
func prunedChainVersions(t *testing.T, e *uploadEmulator, prefix string) ([]*manifest.Manifest, string) {
	t.Helper()
	vs := deletionTestVersions(t, e, prefix)
	require.NotEmpty(t, vs)
	id, err := manifest.DatasetIDOf(context.Background(), vs[0], nil)
	require.NoError(t, err)
	return vs, id
}

// pruneKeepLast runs dataset prune --keep-last n --force on prefix.
func pruneKeepLast(t *testing.T, e *uploadEmulator, prefix, datasetID string, n int) {
	t.Helper()
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
		"--dataset-id", datasetID, "--keep-last", fmt.Sprint(n), "--force", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload", "the test needs a compaction")
}

// verifyUpload runs verify on one upload and returns its output and error.
func verifyUpload(t *testing.T, e *uploadEmulator, prefix, uploadID string, args ...string) (string, error) {
	t.Helper()
	return runOut(t, NewVerifyCmd(), append([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + uploadID,
		"--region", testRegion}, args...)...)
}

// TestVerify_AfterPrune pins #1451: verify failed on every healthy pruned
// dataset. A compacted manifest holds chunks of several versions, whose chunk
// IDs each restart at 0 ("Duplicate chunk (shard 0, id 0)"), and a compacted
// deletion-only head records shard_count 0 ("invalid shard ID 0"). Restore
// and sync worked all along.
func TestVerify_AfterPrune(t *testing.T) {
	const size = 6 * 1024 * 1024 // average >= 5 MB: the syncs are chunked

	t.Run("chunked v1 v2, keep 1", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "pruned-1"
		src := writeSourceTree(t, map[string]string{"a.bin": prunedChainBody("a", size), "b.bin": prunedChainBody("b", size)})
		require.NoError(t, e.sync(t, src, prefix))
		rewriteFile(t, filepath.Join(src, "a.bin"), prunedChainBody("a2", size), 5)
		require.NoError(t, e.sync(t, src, prefix))

		vs, id := prunedChainVersions(t, e, prefix)
		require.Len(t, vs, 2)
		require.NotEmpty(t, vs[0].Chunks, "the test needs chunked versions")
		require.NotEmpty(t, vs[1].Chunks, "the test needs chunked versions")
		pruneKeepLast(t, e, prefix, id, 1)

		out, err := verifyUpload(t, e, prefix, vs[1].UploadID)
		require.NoError(t, err, "verify of the compacted HEAD must pass:\n%s", out)
		assert.Contains(t, out, "✅ Validation: PASS")
		out, err = verifyUpload(t, e, prefix, vs[1].UploadID, "--deep")
		require.NoError(t, err, "verify --deep of the compacted HEAD must pass:\n%s", out)
	})

	t.Run("chunked v1 v2 v3, keep 2", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "pruned-2"
		src := writeSourceTree(t, map[string]string{"a.bin": prunedChainBody("a", size), "b.bin": prunedChainBody("b", size)})
		require.NoError(t, e.sync(t, src, prefix))
		rewriteFile(t, filepath.Join(src, "a.bin"), prunedChainBody("a2", size), 5)
		require.NoError(t, e.sync(t, src, prefix))
		rewriteFile(t, filepath.Join(src, "b.bin"), prunedChainBody("b3", size), 10)
		require.NoError(t, e.sync(t, src, prefix))

		vs, id := prunedChainVersions(t, e, prefix)
		require.Len(t, vs, 3)
		pruneKeepLast(t, e, prefix, id, 2)

		out, err := verifyUpload(t, e, prefix, vs[2].UploadID)
		require.NoError(t, err, "verify of a HEAD chained to a compacted version must pass:\n%s", out)
		assert.Contains(t, out, "✅ All 2 versions structurally valid")
		out, err = verifyUpload(t, e, prefix, vs[1].UploadID)
		require.NoError(t, err, "verify of the compacted version must pass:\n%s", out)
	})

	t.Run("direct, deletion-only head, keep 1", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "pruned-3"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
		require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
		require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
		require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))

		vs, id := prunedChainVersions(t, e, prefix)
		require.Len(t, vs, 2)
		require.Empty(t, vs[1].Files, "the test needs a deletion-only head")
		pruneKeepLast(t, e, prefix, id, 1)

		out, err := verifyUpload(t, e, prefix, vs[1].UploadID)
		require.NoError(t, err, "verify of the compacted deletion-only HEAD must pass:\n%s", out)
		assert.Contains(t, out, "✅ Validation: PASS")
		assert.Contains(t, out, "Total Files:      1 files")
	})
}
