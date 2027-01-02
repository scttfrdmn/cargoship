package manifest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uncheckedChunk is a plain .tar chunk whose files carry no checksum of their
// own (--no-file-checksums, or an upload from before CSH-SEC-002), with the
// whole-object SHA-256 every unframed chunk records. It returns the manifest
// and the stored object with one byte of b.txt's content flipped.
func uncheckedChunk(t *testing.T) (*Manifest, []byte, []byte) {
	t.Helper()
	const key = "uploads/u/shard-0/chunk-0.tar"
	files := map[string][]byte{
		"/src/a.txt": []byte("cargoship-chunk-checksum-a\n"),
		"/src/b.txt": []byte("cargoship-chunk-checksum-b\n"),
	}
	var obj bytes.Buffer
	tw := tar.NewWriter(&obj)
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256}
	for _, name := range []string{"/src/a.txt", "/src/b.txt"} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg}))
		_, err := tw.Write(files[name])
		require.NoError(t, err)
		m.Files = append(m.Files, FileEntry{Path: name, Size: int64(len(files[name])), S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	require.NoError(t, tw.Close())
	good := obj.Bytes()
	sum := sha256.Sum256(good)
	m.Chunks = []ChunkEntry{{ID: 0, S3Key: key, CompressedSize: int64(len(good)), Checksum: hex.EncodeToString(sum[:])}}

	bad := append([]byte(nil), good...)
	i := bytes.Index(bad, files["/src/b.txt"])
	require.Positive(t, i)
	bad[i] ^= 0x20 // 'c' -> 'C': same size, different bytes
	return m, good, bad
}

// TestBatchRestore_VerifiesTheChunkChecksum pins #978: restore checked
// per-file checksums and frame checksums, never the whole-chunk
// ChunkEntry.Checksum it holds. When the files carry no checksum of their own,
// a corrupted plain .tar chunk restored the wrong bytes and reported success.
// A file with nothing else to check it is now committed only once the chunk's
// checksum matches.
func TestBatchRestore_VerifiesTheChunkChecksum(t *testing.T) {
	m, _, bad := uncheckedChunk(t)
	key := m.Chunks[0].S3Key
	se := NewSelectiveExtractor(m, &sizedObject{key: key, data: bad}, 0)
	dest := t.TempDir()
	stats, err := se.BatchRestore(restoreCtx(t), []string{"/src/a.txt", "/src/b.txt"}, dest)
	require.NoError(t, err)
	assert.Zero(t, stats.Restored, "nothing from a chunk that fails its checksum may be restored")
	assert.Equal(t, int64(2), stats.Failed)
	assert.True(t, hasReason(stats, "chunk checksum mismatch"), "reasons: %v", stats.Errors)
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "no file and no temporary file may be left")
}

// TestBatchRestore_ChunkChecksumGoodAndOptOut: an intact chunk restores, and
// --no-verify restores the stored bytes as they are.
func TestBatchRestore_ChunkChecksumGoodAndOptOut(t *testing.T) {
	m, good, bad := uncheckedChunk(t)
	key := m.Chunks[0].S3Key

	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, &sizedObject{key: key, data: good}, 0).
		BatchRestore(restoreCtx(t), []string{"/src/b.txt"}, dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
	require.NoError(t, err)
	assert.Equal(t, "cargoship-chunk-checksum-b\n", string(got))

	dest = t.TempDir()
	stats, err = NewSelectiveExtractor(m, &sizedObject{key: key, data: bad}, 0).SetVerify(false).
		BatchRestore(restoreCtx(t), []string{"/src/b.txt"}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "--no-verify restores what is stored")
}

// TestBatchRestore_FileChecksumsNeedNoChunkCheck: a file with its own checksum
// is judged by it alone, so a flipped byte in ANOTHER file of the chunk does
// not fail it.
func TestBatchRestore_FileChecksumsNeedNoChunkCheck(t *testing.T) {
	m, _, bad := uncheckedChunk(t)
	a := sha256.Sum256([]byte("cargoship-chunk-checksum-a\n"))
	m.Files[0].Checksum = hex.EncodeToString(a[:])
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, &sizedObject{key: m.Chunks[0].S3Key, data: bad}, 0).
		BatchRestore(restoreCtx(t), []string{"/src/a.txt"}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
}
