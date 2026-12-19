//go:build integration

package cmd

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_AHeldRootedChainIsDeletedNewestFirstThenPruned pins #2594. The
// prune refusal of a dataset with versions held rooted said to keep them
// until #2141 is fixed, which shipped and never changed prune. It names the
// ways that work now, and this is the delete one, run as it says:
//
//   - versions 1 and 2, a sync chain, are held rooted;
//   - the next sync stores version 3, a full version, which builds on
//     neither, and version 4 builds on it;
//   - prune is refused, naming both, the move and the delete;
//   - the delete of version 1 is refused, since version 2 builds on it;
//   - version 2's dry run deletes nothing, and its delete and then version
//     1's go on;
//   - prune then runs, and the kept version restores every file.
func TestPrune_AHeldRootedChainIsDeletedNewestFirstThenPruned(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	const prefix = "x"
	want := map[string]string{"keep1.txt": "cargoship-test 2594 keep1\n", "old.txt": "cargoship-test 2594 old\n"}
	src := writeSourceTree(t, want)
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
	v1 := e.newUploadID(t, prefix)
	want["keep2.txt"] = "cargoship-test 2594 keep2\n"
	touchFile(t, src, "keep2.txt", want["keep2.txt"], time.Now().Add(-3*time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
	v2 := e.newUploadID(t, prefix, v1)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	dataset, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)
	e.rootUpload(t, prefix, v1)
	e.rootUpload(t, prefix, v2)

	want["mid.txt"] = "cargoship-test 2594 mid\n"
	touchFile(t, src, "mid.txt", want["mid.txt"], time.Now().Add(-2*time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
	v3 := e.newUploadID(t, prefix, v1, v2)
	m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v3)
	require.NoError(t, err)
	require.Empty(t, m3.PreviousManifestID, "the sync stores a full version in place of one built on the rooted chain")
	require.Equal(t, dataset, m3.DatasetID, "it continues the dataset")
	want["next.txt"] = "cargoship-test 2594 next\n"
	touchFile(t, src, "next.txt", want["next.txt"], time.Now().Add(-time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
	v4 := e.newUploadID(t, prefix, v1, v2, v3)
	m4, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v4)
	require.NoError(t, err)
	require.Equal(t, v3, m4.PreviousManifestID, "version 4 builds on the full version")

	prune := func() (string, error) {
		t.Helper()
		return runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
			"--keep-last", "1", "--force", "--region", testRegion)
	}
	before := e.bucketState(t, prefix)
	out, err := prune()
	require.Error(t, err, "a prune of a dataset with versions held rooted:\n%s", out)
	t.Log(err)
	assert.Contains(t, err.Error(), "refusing to prune dataset "+dataset)
	assert.Contains(t, err.Error(), "version "+v1+" ")
	assert.Contains(t, err.Error(), "version "+v2+" ")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	assert.NotContains(t, err.Error(), "issues/2141", "it doesn't send the user to wait for #2141")
	assert.NotContains(t, err.Error(), "until then")
	assert.Contains(t, err.Error(), "move the objects of each such version from there to the same keys under s3://"+
		e.bucket+"/"+prefix+"/uploads/<id>/", "it names the move")
	assert.Contains(t, err.Error(), "cargoship delete s3://"+e.bucket+"/"+prefix+"/uploads/<id> --dry-run",
		"it names the delete, dry run first")
	assert.Contains(t, err.Error(), "delete the versions before it newest first")
	assert.Equal(t, before, e.bucketState(t, prefix), "nothing was deleted")

	// The way the refusal names: version 2, which builds on version 1,
	// first.
	url := func(id string) string { return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id }
	out, err = runOut(t, NewDeleteCmd(), url(v1), "--region", testRegion, "--yes")
	require.Error(t, err, "the delete of version 1, which version 2 builds on:\n%s", out)
	assert.Contains(t, err.Error(), "refusing to delete "+v1+": 1 dependent upload(s) ("+v2+") would be stranded")
	assert.Equal(t, before, e.bucketState(t, prefix), "nothing was deleted")

	out, err = runOut(t, NewDeleteCmd(), url(v2), "--region", testRegion, "--dry-run")
	require.NoError(t, err, "the dry run of version 2's delete:\n%s", out)
	assert.Contains(t, out, "s3://"+e.bucket+"//"+prefix+"/uploads/"+v2+"/", "it names its objects under the rooted root")
	assert.Equal(t, before, e.bucketState(t, prefix), "a dry run deletes nothing")
	for _, id := range []string{v2, v1} {
		out, err = runOut(t, NewDeleteCmd(), url(id), "--region", testRegion, "--yes")
		require.NoError(t, err, "the delete of version %s:\n%s", id, out)
		assert.Contains(t, out, "Deletion complete!")
		assert.Empty(t, e.keys(t, "/"+prefix+"/uploads/"+id), "its objects under the rooted root are deleted")
		assert.Empty(t, e.keys(t, prefix+"/uploads/"+id), "and its manifest")
	}

	out, err = prune()
	require.NoError(t, err, "the prune, once no version is held rooted:\n%s", out)
	t.Log(out)
	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url(v4), dest, "--region", testRegion, "--all")
	require.NoError(t, err, "restore of the kept version:\n%s", out)
	for name, body := range want {
		got, err := os.ReadFile(findRestored(t, dest, name))
		require.NoError(t, err, name)
		assert.Equal(t, body, string(got), name)
	}
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+v3+"/"+manifest.ManifestFileNameGZ), "the prune removed version 3")
}
