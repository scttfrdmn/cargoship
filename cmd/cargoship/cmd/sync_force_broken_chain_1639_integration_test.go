//go:build integration

package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSync_ForceOnABrokenChainIsGuarded pins #1639's review. `sync --force`
// guarded its full version against the dataset as of the HEAD it replaces,
// resolved through HEAD's chain. When that chain can't be resolved (a version
// in it deleted with --allow-dependents, a chain past the depth limit, a link
// to another dataset), it guarded against nothing, but the full version
// still joined the dataset. A plain sync refuses such a chain (#992) and says
// to use --force, so --force on a half-mounted share wrote a version with 1
// of the 4 files, and a prune then deleted the rest. The guard now counts
// against what the dataset's readable versions hold.
func TestSync_ForceOnABrokenChainIsGuarded(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "force-broken-chain-1639"
	src, unmount := partlyMountedTree(t)
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(5*time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test a, v3\n", time.Now().Add(10*time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+vs[1].UploadID, "--yes",
		"--allow-dependents", "--region", testRegion)
	require.NoError(t, err, out)
	require.Error(t, e.sync(t, src, prefix), "a plain sync refuses the broken chain (#992)")

	unmount()
	err = e.sync(t, src, prefix, "--force")
	assertFullVersionRefused(t, err, "--max-delete-percent")
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "nothing is recorded")

	require.NoError(t, e.sync(t, src, prefix, "--force", "--max-delete-percent", "100"))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	assert.Equal(t, vs[0].DatasetID, vs[2].DatasetID, "it still continues the dataset")
	assert.Len(t, vs[2].Files, 1)
}
