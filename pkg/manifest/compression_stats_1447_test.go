package manifest

import (
	"testing"
)

// TestFinalize_RecordsTheCompressionAchieved pins #1447: Finalize records the
// chunks' stored bytes over their files' bytes as compression_ratio, and the
// level most compressed chunks used (the lowest on a tie) as
// compression_level. Plain tar chunks count toward the ratio, not the level.
func TestFinalize_RecordsTheCompressionAchieved(t *testing.T) {
	tests := []struct {
		name      string
		chunks    []ChunkEntry
		levels    []int
		wantRatio float64
		wantLevel int
	}{
		{"no chunks: stored as they are", nil, nil, 1.0, 0},
		{"one level", []ChunkEntry{{UncompressedSize: 1000, CompressedSize: 250}}, []int{9}, 0.25, 9},
		{"most chunks win", []ChunkEntry{{UncompressedSize: 600, CompressedSize: 100}, {UncompressedSize: 400, CompressedSize: 100}},
			[]int{6, 9, 6}, 0.2, 6},
		{"a tie takes the lowest", []ChunkEntry{{UncompressedSize: 100, CompressedSize: 50}}, []int{9, 1}, 0.5, 1},
		{"plain tar chunks only", []ChunkEntry{{UncompressedSize: 100, CompressedSize: 110}}, []int{0}, 1.1, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBuilder("20261204-0123456789abcdef", "/src", "b", "p", "us-east-1")
			if err != nil {
				t.Fatal(err)
			}
			b.SetCompression("zstd", 0, 0)
			for _, c := range tc.chunks {
				b.AddChunk(c)
			}
			for _, l := range tc.levels {
				b.RecordChunkLevel(l)
			}
			m := b.Finalize()
			if m.CompressionRatio != tc.wantRatio || m.CompressionLevel != tc.wantLevel {
				t.Errorf("ratio %v level %d, want %v and %d", m.CompressionRatio, m.CompressionLevel, tc.wantRatio, tc.wantLevel)
			}
		})
	}
}

// TestNewBuilderFromExisting_KeepsTheResumedLevel: a resume counts the
// interrupted run's compressed chunks at the level its partial manifest
// records, so a resume that compresses fewer chunks keeps the upload's
// level. The level 3 and ratio 1.0 a writer before v0.51.0 left as
// placeholders count as measured (#3166): no such partial is read.
func TestNewBuilderFromExisting_KeepsTheResumedLevel(t *testing.T) {
	chunks := []ChunkEntry{
		{S3Key: "uploads/u/shard-0/chunk-0.tar.zst", UncompressedSize: 100, CompressedSize: 10},
		{S3Key: "uploads/u/shard-0/chunk-1.tar.zst", UncompressedSize: 100, CompressedSize: 10},
		{S3Key: "uploads/u/shard-1/chunk-2.tar", UncompressedSize: 100, CompressedSize: 100},
	}
	for _, tc := range []struct {
		name         string
		level        int
		ratio        float64
		resumedLevel int
		want         int
	}{
		{"partial from v0.51.0 or later", 6, 0, 9, 6},
		{"partial that measured level 3 and ratio 1.0", 3, 1.0, 9, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBuilderFromExisting(&Manifest{UploadID: "u", CompressionLevel: tc.level, CompressionRatio: tc.ratio,
				Chunks: append([]ChunkEntry(nil), chunks...)})
			if err != nil {
				t.Fatal(err)
			}
			b.AddChunk(ChunkEntry{S3Key: "uploads/u/shard-1/chunk-3.tar.zst", UncompressedSize: 100, CompressedSize: 10})
			b.RecordChunkLevel(tc.resumedLevel)
			if got := b.Finalize().CompressionLevel; got != tc.want {
				t.Errorf("level %d, want %d", got, tc.want)
			}
		})
	}
}
