package manifest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecomputeShardStats_CountsOnlyTheManifestsOwnEntries pins #2659. A
// manifest dataset prune compacted lists the files and chunks of each version
// it merged, in the shards of the upload that stored them, under the newest
// version's upload ID and shard count (#1451). RecomputeShardStats counted
// them by their shard IDs, in the newest version's shards with the same IDs:
// after a balance, the statistics of shard 1 counted v1's file and chunk in
// v1's shard 1 with v2's own. One past v2's shard count was counted nowhere.
// A shard counts the manifest's own entries, as the statistics a compaction
// copies from its newest version do (MergeChain).
func TestRecomputeShardStats_CountsOnlyTheManifestsOwnEntries(t *testing.T) {
	v1 := chunkedVersion("v1", "", 4, "/s/a", "/s/b", "/s/c", "/s/d")
	v2 := chunkedVersion("v2", "v1", 2, "/s/a", "/s/e")
	m := MergeChain([]*Manifest{v2, v1})
	require.Equal(t, 2, m.ShardCount)
	byShard := map[int]int{}
	for _, f := range m.Files {
		if strings.HasPrefix(f.S3Key, "uploads/v1/") {
			byShard[f.ShardID]++
		}
	}
	require.Equal(t, map[int]int{1: 1, 2: 1, 3: 1}, byShard,
		"the test needs a file of v1 in v2's shard 1, and in shards past v2's count")

	m.RecomputeShardStats()

	for _, s := range m.Shards {
		key := fmt.Sprintf("uploads/v2/shard-%d/chunk-0.tar.zst", s.ID)
		assert.Equal(t, int64(1), s.FileCount, "shard %d's files", s.ID)
		assert.Equal(t, int64(10), s.UncompressedSize, "shard %d's size", s.ID)
		assert.Equal(t, 1, s.ChunkCount, "shard %d's chunks", s.ID)
		assert.Equal(t, int64(5), s.CompressedSize, "shard %d's compressed size", s.ID)
		assert.Equal(t, []string{key}, s.ChunkKeys, "shard %d's chunk keys", s.ID)
	}
}
