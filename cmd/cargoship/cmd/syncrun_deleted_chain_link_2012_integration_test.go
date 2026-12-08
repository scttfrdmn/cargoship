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

// chainLinkDataset2012 runs three cycles of a write-only writer on its
// manifest cache: v1 stores a.txt and b.txt, v2 a.txt changed, and v3 a.txt
// changed again. So the dataset reads nothing of v2, but a restore of v3
// still reads v2's manifest, a link of its chain. It returns the cycle's
// params, the source and the three versions.
func chainLinkDataset2012(t *testing.T, e *uploadEmulator) (syncRunParams, string, []*manifest.Manifest) {
	t.Helper()
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-3*time.Hour))
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v3\n", time.Now().Add(-2*time.Hour))
	third, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, third.DeltaSource, "the writer must cycle on its manifest cache")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	require.Equal(t, vs[1].UploadID, vs[2].PreviousManifestID, "v3 must chain through v2")
	return p, src, vs
}

// TestRunOneSync_CachedChainWithDeletedLinkGivesAFullVersion pins #2012, the
// gap #1643 item 2 left. A write-only writer's cycle looked for the uploads
// whose objects the cached dataset reads, but not for the versions its chain
// runs through. So after an operator deleted a version a later one all
// replaced, with `delete --allow-dependents`, the cycle reported no changes,
// and the next version chained to a dataset whose restore fails to fetch the
// deleted manifest, while the heartbeat said nothing. The cache entry records
// the chain, so the cycle now finds the link gone and uploads a full version
// in the same dataset.
func TestRunOneSync_CachedChainWithDeletedLinkGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, vs := chainLinkDataset2012(t, e)
	ds, head, v2 := vs[0].DatasetID, vs[2], vs[1].UploadID

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.NoError(t, err, out)

	// No change in the source, but the dataset as cached doesn't restore.
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges, "the dataset as cached chains through %s, which was deleted", v2)
	assert.Contains(t, res.ParentWarning, v2)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	assert.Empty(t, full.PreviousManifestID, "the new version must not chain to the broken one (%s)", head.UploadID)
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Equal(t, ds, full.DatasetID, "it stays in the dataset")
	assert.Equal(t, head.VersionOrdinal+1, full.VersionOrdinal)
	assert.Len(t, full.Files, 2, "every file is uploaded again")
	assertDatasetRestores(t, e, p.prefix, map[string]string{"a.txt": "cargoship-test a, v3\n", "b.txt": "cargoship-test b\n"})

	// A change after it builds on the full version, with no warning.
	touchFile(t, src, "b.txt", "cargoship-test b, v5\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.False(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 4)
	assert.Equal(t, full.UploadID, vs[3].PreviousManifestID)
	assertDatasetRestores(t, e, p.prefix, map[string]string{"a.txt": "cargoship-test a, v3\n", "b.txt": "cargoship-test b, v5\n"})
}

// TestRunOneSync_CachedChainCompactedByPruneBuildsOn pins the other side of
// #2012: a `dataset prune` that compacts the version the cache builds on
// removes the manifests of the versions before it, and the whole of v2,
// which the dataset no longer reads. That is no delete: the compacted
// version builds on nothing, and the dataset restores. The cycle must not
// take the links the prune removed for deleted ones, and must go on building
// on the compacted version.
func TestRunOneSync_CachedChainCompactedByPruneBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, vs := chainLinkDataset2012(t, e)
	ds, head := vs[0].DatasetID, vs[2]

	url := "s3://" + e.bucket + "/" + p.prefix
	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", ds, "--keep-last", "1", "--force",
		"--region", testRegion)
	require.NoError(t, err, out)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 1, "the prune keeps only v3:\n%s", out)
	require.Empty(t, vs[0].PreviousManifestID, "the prune compacts v3:\n%s", out)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges, "the compacted dataset restores, and the source hasn't changed")
	assert.Empty(t, res.ParentWarning)

	touchFile(t, src, "b.txt", "cargoship-test b, v5\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.False(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, head.UploadID, vs[1].PreviousManifestID, "the cycle builds on the compacted version")
	assert.Equal(t, manifest.SyncTypeIncremental, vs[1].SyncType)
	assertDatasetRestores(t, e, p.prefix, map[string]string{"a.txt": "cargoship-test a, v3\n", "b.txt": "cargoship-test b, v5\n"})
}
