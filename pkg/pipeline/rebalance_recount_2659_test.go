package pipeline

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestAnalyzeShardBalance_RecountsEveryManifestThatListsAnotherUploadsEntry
// pins the review of #2665, finding C. The analysis counted a manifest's
// shards from its own entries only when it listed another upload's file
// that isn't a duplicate. A compacted version whose merged files are all
// duplicates, or that keeps only a merged version's chunk entry, was judged
// by the statistics it stores, which a balance before v0.55.0 counted with
// the other upload's entries (#2659): the analysis, the plan and the call
// that nothing would be gained ran on them.
func TestAnalyzeShardBalance_RecountsEveryManifestThatListsAnotherUploadsEntry(t *testing.T) {
	v1 := syncedVersion("v1", "", 2, placed{"/s/a.dat", 0, 900})
	v2 := syncedVersion("v2", "v1", 2, placed{"/s/g.dat", 0, 100}, placed{"/s/h.dat", 1, 100})
	// inflated is what a balance before v0.55.0 stored: shard 0 counts
	// v1's chunk and a.dat with v2's g.dat.
	inflated := []manifest.ShardEntry{
		{ID: 0, FileCount: 2, UncompressedSize: 1000, CompressedSize: 1000, ChunkCount: 2,
			ChunkKeys: []string{"uploads/v1/shard-0/chunk-0.tar", "uploads/v2/shard-0/chunk-0.tar"}},
		{ID: 1, FileCount: 1, UncompressedSize: 100, CompressedSize: 100, ChunkCount: 1,
			ChunkKeys: []string{"uploads/v2/shard-1/chunk-0.tar"}},
	}
	for _, tc := range []struct {
		name  string
		merge func(m *manifest.Manifest)
	}{
		{"its merged files are duplicates", func(m *manifest.Manifest) {
			for i := range m.Files {
				if strings.HasPrefix(m.Files[i].S3Key, "uploads/v1/") {
					m.Files[i].IsDuplicate = true
				}
			}
		}},
		{"it keeps only a merged chunk entry", func(m *manifest.Manifest) {
			m.Files = slices.DeleteFunc(m.Files, func(f manifest.FileEntry) bool {
				return strings.HasPrefix(f.S3Key, "uploads/v1/")
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := manifest.MergeChain([]*manifest.Manifest{v2, v1})
			tc.merge(m)
			m.Shards = append([]manifest.ShardEntry(nil), inflated...)

			b, err := AnalyzeShardBalance(m, 1.5)
			require.NoError(t, err)
			for _, s := range b.ShardStats {
				assert.Equal(t, int64(100), s.UncompressedSize, "shard %d counts v2's own file", s.ShardID)
				assert.Equal(t, int64(1), s.FileCount, "shard %d", s.ShardID)
				assert.Equal(t, 1, s.ChunkCount, "shard %d counts v2's own chunk", s.ShardID)
				assert.Equal(t, int64(100), s.CompressedSize, "shard %d", s.ShardID)
			}
			assert.True(t, b.IsBalanced, "v2's own files are one in each shard: %s", b.Recommendation)
		})
	}
}
