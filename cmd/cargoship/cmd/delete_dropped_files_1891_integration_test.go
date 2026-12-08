//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
	assert.Contains(t, err.Error(), "doesn't track deletes")
	assert.Contains(t, err.Error(), "--allow-dropping-files")
	assert.NotContains(t, err.Error(), "found re-checking", "refused before the prompt, not by the re-check after it")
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

// TestDelete_ADependentKeepsNoFileThroughTheDeletedVersion pins #1891
// review round 2 (finding 1). v2 builds on v1 and adds c.txt; b.txt is then
// deleted locally, and sync --force writes v3, a full version without it. No
// sync tracks deletes. The plan resolved the kept versions with v1 among
// them, so v2's chain reached b.txt through the version being deleted, and
// `delete v1 --allow-dependents` named nothing, in a dry run too, and exited
// 0: b.txt was then in no version a restore can read, v3 leaving it out and
// v2's chain broken. A version whose chain passes through the deleted one
// keeps no file.
func TestDelete_ADependentKeepsNoFileThroughTheDeletedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-dependent-drops"
	src := writeSourceTree(t, map[string]string{"a.txt": "keep a\n", "b.txt": "keep b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "c.txt", "keep c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	require.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID, "v2 builds on v1")
	require.Empty(t, vs[2].PreviousManifestID, "the test needs a full v3")
	assertTrackDeletes(t, e, prefix, false)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[0].UploadID

	out, err := runOut(t, NewDeleteCmd(), url, "--dry-run", "--allow-dependents", "--region", testRegion)
	assert.Error(t, err, "the delete drops b.txt, which only v1 and v2, through v1, hold:\n%s", out)
	assert.Contains(t, out, "This delete would be REFUSED")
	assert.Contains(t, out, "b.txt")

	out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--allow-dependents", "--region", testRegion)
	require.Error(t, err, "the delete drops b.txt:\n%s", out)
	assert.Contains(t, err.Error(), "refusing to delete")
	assert.Contains(t, err.Error(), "b.txt")
	assert.NotContains(t, err.Error(), "a.txt", "v3 holds a.txt")
	assert.NotContains(t, err.Error(), "c.txt", "v3 holds c.txt")
	require.Len(t, deletionTestVersions(t, e, prefix), 3, "nothing was deleted")
}

// TestDelete_AnInterruptedUploadIsNoVersionToDropFrom is #1891's control
// for an interrupted upload (#1534): it has only its partial manifest, and
// is no version of its dataset, so the files only it stored aren't the
// dataset's, and its delete goes as before, though the dataset's syncs
// don't track deletes.
func TestDelete_AnInterruptedUploadIsNoVersionToDropFrom(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-interrupted-drops"
	src := writeSourceTree(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "d.txt", "d, new in the interrupted run\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	require.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID)
	assertTrackDeletes(t, e, prefix, false)
	url := e.interruptUpload(t, prefix, vs[1].UploadID)
	staleListing(t, nil)

	out, err := runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "interrupted")
	assert.NotContains(t, out, "is the last version of dataset")
	assert.Contains(t, out, "Deletion complete")
}

// TestDelete_AnInterruptedUploadKeepsNoFileOfTheDataset pins that #1891
// counts only versions as keeping a file: an interrupted run that stored
// b.txt again, on the full version that left it out, has only its partial
// manifest, which no restore reads, so v1 is still the last version that
// holds b.txt, and its delete is refused.
func TestDelete_AnInterruptedUploadKeepsNoFileOfTheDataset(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-interrupted-keeps"
	_, vs := keptDeletedFileDataset(t, e, prefix)
	touchFile(t, vs[1].SourcePath, "b.txt", "keep b, again\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, vs[1].SourcePath, prefix))
	all := deletionTestVersions(t, e, prefix)
	require.Len(t, all, 3)
	require.Equal(t, vs[1].UploadID, all[2].PreviousManifestID, "the interrupted run builds on the full version")
	require.True(t, slices.ContainsFunc(all[2].Files, func(f manifest.FileEntry) bool { return filepath.Base(f.Path) == "b.txt" }),
		"the interrupted run stores b.txt again")
	e.interruptUpload(t, prefix, all[2].UploadID)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+vs[0].UploadID, "--yes", "--region", testRegion)
	require.Error(t, err, "the interrupted run's b.txt is no version's:\n%s", out)
	assert.Contains(t, err.Error(), "b.txt")
	require.Len(t, deletionTestVersions(t, e, prefix), 2, "nothing was deleted")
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
