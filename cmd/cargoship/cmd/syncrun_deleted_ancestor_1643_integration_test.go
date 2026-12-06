//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_CachedChainWithDeletedAncestorGivesAFullVersion pins
// #1643 item 2. A write-only writer diffs against its manifest cache and
// lists only the version it builds on (#1561), so when an operator deleted a
// version under it with `delete --allow-dependents`, the writer went on
// chaining to a dataset that no longer restores, and reported no changes.
// Its cycle now looks for the uploads whose objects the cached dataset
// reads, and when one is gone uploads a full version in the same dataset.
func TestRunOneSync_CachedChainWithDeletedAncestorGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-2*time.Hour))
	second, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "b.txt", "cargoship-test b, v3\n", time.Now().Add(-time.Hour))
	third, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, third.DeltaSource)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	ds, head, v2 := vs[0].DatasetID, vs[2], second.Result.UploadID

	// v2 holds the only copy of a.txt v2; v3 builds on it.
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.NoError(t, err, out)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges, "the cache says a.txt v2 is stored, but the version that stored it was deleted")
	assert.Contains(t, res.ParentWarning, v2)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	assert.Empty(t, full.PreviousManifestID, "the new version must not chain to the broken one (%s)", head.UploadID)
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Equal(t, ds, full.DatasetID, "it stays in the dataset")
	assert.Equal(t, head.VersionOrdinal+1, full.VersionOrdinal)
	assert.Len(t, full.Files, 2, "every file is uploaded again")
	assertDatasetRestores(t, e, p.prefix, map[string]string{"a.txt": "cargoship-test a, v2\n", "b.txt": "cargoship-test b, v3\n"})

	// The cycle after builds on the full version.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning)
}
