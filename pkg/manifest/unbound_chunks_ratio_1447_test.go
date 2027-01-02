package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestWithoutUnboundChunks_RecordsTheRatioOfWhatStays pins the meeting of
// #1440 and #1447: Finalize records compression_ratio over every chunk, and a
// resume that replaced a stored chunk then drops it with WithoutUnboundChunks,
// which left the ratio counting the dropped chunk's bytes. The copy's ratio is
// over the chunks it keeps; its level and the input are unchanged.
func TestWithoutUnboundChunks_RecordsTheRatioOfWhatStays(t *testing.T) {
	const replaced, kept = "uploads/u/shard-0/chunk-1.tar.zst", "uploads/u/shard-0/chunk-2.tar.zst"
	m := &Manifest{
		TotalChunks: 2,
		Files:       []FileEntry{{Path: "a", S3Key: kept, ObjectETag: "e", Mode: new(uint32(0o644))}},
		Chunks: []ChunkEntry{
			{ID: 1, S3Key: replaced, FileCount: 1, UncompressedSize: 1000, CompressedSize: 900},
			{ID: 2, S3Key: kept, FileCount: 1, UncompressedSize: 1000, CompressedSize: 100},
		},
		Shards: []ShardEntry{{ID: 0, ChunkCount: 2, FileCount: 2, ChunkKeys: []string{replaced, kept}}},
	}
	m.recordAchievedCompression(map[int]int{9: 2}) // as Finalize does
	assert.InDelta(t, 0.5, m.CompressionRatio, 1e-12)

	got, dropped := m.WithoutUnboundChunks(map[string]bool{replaced: true, kept: true})
	assert.Len(t, dropped, 1)
	assert.InDelta(t, 0.1, got.CompressionRatio, 1e-12, "the ratio of the chunk that stays")
	assert.Equal(t, 9, got.CompressionLevel, "the level is a count of chunks compressed, kept as recorded")
	assert.InDelta(t, 0.5, m.CompressionRatio, 1e-12, "the input is unchanged")

	t.Run("every chunk dropped", func(t *testing.T) {
		only := &Manifest{TotalChunks: 1, Files: []FileEntry{{Path: "a", S3Key: "uploads/u/files/a", ObjectETag: "e", Mode: new(uint32(0o644))}},
			Chunks: []ChunkEntry{{ID: 1, S3Key: replaced, UncompressedSize: 1000, CompressedSize: 900}}}
		only.recordAchievedCompression(map[int]int{9: 1})
		got, _ := only.WithoutUnboundChunks(map[string]bool{replaced: true})
		assert.Empty(t, got.Chunks)
		assert.Equal(t, 1.0, got.CompressionRatio, "no chunks: the files are stored as they are")
	})
}
