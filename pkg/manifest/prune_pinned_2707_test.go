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

// TestPlanKeepLast_APinnedVersionWhoseParentItPrunesPlans pins #2792 review
// round 2. A version alsoKeep pins whose parent the plan prunes was refused
// (#2707's side note), but the pins prune passes can leave such a gap, and
// such a prune went ahead before. It plans again, as before #2707: of
// v1 <- v2 <- v3 <- v4 <- v5, a keep-last 1 that pins v4 and v3 keeps them
// as they are, and compacts v5, which builds on v4, so v5 isn't left chained
// through v4 and v3 to v2, a manifest the prune deletes.
func TestPlanKeepLast_APinnedVersionWhoseParentItPrunesPlans(t *testing.T) {
	v1, v2, v3, _ := buildChain3()
	v4 := &Manifest{UploadID: "u4", DatasetID: "u1", VersionOrdinal: 4, PreviousManifestID: "u3",
		Files: []FileEntry{fileEntry("c", "k4", 4)}, Chunks: []ChunkEntry{{S3Key: "k4"}}}
	v5 := &Manifest{UploadID: "u5", DatasetID: "u1", VersionOrdinal: 5, PreviousManifestID: "u4",
		Files: []FileEntry{fileEntry("d", "k5", 5)}, Chunks: []ChunkEntry{{S3Key: "k5"}}}
	all := []*Manifest{v1, v2, v3, v4, v5}
	fetch := chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3, "u4": v4, "u5": v5})
	plan, err := PlanKeepLast(context.Background(), all, 1, fetch, "u4", "u3")
	require.NoError(t, err)
	assert.Equal(t, []string{"u5", "u4", "u3"}, ids(plan.Keep))
	assert.Equal(t, []string{"u2", "u1"}, ids(plan.Prune))
	assert.Equal(t, []string{"u5"}, plan.CompactIDs, "v5 builds on v4, whose chain reaches a pruned version")

	// Its whole chain pinned, nothing is pruned below it, or compacted.
	plan, err = PlanKeepLast(context.Background(), all, 1, fetch, "u4", "u3", "u2", "u1")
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
	// Round 3: judged with the pins found for keep-last 2, which a prune at
	// 1 reads again.
	assert.ErrorContains(t, err, "Each --keep-last named keeps the 1 version(s) that a compaction's backup "+
		"builds on, as this prune found them for --keep-last 2: a prune at that value reads the backups again, "+
		"so it may keep other versions, or refuse")

	plan, err := PlanKeepLast(context.Background(), vs, 1, fetch, "u3")
	require.NoError(t, err, "the --keep-last 1 the refusal names")
	assert.Equal(t, []string{"u5", "u3"}, ids(plan.Keep))
	assert.NotEmpty(t, plan.Prune, "and it prunes something")
	assert.Empty(t, plan.CompactIDs)
}
