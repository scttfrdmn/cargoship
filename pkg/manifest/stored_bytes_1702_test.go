package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestUploadStoredBytes (#1702): what S3 stores of an upload, which the budget
// prices its storage on, is each chunk's object, at the size its manifest
// entry records where its writer recorded the bytes it wrote: format 2.1 or
// later, with a whole-object checksum or frames that sum to it. Elsewhere the
// size is an estimate (#971), and #2094's review: so is the upload's, 0, not
// known, so the budget records it on its raw bytes, which reconcile measures.
// A direct upload's objects are its files, at their sizes.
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
		"a chunk with no checksum or frames: not known": {
			m: &Manifest{Version: ManifestVersion, Files: files, Chunks: chunks(ChunkEntry{CompressedSize: 100})},
		},
		"a chunk whose frames don't sum to its size: not known": {
			m: &Manifest{Version: ManifestVersion, Files: files, Chunks: chunks(ChunkEntry{CompressedSize: 1,
				Frames: []FrameEntry{{CompressedSize: 60}, {CompressedOffset: 60, CompressedSize: 40}}})},
		},
		"before format 2.1: not known": {
			m: &Manifest{Version: "2.0", Files: files, Chunks: chunks(ChunkEntry{CompressedSize: 100, Checksum: "sum0"})},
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
// its writer recorded the bytes it wrote, and 0, not known, otherwise. #2094's
// review: a framed chunk's only when its frames, which tile the object, sum to
// it. A partial manifest edited to set one framed chunk's size to 1 priced a
// 1.5 MB chunk at a byte, on a resume, which without --skip-existing doesn't
// check it against S3. A restore judges a chunk's size by trustedChunkSize,
// which this doesn't change.
func TestStoredChunkSize(t *testing.T) {
	frames := []FrameEntry{{CompressedSize: 60}, {CompressedOffset: 60, CompressedSize: 40}}
	assert.Equal(t, int64(100), StoredChunkSize(&ChunkEntry{CompressedSize: 100, Checksum: "sum"}, ManifestVersion))
	assert.Equal(t, int64(100), StoredChunkSize(&ChunkEntry{CompressedSize: 100, Frames: frames}, "2.1"))
	assert.Zero(t, StoredChunkSize(&ChunkEntry{CompressedSize: 1, Frames: frames}, "2.1"), "frames that don't sum to it")
	assert.Zero(t, StoredChunkSize(&ChunkEntry{CompressedSize: 1, Frames: frames, Checksum: "sum"}, "2.1"),
		"frames that don't sum to it, with a checksum")
	assert.Zero(t, StoredChunkSize(&ChunkEntry{CompressedSize: 100}, ManifestVersion), "no checksum, no frames")
	assert.Zero(t, StoredChunkSize(&ChunkEntry{CompressedSize: 100, Checksum: "sum"}, "2.0"), "before format 2.1")
	assert.Zero(t, StoredChunkSize(&ChunkEntry{CompressedSize: 0, Checksum: "sum"}, ManifestVersion), "no size")
}
