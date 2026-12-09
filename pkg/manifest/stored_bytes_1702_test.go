package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestUploadStoredBytes (#1702): what S3 stores of an upload, which the budget
// prices its storage on, is each chunk's object, at the size its manifest
// entry records where its writer recorded the bytes it wrote: format 2.1 or
// later, with a whole-object checksum or frames. Elsewhere the size is an
// estimate (#971), so the chunk counts the bytes of the files stored in it,
// each part once and no duplicate, which errs high for compressible data. A
// direct upload's objects are its files, at their sizes.
func TestUploadStoredBytes(t *testing.T) {
	files := []FileEntry{
		{Path: "a", Size: 1000, S3Key: "c0"},
		{Path: "b", Size: 500, S3Key: "c0"},
		{Path: "a-copy", Size: 1000, S3Key: "c0", IsDuplicate: true},
		{Path: "big", Size: 4000, Offset: 0, Length: 3000, PartIndex: 0, S3Key: "c1"},
		{Path: "big", Size: 4000, Offset: 3000, Length: 1000, PartIndex: 1, S3Key: "c2"},
	}
	chunks := func(c0 ChunkEntry) []ChunkEntry {
		c0.S3Key = "c0"
		return []ChunkEntry{c0,
			{ID: 1, S3Key: "c1", CompressedSize: 30, Checksum: "sum1"},
			{ID: 2, S3Key: "c2", CompressedSize: 10, Frames: []FrameEntry{{CompressedSize: 10}}}}
	}
	for name, tc := range map[string]struct {
		m    *Manifest
		want int64
	}{
		"each chunk's object, checksummed or framed": {
			m:    &Manifest{Version: ManifestVersion, Files: files, Chunks: chunks(ChunkEntry{CompressedSize: 100, Checksum: "sum0"})},
			want: 100 + 30 + 10,
		},
		"a chunk with no checksum or frames counts its files": {
			m:    &Manifest{Version: ManifestVersion, Files: files, Chunks: chunks(ChunkEntry{CompressedSize: 100})},
			want: 1000 + 500 + 30 + 10,
		},
		"before format 2.1, every chunk counts its files": {
			m:    &Manifest{Version: "2.0", Files: files, Chunks: chunks(ChunkEntry{CompressedSize: 100, Checksum: "sum0"})},
			want: 1000 + 500 + 3000 + 1000,
		},
		"a direct upload's objects are its files": {
			m: &Manifest{Version: ManifestVersion, Files: []FileEntry{
				{Path: "a", Size: 1000, S3Key: "p/uploads/u/files/a"}, {Path: "b", Size: 500, S3Key: "p/uploads/u/files/b"}}},
			want: 1500,
		},
		"none": {m: &Manifest{Version: ManifestVersion}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, UploadStoredBytes(tc.m))
		})
	}
	assert.Zero(t, UploadStoredBytes(nil))
}

// TestStoredChunkSize (#1702): a chunk's recorded size is the object's when
// its writer recorded the bytes it wrote, and 0, not known, otherwise.
func TestStoredChunkSize(t *testing.T) {
	assert.Equal(t, int64(100), StoredChunkSize(&ChunkEntry{CompressedSize: 100, Checksum: "sum"}, ManifestVersion))
	assert.Equal(t, int64(100), StoredChunkSize(&ChunkEntry{CompressedSize: 100, Frames: []FrameEntry{{}}}, "2.1"))
	assert.Zero(t, StoredChunkSize(&ChunkEntry{CompressedSize: 100}, ManifestVersion), "no checksum, no frames")
	assert.Zero(t, StoredChunkSize(&ChunkEntry{CompressedSize: 100, Checksum: "sum"}, "2.0"), "before format 2.1")
	assert.Zero(t, StoredChunkSize(&ChunkEntry{CompressedSize: 0, Checksum: "sum"}, ManifestVersion), "no size")
}
