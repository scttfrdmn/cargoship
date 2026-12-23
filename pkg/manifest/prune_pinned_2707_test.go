package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlanKeepLast_APinnedParentIsKept pins #2707. compactions took every
// version past the newest n for pruned, the versions alsoKeep pins
// included, so a keep-last 1 of v1 <- v2 <- v3 that pins v2, as a backup of
// a compaction that may still be undone pins it, with v1, the chain it
// builds on (backupChains), compacted v3, whose parent it keeps: a needless
// rewrite of the HEAD. A kept version whose parent is kept compacts nothing.
func TestPlanKeepLast_APinnedParentIsKept(t *testing.T) {
	v1, v2, v3, fetch := buildChain3()
	plan, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 1, fetch, "u2", "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"u3", "u2", "u1"}, ids(plan.Keep))
	assert.Empty(t, plan.Prune)
	assert.Empty(t, plan.CompactIDs, "v3 builds on v2, which is kept")

	// Not pinned, v2 is pruned, and v3, which builds on it, compacted.
	plan, err = PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 1, fetch)
	require.NoError(t, err)
	assert.Equal(t, []string{"u3"}, plan.CompactIDs)
}

// TestPlanKeepLast_APinnedVersionWhoseParentItPrunes pins #2707's side note.
// PlanKeepLast compacts only the newest n's versions whose parent it prunes,
// so a version alsoKeep pins whose parent it prunes was kept chained to a
// manifest the prune deletes, and could no longer be read. Prune pins a
// backup's whole chain (backupChains), so it never asks that; a plan that
// would is refused, naming both.
func TestPlanKeepLast_APinnedVersionWhoseParentItPrunes(t *testing.T) {
	v1, v2, v3, _ := buildChain3()
	v4 := &Manifest{UploadID: "u4", DatasetID: "u1", VersionOrdinal: 4, PreviousManifestID: "u3",
		Files: []FileEntry{fileEntry("c", "k4", 4)}, Chunks: []ChunkEntry{{S3Key: "k4"}}}
	fetch := chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3, "u4": v4})
	_, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3, v4}, 1, fetch, "u3")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "u3")
	assert.Contains(t, err.Error(), "u2")

	// Its whole chain pinned, nothing is pruned below it.
	plan, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3, v4}, 1, fetch, "u3", "u2", "u1")
	require.NoError(t, err)
	assert.Empty(t, plan.Prune)
	assert.Empty(t, plan.CompactIDs)
}

// TestPlanKeepLast_TheRefusalsSmallerKeepLastKeepsThePins pins #2792 review
// round 1. A refusal to compact a chain that mixes modes names the largest
// smaller --keep-last that plans a prune (keepLastThatPlans), but judged
// each value as if it pruned every version past it, those alsoKeep pins
// too. Here the dataset forks at v3, a full chunked version a backup pins:
// v5, the HEAD, is direct, on v3, and v4 is direct, on v2, direct, on v1,
// chunked. A keep-last 2 compacts v4 with its mixed chain, and is refused.
// A keep-last 1 keeps v3 and so compacts nothing, but it was judged to
// compact v5 with v3, and the refusal named no smaller value. Each value is
// now judged with the pins kept, as PlanKeepLast plans it.
func TestPlanKeepLast_TheRefusalsSmallerKeepLastKeepsThePins(t *testing.T) {
	vs := []*Manifest{modeVersion("u1", 1, "", "k1", true), modeVersion("u2", 2, "u1", "d2", false),
		modeVersion("u3", 3, "", "k3", true), modeVersion("u4", 4, "u2", "d4", false),
		modeVersion("u5", 5, "u3", "d5", false)}
	byID := map[string]*Manifest{}
	for _, v := range vs {
		byID[v.UploadID] = v
	}
	fetch := chainFetch(byID)
	_, err := PlanKeepLast(context.Background(), vs, 2, fetch, "u3")
	require.Error(t, err)
	assert.ErrorContains(t, err, "upload u4")
	assert.ErrorContains(t, err, "--keep-last 1 keeps fewer versions")

	plan, err := PlanKeepLast(context.Background(), vs, 1, fetch, "u3")
	require.NoError(t, err, "the --keep-last 1 the refusal names")
	assert.Equal(t, []string{"u5", "u3"}, ids(plan.Keep))
	assert.NotEmpty(t, plan.Prune, "and it prunes something")
	assert.Empty(t, plan.CompactIDs)
}
