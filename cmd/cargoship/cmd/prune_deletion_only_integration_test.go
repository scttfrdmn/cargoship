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

// deletionOnlyBody is n bytes patterned after a fixed prefix: it compresses
// well and starts with no magic number.
func deletionOnlyBody(tag string, n int) string {
	b := []byte("cargoship-test-deletion-only-" + tag + "-")
	for len(b) < n {
		b = append(b, byte(len(b)%251))
	}
	return string(b)
}

// TestPrune_ChunkedDatasetWithADeletionOnlyVersion pins #1452: prune counted
// a deletion-only version (no files, no chunks) as direct, so it refused
// every chunked dataset that had one, saying it mixed direct and chunked
// versions.
func TestPrune_ChunkedDatasetWithADeletionOnlyVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-deletion-only"
	const size = 6 * 1024 * 1024 // average >= 5 MB: the syncs are chunked
	src := writeSourceTree(t, map[string]string{
		"a.bin": deletionOnlyBody("a", size), "b.bin": deletionOnlyBody("b", size), "c.bin": deletionOnlyBody("c", size),
	})
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	require.NoError(t, os.Remove(filepath.Join(src, "c.bin")))
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	a2 := deletionOnlyBody("a2", size)
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.bin"), []byte(a2), 0o600))
	mt := time.Now().Add(5 * time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(src, "a.bin"), mt, mt))
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))

	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	require.NotEmpty(t, vs[0].Chunks, "the test needs chunked versions")
	require.Empty(t, vs[1].Files, "the test needs a deletion-only v2")
	require.Empty(t, vs[1].Chunks, "the test needs a deletion-only v2")
	require.NotEmpty(t, vs[2].Chunks, "the test needs chunked versions")
	id, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
		"--dataset-id", id, "--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, "prune must accept a chunked dataset with a deletion-only version:\n%s", out)
	assert.NotContains(t, out, "mixes direct-upload and chunked versions")
	assert.Contains(t, out, fmt.Sprintf("Pruned %d version(s)", 2))

	dir := t.TempDir()
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[2].UploadID
	out, err = runOut(t, NewRestoreCmd(), url, dir, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	after := deletionTestVersions(t, e, prefix)
	require.Len(t, after, 1)
	assert.Empty(t, after[0].PreviousManifestID, "the HEAD was compacted")
	assert.Equal(t, []string{"a.bin", "b.bin"}, effectivePaths(t, e, prefix, after[0]))
	got, err := os.ReadFile(findRestored(t, dir, "a.bin"))
	require.NoError(t, err)
	assert.Equal(t, a2, string(got), "the HEAD restores the modified a.bin")
	_, err = os.Stat(findRestored(t, dir, "b.bin"))
	require.NoError(t, err)
}

// findRestored returns the path of the restored file named name under dir.
func findRestored(t *testing.T, dir, name string) string {
	t.Helper()
	var found string
	require.NoError(t, filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && info.Name() == name {
			found = p
		}
		return err
	}))
	require.NotEmpty(t, found, "no %s restored under %s", name, dir)
	return found
}
