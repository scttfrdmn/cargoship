//go:build integration

package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSync_LegacySlashedPredecessorOnAnEmptiedSourceIsRefused pins #1757's
// round-1 review, N6 (P10). A chain with pre-#1012 "//" chunks gets a full
// version, as a --force sync does, and a full version of an emptied source
// records nothing: with --allow-empty-source the sync reported "unchanged",
// and the dataset's newest version still held every file. It is refused, as
// the --force sync is (#1642), and the refusal doesn't name --force, which
// this sync didn't pass.
func TestSync_LegacySlashedPredecessorOnAnEmptiedSourceIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	legacySlashedVersion(t, e, abs, "a.txt", "b.txt")
	emptyDir(t, src)

	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/p", "--region", testRegion, "--allow-empty-source", "--json")
	require.Error(t, err, "a full version of an emptied source must not report unchanged:\n%s", out)
	t.Log(err)
	assert.Contains(t, err.Error(), "full version")
	assert.NotContains(t, err.Error(), "--force", "this sync didn't pass --force")
	assert.Len(t, finalManifestKeys(t, e), 1, "nothing is recorded")
}

// TestSync_ForceOnAnEmptiedSourceOfAnEmptyDatasetGoesAhead pins #1757's
// round-1 review, M22: the --force refusal of an emptied source (#1642) is
// only for a dataset that holds files. One whose files were all recorded
// deleted leaves nothing for the full version to keep.
func TestSync_ForceOnAnEmptiedSourceOfAnEmptyDatasetGoesAhead(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	const prefix = "force-empty-dataset"
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	emptyDir(t, src)
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--allow-empty-source", "--track-deletes", "--max-delete-percent", "100"))
	require.Len(t, deletionTestVersions(t, e, prefix), 2, "the delete is recorded")

	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion,
		"--force", "--allow-empty-source", "--json")
	require.NoError(t, err, "the dataset holds no files, so there is nothing to keep:\n%s", out)
}
