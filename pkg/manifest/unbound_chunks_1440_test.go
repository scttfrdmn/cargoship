package manifest

import (
	"reflect"
	"testing"
)

// TestWithoutUnboundChunks pins #1440: a stored chunk a resume uploaded again,
// which no file is bound to, is left out of the final manifest and its shard's
// statistics. A chunk a file is bound to, directly or as a duplicate's
// original, stays, as does any chunk outside keys. The input is not changed.
func TestWithoutUnboundChunks(t *testing.T) {
	const (
		replaced = "uploads/u/shard-0/chunk-1.tar.zst"
		kept     = "uploads/u/shard-0/chunk-2.tar.zst"
		original = "uploads/u/shard-1/chunk-3.tar.zst"
		fresh    = "uploads/u/shard-1/chunk-9.tar.zst"
	)
	newManifest := func() *Manifest {
		return &Manifest{
			TotalChunks: 4,
			Files: []FileEntry{
				{Path: "a", S3Key: kept, ObjectETag: "e", Mode: new(uint32(0o644))},
				{Path: "b", S3Key: fresh, ObjectETag: "e", Mode: new(uint32(0o644))},
				{Path: "c", S3Key: "", OriginalS3Key: original},
			},
			Chunks: []ChunkEntry{
				{ID: 1, ShardID: 0, S3Key: replaced, FileCount: 51, UncompressedSize: 500, CompressedSize: 50},
				{ID: 2, ShardID: 0, S3Key: kept, FileCount: 1, UncompressedSize: 10, CompressedSize: 1},
				{ID: 3, ShardID: 1, S3Key: original, FileCount: 1, UncompressedSize: 10, CompressedSize: 1},
				{ID: 9, ShardID: 1, S3Key: fresh, FileCount: 1, UncompressedSize: 10, CompressedSize: 1},
			},
			Shards: []ShardEntry{
				{ID: 0, ChunkCount: 2, FileCount: 52, UncompressedSize: 510, CompressedSize: 51, ChunkKeys: []string{replaced, kept}},
				{ID: 1, ChunkCount: 2, FileCount: 2, UncompressedSize: 20, CompressedSize: 2, ChunkKeys: []string{original, fresh}},
			},
		}
	}
	stored := map[string]bool{replaced: true, kept: true, original: true}

	m := newManifest()
	got, dropped := m.WithoutUnboundChunks(stored)
	if len(dropped) != 1 || dropped[0].S3Key != replaced {
		t.Fatalf("dropped %+v, want only %s", dropped, replaced)
	}
	if got.TotalChunks != 3 || len(got.Chunks) != 3 {
		t.Errorf("TotalChunks %d, %d chunks; want 3", got.TotalChunks, len(got.Chunks))
	}
	wantShard := ShardEntry{ID: 0, ChunkCount: 1, FileCount: 1, UncompressedSize: 10, CompressedSize: 1, ChunkKeys: []string{kept}}
	if !reflect.DeepEqual(got.Shards[0], wantShard) {
		t.Errorf("shard 0 = %+v, want %+v", got.Shards[0], wantShard)
	}
	if !reflect.DeepEqual(got.Shards[1], newManifest().Shards[1]) {
		t.Errorf("shard 1 changed: %+v", got.Shards[1])
	}
	if !reflect.DeepEqual(m, newManifest()) {
		t.Error("the input manifest must be unchanged")
	}

	for name, keys := range map[string]map[string]bool{
		"not a resume":         nil,
		"every chunk is bound": {kept: true, original: true},
	} {
		if got, dropped := m.WithoutUnboundChunks(keys); got != m || dropped != nil {
			t.Errorf("%s: want m itself and nothing dropped, got %d dropped", name, len(dropped))
		}
	}
}
