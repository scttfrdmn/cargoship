//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_DeletesADirectVersionBeforeAChunkedFullVersion pins #1817: prune
// refused every dataset that mixed direct and chunked versions, for good,
// though only a compaction merges versions. A small tree syncs direct, and a
// full version of the grown tree (sync --force) is chunked, so the dataset
// mixes. --keep-last 1 keeps the full version, which builds on nothing, so
// the prune deletes v1 whole and compacts nothing.
func TestPrune_DeletesADirectVersionBeforeAChunkedFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-mixed-modes"
	src := writeSourceTree(t, map[string]string{"a.txt": "small a", "b.txt": "small b"})
	require.NoError(t, e.sync(t, src, prefix))

	const size = 6 * 1024 * 1024 // average >= 5 MB: the full version is chunked
	want := map[string]string{"a.txt": deletionOnlyBody("a", size), "b.txt": deletionOnlyBody("b", size)}
	mt := time.Now().Add(5 * time.Minute)
	for name, body := range want {
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		require.NoError(t, os.Chtimes(p, mt, mt))
	}
	require.NoError(t, e.sync(t, src, prefix, "--force"))

	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	require.Empty(t, vs[0].Chunks, "the test needs a direct v1")
	require.NotEmpty(t, vs[1].Chunks, "the test needs a chunked v2")
	require.Empty(t, vs[1].PreviousManifestID, "the test needs a full v2")
	id, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	require.Equal(t, id, vs[1].DatasetID, "the full version continues the dataset")
	v1Objects := e.keysUnder(t, prefix, vs[0].UploadID)
	require.NotEmpty(t, v1Objects)

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
		"--dataset-id", id, "--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, "prune must delete a whole version of another mode:\n%s", out)
	assert.NotContains(t, out, "mixes direct-upload and chunked versions")
	assert.Contains(t, out, fmt.Sprintf("Pruned %d version(s)", 1))

	after := deletionTestVersions(t, e, prefix)
	require.Len(t, after, 1)
	assert.Equal(t, vs[1].UploadID, after[0].UploadID)
	assert.Empty(t, e.keysUnder(t, prefix, vs[0].UploadID), "v1's objects and manifest are deleted")
	for _, k := range e.keysUnder(t, prefix, vs[1].UploadID) {
		assert.NotContains(t, k, ".pre-compact.bak", "the full version isn't compacted")
	}

	dir := t.TempDir()
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[1].UploadID
	out, err = runOut(t, NewRestoreCmd(), url, dir, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	for name, body := range want {
		got, err := os.ReadFile(findRestored(t, dir, name))
		require.NoError(t, err)
		assert.Equal(t, body, string(got), name)
	}
}
