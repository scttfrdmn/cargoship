package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestStoredBytes sums what a restore would fetch, by resolved key: chunks by
// CompressedSize, direct objects by file Size, each object once (#1119).
func TestStoredBytes(t *testing.T) {
	m := &Manifest{Bucket: "b", Prefix: "archives",
		Chunks: []ChunkEntry{
			{S3Key: "uploads/u/shard-0/chunk-0.tar.zst", CompressedSize: 100},
			{S3Key: "uploads/u/shard-0/chunk-1.tar.zst", CompressedSize: 40},
		},
		Files: []FileEntry{
			{Path: "/s/a", Size: 500, S3Key: "uploads/u/shard-0/chunk-0.tar.zst"},
			{Path: "/s/b", Size: 600, S3Key: "uploads/u/shard-0/chunk-0.tar.zst"},
			{Path: "/s/c", Size: 7, S3Key: "uploads/u/files/c", ObjectETag: "e", Mode: new(uint32(0o644))},
		}}
	se := NewSelectiveExtractor(m, nil, 0)

	all := se.AllChunkKeys()
	assert.Equal(t, int64(140), se.StoredBytes(all), "every chunk, by compressed size")

	keys := se.ChunkKeysForPaths([]string{"/s/a", "/s/b", "/s/c"})
	assert.Equal(t, int64(107), se.StoredBytes(keys), "chunk 0 once, plus the direct object")
	assert.Equal(t, int64(0), se.StoredBytes([]string{"uploads/u/shard-0/chunk-0.tar.zst"}),
		"a raw key under a prefix names no object")
	assert.Equal(t, int64(0), se.StoredBytes(nil))

	moved := NewSelectiveExtractor(m, nil, 0).SetPrefix("copy")
	assert.Equal(t, int64(140), moved.StoredBytes(moved.AllChunkKeys()), "keys resolve against the read prefix")
}
