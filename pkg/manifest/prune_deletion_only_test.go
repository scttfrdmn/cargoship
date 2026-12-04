package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlanKeepLast_DeletionOnlyVersion pins #1452: a deletion-only version
// (no files, no chunks) counted as "direct", so prune refused every chunked
// dataset that had one, claiming it mixed direct and chunked versions.
func TestPlanKeepLast_DeletionOnlyVersion(t *testing.T) {
	v1, _, _, _ := buildChain3()
	v1.Files = append(v1.Files, fileEntry("gone", "k1", 1))
	v2 := &Manifest{UploadID: "u2", DatasetID: "u1", VersionOrdinal: 2, PreviousManifestID: "u1",
		DeletedPaths: []string{"gone"}}
	v3 := &Manifest{UploadID: "u3", DatasetID: "u1", VersionOrdinal: 3, PreviousManifestID: "u2",
		Files: []FileEntry{fileEntry("a", "k3", 3)}, Chunks: []ChunkEntry{{S3Key: "k3"}}}
	fetch := chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3})

	for _, order := range [][]*Manifest{{v1, v2, v3}, {v2, v1, v3}, {v2, v3, v1}} {
		plan, err := PlanKeepLast(context.Background(), order, 1, fetch)
		require.NoError(t, err, "a deletion-only version is neither direct nor chunked")
		assert.Equal(t, []string{"u3"}, ids(plan.Keep))
		assert.Equal(t, []string{"u3"}, plan.CompactIDs)
		assert.Equal(t, []string{"k1"}, plan.PrunableObjectKeys())
	}

	// A deletion-only HEAD is kept and compacted like any other version.
	plan, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2}, 1, fetch)
	require.NoError(t, err)
	assert.Equal(t, []string{"u2"}, ids(plan.Keep))
	assert.Equal(t, []string{"u2"}, plan.CompactIDs)
	assert.True(t, plan.KeepObjectKeys["k1"], "the HEAD still needs file a in k1")

	// A real mix still is refused, and the deletion-only version is named so.
	v3.Chunks = nil
	_, err = PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 1, fetch)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "version 3 (upload u3) is direct")
	assert.NotContains(t, err.Error(), "version 2 (upload u2)")
	assert.Contains(t, mixedChainError(v1, v2).Error(), "version 2 (upload u2) is deletion-only")
}
