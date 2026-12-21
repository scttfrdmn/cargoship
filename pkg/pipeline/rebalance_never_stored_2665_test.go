package pipeline

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestAnalyzeShardBalance_CountsNoFileThatWasNeverStored pins the review
// of #2665, round 2, finding 2. A file a failed run of a release before
// v0.42.0 listed with no key (#902) was never stored, and the plan moves
// none (createRebalancePlan), but the analysis kept the statistics a
// manifest stores when it listed no other upload's entry. A recount by a
// balance or a repair before v0.55.0 counted such a file in the shard its
// entry records, 0 when it has none, so the analysis called shard 0
// overloaded by bytes no move can take out of it, and the plan moved a.dat,
// the one file there, into shard 1: the shards then held 0 and 200 bytes
// where they held 100 each. The analysis, the plan and the recount a
// balance stores (RecomputeShardStats) count only the files and chunks the
// upload stored.
func TestAnalyzeShardBalance_CountsNoFileThatWasNeverStored(t *testing.T) {
	never := func() *manifest.Manifest {
		m := syncedVersion("v1", "", 2, placed{"/s/a.dat", 0, 100}, placed{"/s/b.dat", 1, 100})
		m.Files = append(m.Files, manifest.FileEntry{Path: "/s/never.dat", Size: 900})
		m.TotalFiles++
		m.TotalBytes += 900
		// As a recount before v0.55.0 stored them: shard 0 counts never.dat.
		m.Shards[0].FileCount++
		m.Shards[0].UncompressedSize += 900
		return m
	}

	b, err := AnalyzeShardBalance(never(), 1.5)
	require.NoError(t, err)
	for _, s := range b.ShardStats {
		assert.Equal(t, int64(100), s.UncompressedSize, "shard %d counts the file stored in it", s.ShardID)
		assert.Equal(t, int64(1), s.FileCount, "shard %d", s.ShardID)
	}
	assert.True(t, b.IsBalanced, "one stored file in each shard: %s", b.Recommendation)

	result, err := RebalanceShards(context.Background(), never(), &RebalanceConfig{ImbalanceThreshold: 1.5, DryRun: true})
	require.NoError(t, err)
	var moved []string
	if result.Plan != nil {
		for _, mv := range result.Plan.Moves {
			moved = append(moved, mv.File.Path)
		}
	}
	assert.Empty(t, moved, "nothing to move")

	t.Run("the recount a balance stores counts the same", func(t *testing.T) {
		m := never()
		m.RecomputeShardStats()
		b2, err := AnalyzeShardBalance(m, 1.5)
		require.NoError(t, err)
		assert.Equal(t, b.ShardStats, b2.ShardStats)
	})
}
