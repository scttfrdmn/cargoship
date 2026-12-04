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
			if m.PlaceholderCompression() {
				t.Error("a measured result must not read as the old placeholders")
			}
		})
	}
}

// TestAchievedCompressionRatio_OldManifest: a manifest written before v0.51.0
// records the placeholders 3 and 1.0 (#1447). It still reads, and its ratio
// comes from its chunk sizes; one with no chunks has no ratio to give.
func TestAchievedCompressionRatio_OldManifest(t *testing.T) {
	old := &Manifest{CompressionLevel: 3, CompressionRatio: 1.0, Chunks: []ChunkEntry{
		{UncompressedSize: 9_700_000, CompressedSize: 2_700},
	}}
	if !old.PlaceholderCompression() {
		t.Fatal("3 and 1.0 are the placeholders")
	}
	if r, ok := old.AchievedCompressionRatio(); !ok || r != 2_700.0/9_700_000 {
		t.Errorf("ratio %v ok %v, want the chunks' %v", r, ok, 2_700.0/9_700_000)
	}
	if _, ok := (&Manifest{CompressionLevel: 3, CompressionRatio: 1.0}).AchievedCompressionRatio(); ok {
		t.Error("an old manifest with no chunks has no ratio to give")
	}
	if r, ok := (&Manifest{CompressionLevel: 6, CompressionRatio: 0.4}).AchievedCompressionRatio(); !ok || r != 0.4 {
		t.Errorf("a recorded ratio is used as is: %v %v", r, ok)
	}
}

// TestNewBuilderFromExisting_KeepsTheResumedLevel: a resume counts the
// interrupted run's compressed chunks at the level its partial manifest
// records, so a resume that compresses fewer chunks keeps the upload's
// level. A pre-v0.51.0 partial's placeholder level counts for nothing.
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
		{"partial with the old placeholders", 3, 1.0, 9, 9},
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
