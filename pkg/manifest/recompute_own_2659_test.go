package manifest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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

// TestRecomputeShardStats_CountsAFileAsItsUploadRecordedIt pins what a
// shard's statistics mean, on each path that stores them (the review of
// #2665, round 2): the files, not counting duplicates, and the chunks the
// manifest's own upload stored in the shard. An upload records them as it
// stores each chunk (Builder.UpdateShardStats), and a balance recounts them
// the same way. A file a failed run of a release before
// v0.42.0 listed with no key (#902) was never stored: the upload counted it
// in no shard, so a recount doesn't either. A recount by a release before
// v0.55.0 counted it in the shard its entry records, 0 when it has none.
func TestRecomputeShardStats_CountsAFileAsItsUploadRecordedIt(t *testing.T) {
	b, err := NewBuilder("u1", "/s", "b", "p", "us-west-2")
	require.NoError(t, err)
	b.SetShardCount(2)
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, f := range []FileEntry{
		{Path: "a", Size: 100, ModTime: at, ChunkID: 0},
		{Path: "b", Size: 200, ModTime: at, ChunkID: 1},
		{Path: "never-stored", Size: 5000, ModTime: at, ChunkID: 2}, // its chunk failed
	} {
		b.AddFile(f)
	}
	for _, c := range []struct {
		id, shard int
		path      string
		size      int64
	}{{0, 0, "a", 100}, {1, 1, "b", 200}} {
		key := UploadKey("p", "u1", fmt.Sprintf("shard-%d/chunk-%d.tar.zst", c.shard, c.id))
		b.BindChunkFiles(c.id, c.shard, key, []ChunkFile{{Path: c.path, Size: c.size, ModTime: at}})
		b.AddChunk(ChunkEntry{ID: c.id, ShardID: c.shard, S3Key: key, FileCount: 1, FilePaths: []string{c.path},
			UncompressedSize: c.size, CompressedSize: c.size / 2})
		b.UpdateShardStats(c.shard, key, 1, c.size, c.size/2)
	}
	m := b.Build()
	require.Equal(t, "", m.Files[2].S3Key, "the test needs a file never stored")
	recorded := slices.Clone(m.Shards)

	m.RecomputeShardStats()

	assert.Equal(t, recorded, m.Shards, "the shards as the upload recorded them")
}
