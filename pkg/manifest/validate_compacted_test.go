package manifest

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chunkedVersion is one sync version as the pipeline writes it: one chunk per
// shard, each numbered 0 within its shard and keyed under its own upload.
func chunkedVersion(uploadID, prev string, shards int, paths ...string) *Manifest {
	m := &Manifest{Version: ManifestVersion, UploadID: uploadID, CreatedAt: time.Now(), Bucket: "b", Region: "us-east-1",
		Prefix: "p", PreviousManifestID: prev, ShardCount: shards}
	for s := 0; s < shards; s++ {
		m.Shards = append(m.Shards, ShardEntry{ID: s})
	}
	for i, path := range paths {
		shard := i % shards
		key := fmt.Sprintf("uploads/%s/shard-%d/chunk-0.tar.zst", uploadID, shard)
		if i < shards {
			m.Chunks = append(m.Chunks, ChunkEntry{ID: 0, ShardID: shard, S3Key: key, FileCount: 1,
				UncompressedSize: 10, CompressedSize: 5, Checksum: "c"})
			m.Shards[shard].ChunkCount++
		}
		m.Files = append(m.Files, FileEntry{Path: path, Size: 10, ChunkID: 0, ShardID: shard, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	m.TotalChunks, m.TotalFiles, m.TotalBytes = len(m.Chunks), int64(len(m.Files)), int64(10*len(m.Files))
	return m
}

// TestValidator_CompactedManifest pins #1451: a manifest dataset prune
// compacted holds the chunks and files of every version it merged, each with
// its own upload's chunk and shard IDs, under the newest version's upload ID
// and shard count. Every healthy pruned dataset failed validation.
func TestValidator_CompactedManifest(t *testing.T) {
	v1 := chunkedVersion("v1", "", 4, "/s/a", "/s/b", "/s/c", "/s/d")
	v2 := chunkedVersion("v2", "v1", 2, "/s/a")

	t.Run("chunks of two versions with the same IDs", func(t *testing.T) {
		r := NewValidator(MergeChain([]*Manifest{v2, v1})).Validate()
		assert.True(t, r.Valid, "%v", r.Errors)
	})

	t.Run("an older version's shards past the head's shard count", func(t *testing.T) {
		merged := MergeChain([]*Manifest{v2, v1})
		require.Equal(t, 2, merged.ShardCount)
		var past bool
		for _, c := range merged.Chunks {
			past = past || c.ShardID >= merged.ShardCount
		}
		require.True(t, past, "the test needs a chunk in v1's shard 2 or 3")
		r := NewValidator(merged).Validate()
		assert.True(t, r.Valid, "%v", r.Errors)
	})

	t.Run("a deletion-only head", func(t *testing.T) {
		head := &Manifest{Version: ManifestVersion, UploadID: "v3", CreatedAt: time.Now(), Bucket: "b", Region: "us-east-1",
			Prefix: "p", PreviousManifestID: "v2", DeletedPaths: []string{"/s/b"}}
		merged := MergeChain([]*Manifest{head, v2, v1})
		require.Zero(t, merged.ShardCount)
		r := NewValidator(merged).Validate()
		assert.True(t, r.Valid, "%v", r.Errors)
	})

	t.Run("a direct deletion-only head", func(t *testing.T) {
		d1 := directUploadManifest()
		head := &Manifest{Version: ManifestVersion, UploadID: "head", CreatedAt: time.Now(), Bucket: d1.Bucket, Region: d1.Region,
			Prefix: d1.Prefix, PreviousManifestID: d1.UploadID, DeletedPaths: []string{d1.Files[0].Path}}
		merged := MergeChain([]*Manifest{head, d1})
		require.Zero(t, merged.ShardCount)
		r := NewValidator(merged).Validate()
		assert.True(t, r.Valid, "%v", r.Errors)
	})

	t.Run("the same object twice is still a duplicate", func(t *testing.T) {
		merged := MergeChain([]*Manifest{v2, v1})
		dup := merged.Chunks[0]
		dup.ID = 99
		merged.Chunks = append(merged.Chunks, dup)
		merged.TotalChunks = len(merged.Chunks)
		r := NewValidator(merged).Validate()
		assert.False(t, r.Valid)
		assert.False(t, r.Checks["chunk_consistency"])
	})

	t.Run("one upload's chunk IDs are still unique", func(t *testing.T) {
		m := chunkedVersion("v1", "", 2, "/s/a", "/s/b")
		m.Chunks[1].ShardID = 0
		r := NewValidator(m).Validate()
		assert.False(t, r.Valid)
		assert.False(t, r.Checks["chunk_consistency"])
	})

	t.Run("the head's own entries keep the shard range", func(t *testing.T) {
		merged := MergeChain([]*Manifest{v2, v1})
		for i := range merged.Chunks {
			if strings.Contains(merged.Chunks[i].S3Key, "/v2/") {
				merged.Chunks[i].ShardID = 7
			}
		}
		r := NewValidator(merged).Validate()
		assert.False(t, r.Valid, "a v2 chunk in shard 7 of 2 is out of range")
	})

	t.Run("a key under a prefix with an uploads segment", func(t *testing.T) {
		a := chunkedVersion("v1", "", 2, "/s/a", "/s/b")
		b := chunkedVersion("v2", "v1", 1, "/s/a")
		for _, m := range []*Manifest{a, b} {
			m.Prefix = "team/uploads"
		}
		r := NewValidator(MergeChain([]*Manifest{b, a})).Validate()
		assert.True(t, r.Valid, "%v", r.Errors)
	})
}
