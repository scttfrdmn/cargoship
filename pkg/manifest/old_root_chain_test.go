package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// v0161ChunkedFixture is an archive written by the released v0.16.1 binary
// (#322). Its manifest is format 2.0 and records the pre-#445 uncompressed
// estimate (12 MiB) as the CompressedSize of an object of a few KB, with a
// checksum set.
const v0161ChunkedFixture = "../../tests/e2e/testdata/archives/v0.16.1/chunked/objects/archives/uploads/20260803-32b43ac8"

// v0161FileSHA256 are the fixture's file digests (fixture.json), by base name.
var v0161FileSHA256 = map[string]string{
	"big-a.bin": "f1839d02b263284e15044c806b4b91c54f6a62915699c66137be799b81581ef4",
	"big-b.bin": "4954a537082cbdb3fc6be102791ffcdfb105841169c34139d323bf9fc787e51f",
}

// TestRestore_OldRootChainJudgesEachChunkByItsWriter pins #971. MergeChain gave
// the merged view the NEWEST manifest's format version, so once this build
// appended a version to a chain rooted in a v0.16–v0.23 upload, the restore
// trusted the old chunk's recorded size as a lower bound and rejected the
// (correct, much smaller) object as truncated.
func TestRestore_OldRootChainJudgesEachChunkByItsWriter(t *testing.T) {
	root, err := LoadManifestFromFile(filepath.Join(v0161ChunkedFixture, ManifestFileNameGZ))
	require.NoError(t, err)
	require.Equal(t, "2.0", root.Version)
	require.Len(t, root.Chunks, 1)
	oldChunk, err := os.ReadFile(filepath.Join(v0161ChunkedFixture, "shard-0", "chunk-0.tar.zst"))
	require.NoError(t, err)
	require.Less(t, int64(len(oldChunk)), root.Chunks[0].CompressedSize, "the fixture must record the pre-#445 estimate")
	require.NotEmpty(t, root.Chunks[0].Checksum)

	// A delta written by this build: one new file in a chunk of its own, with the
	// true size and checksum the current writer records.
	const newKey = "uploads/20261128-newdelta/shard-0/chunk-0.tar.zst"
	newFile := FileEntry{Path: "/new-src/new.txt", Size: 64, ChunkID: 0, S3Key: newKey}
	newChunk := buildZstdTar(t, []FileEntry{newFile})
	delta := &Manifest{
		Version: ManifestVersion, UploadID: "20261128-newdelta", PreviousManifestID: root.UploadID,
		Bucket: root.Bucket, Prefix: root.Prefix, CompressionType: "zstd", SourcePath: "/new-src",
		Files:  []FileEntry{newFile},
		Chunks: []ChunkEntry{{ID: 0, S3Key: newKey, CompressedSize: int64(len(newChunk)), Checksum: sha256hex(newChunk)}},
	}

	eff := MergeChain([]*Manifest{delta, root})
	require.Equal(t, ManifestVersion, eff.Version, "the merged view keeps the newest version's metadata")

	client := &mockS3Client{chunks: map[string][]byte{
		ResolveObjectKey(root.Prefix, root.Bucket, root.Chunks[0].S3Key): oldChunk,
		ResolveObjectKey(delta.Prefix, delta.Bucket, newKey):             newChunk,
	}}
	targets := []string{newFile.Path}
	for _, f := range root.Files {
		targets = append(targets, f.Path)
	}
	out := t.TempDir()
	stats, err := NewSelectiveExtractor(eff, client, 0).BatchRestore(context.Background(), targets, out)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "restore failures: %v", stats.Errors)

	for base, want := range v0161FileSHA256 {
		var found string
		require.NoError(t, filepath.Walk(out, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && info.Name() == base {
				found = p
			}
			return err
		}))
		require.NotEmpty(t, found, "%s was not restored", base)
		got, err := os.ReadFile(found)
		require.NoError(t, err)
		sum := sha256.Sum256(got)
		assert.Equal(t, want, hex.EncodeToString(sum[:]), "%s must restore byte-identically", base)
	}

	// The new chunk is still judged by the current rule: truncate it and the
	// restore must notice.
	client.chunks[ResolveObjectKey(delta.Prefix, delta.Bucket, newKey)] = newChunk[:len(newChunk)-1]
	stats, err = NewSelectiveExtractor(eff, client, 0).BatchRestore(context.Background(), []string{newFile.Path}, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Failed, "a truncated chunk from a current writer must still fail")
	assert.True(t, hasReason(stats, "truncated or incomplete upload"), "by the size check: %v", stats.Errors)
}

// TestTrustedChunkSize_UsesTheChunksWriterVersion: after MergeChain, the size
// rule follows the version that wrote the chunk, not the merged manifest's.
func TestTrustedChunkSize_UsesTheChunksWriterVersion(t *testing.T) {
	old := &Manifest{Version: "2.0", UploadID: "v1",
		Chunks: []ChunkEntry{{S3Key: "old", CompressedSize: 100, Checksum: "abc"}},
		Files:  []FileEntry{{Path: "/a", S3Key: "old"}}}
	cur := &Manifest{Version: "2.2", UploadID: "v2", PreviousManifestID: "v1",
		Chunks: []ChunkEntry{{S3Key: "new", CompressedSize: 50, Checksum: "def"}},
		Files:  []FileEntry{{Path: "/b", S3Key: "new"}}}
	eff := MergeChain([]*Manifest{cur, old})
	se := &SelectiveExtractor{manifest: eff}
	assert.Equal(t, int64(0), se.trustedChunkSize("old"), "a 2.0 chunk's size is an estimate")
	assert.Equal(t, int64(50), se.trustedChunkSize("new"), "a 2.2 chunk's size is still a lower bound")

	// Merging an already merged view keeps each chunk's writer.
	newer := &Manifest{Version: "2.2", UploadID: "v3", PreviousManifestID: "v2",
		Files: []FileEntry{{Path: "/c", S3Key: "new"}}}
	eff2 := MergeChain([]*Manifest{newer, eff})
	assert.Equal(t, int64(0), (&SelectiveExtractor{manifest: eff2}).trustedChunkSize("old"))

	c := ChunkEntry{}
	assert.Equal(t, "2.1", c.WriterVersion("2.1"), "an unmerged chunk takes its manifest's version")
}
