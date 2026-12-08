//go:build integration

package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDelete_RefusesToDropAFileADatasetKeeps pins #1891. A sync without
// --track-deletes keeps a file deleted locally in the backup, but a full
// version (sync --force) leaves it out, and no version builds on the one
// before it, so `delete --yes` of that version took the file out of the
// backup with no word, and exited 0: "Deletion complete!". dataset prune
// refuses the same loss (#1757). Delete now plans the version's removal as
// prune plans a pruned one's, and refuses, in a dry run too, unless
// --allow-dropping-files.
func TestDelete_RefusesToDropAFileADatasetKeeps(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-dropped"
	_, vs := keptDeletedFileDataset(t, e, prefix)
	assertTrackDeletes(t, e, prefix, false)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[0].UploadID

	out, err := runOut(t, NewDeleteCmd(), url, "--dry-run", "--region", testRegion)
	assert.Error(t, err, "the delete drops b.txt, which the dataset keeps:\n%s", out)
	assert.Contains(t, out, "This delete would be REFUSED")
	assert.Contains(t, out, "b.txt")
	assert.Contains(t, out, "--allow-dropping-files")

	out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
	require.Error(t, err, "the delete drops b.txt, which the dataset keeps:\n%s", out)
	assert.Contains(t, err.Error(), "refusing to delete")
	assert.Contains(t, err.Error(), "b.txt")
	assert.Contains(t, err.Error(), "don't track deletes")
	assert.Contains(t, err.Error(), "--allow-dropping-files")
	assert.NotContains(t, err.Error(), "a.txt", "a.txt is in the version kept")
	assert.NotContains(t, out, "Deletion complete")
	require.Len(t, deletionTestVersions(t, e, prefix), 2, "nothing was deleted")

	dir := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dir, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	got, err := os.ReadFile(findRestored(t, dir, "b.txt"))
	require.NoError(t, err)
	assert.Equal(t, "keep b\n", string(got), "v1 still holds b.txt")

	out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--allow-dropping-files", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "b.txt", "the delete names what it drops")
	assert.Contains(t, out, "Deletion complete")
	require.Len(t, deletionTestVersions(t, e, prefix), 1)
}

// TestDelete_AVersionALaterOneHoldsWhollyDeletesAsBefore is #1891's
// control: a full version that holds every file of the one before it leaves
// nothing to drop, so its delete goes as before, and names nothing.
func TestDelete_AVersionALaterOneHoldsWhollyDeletesAsBefore(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-held"
	src := writeSourceTree(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	require.Empty(t, vs[1].PreviousManifestID, "the test needs a full v2")

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+vs[0].UploadID, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Drop")
	assert.Contains(t, out, "Deletion complete")
	require.Len(t, deletionTestVersions(t, e, prefix), 1)
}
