package manifest

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oldPlainTarChunk builds a plain .tar chunk of n one-byte files, as a pre-#445
// writer recorded it: CompressedSize is the uncompressed CONTENT estimate (n
// bytes), while the object also carries a 512-byte header and 511 bytes of
// padding per member, about 1 KiB a file.
func oldPlainTarChunk(t *testing.T, n int) (*Manifest, []byte) {
	t.Helper()
	const key = "uploads/old/shard-0/chunk-0.tar"
	var obj bytes.Buffer
	tw := tar.NewWriter(&obj)
	m := &Manifest{Version: "2.0", UploadID: "old", Bucket: "b", CompressionType: "zstd", SourcePath: "/src"}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("/src/tiny/f-%04d.txt", i)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte{'c'})
		require.NoError(t, err)
		m.Files = append(m.Files, FileEntry{Path: name, Size: 1, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	require.NoError(t, tw.Close())
	m.Chunks = []ChunkEntry{{ID: 0, S3Key: key, FileCount: n, CompressedSize: int64(n), UncompressedSize: int64(n)}}
	return m, obj.Bytes()
}

// TestBatchRestore_OldPlainTarChunkOfSmallFiles pins #976: the read limit for
// a chunk was its recorded CompressedSize plus 1 MiB, but before #445 (v0.24.0)
// CompressedSize was the uncompressed-content estimate. A plain .tar chunk of
// many small files is larger than that by more than 1 MiB of headers and
// padding, so its restore was refused as over the safety limit. Such a size
// bounds nothing; the object's reported size does.
func TestBatchRestore_OldPlainTarChunkOfSmallFiles(t *testing.T) {
	old, obj := oldPlainTarChunk(t, 1500)
	require.Greater(t, int64(len(obj)), objectReadLimit(old.Chunks[0].CompressedSize),
		"the stored object must exceed the old limit, or this proves nothing")

	newer := &Manifest{Version: ManifestVersion, UploadID: "new", PreviousManifestID: "old", Bucket: "b",
		CompressionType: "zstd", SourcePath: "/src"}
	for name, m := range map[string]*Manifest{
		"2.0 manifest":        old,
		"2.0 root of a chain": MergeChain([]*Manifest{newer, old}), // #971/#1101: judged by its writer
	} {
		t.Run(name, func(t *testing.T) {
			targets := []string{"/src/tiny/f-0000.txt", "/src/tiny/f-0777.txt", "/src/tiny/f-1499.txt"}
			se := NewSelectiveExtractor(m, &sizedObject{key: m.Chunks[0].S3Key, data: obj}, 0)
			dest := t.TempDir()
			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			assert.Equal(t, int64(len(targets)), stats.Restored)
			got, err := os.ReadFile(filepath.Join(dest, "tiny", "f-0777.txt"))
			require.NoError(t, err)
			assert.Equal(t, []byte("c"), got)
		})
	}
}

// TestReadLimit: a size the manifest can vouch for bounds the read (plus
// slack); an untrusted one gives way to the object's reported size, within
// MaxObjectBytes.
func TestReadLimit(t *testing.T) {
	cl := func(n int64) *int64 { return &n }
	m := &Manifest{Version: ManifestVersion,
		Chunks: []ChunkEntry{
			{S3Key: "trusted", CompressedSize: 100, Checksum: "abc"},
			{S3Key: "estimate", CompressedSize: 100}, // no checksum or frames: an estimate
		},
		Files: []FileEntry{{Path: "/d", S3Key: "direct", Size: 50, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	se := NewSelectiveExtractor(m, nil, 0)
	assert.Equal(t, objectReadLimit(100), se.readLimit("trusted", cl(5<<20)), "a trusted size wins over the server's")
	assert.Equal(t, int64(5<<20), se.readLimit("estimate", cl(5<<20)))
	assert.Equal(t, int64(MaxObjectBytes), se.readLimit("estimate", nil))
	assert.Equal(t, int64(MaxObjectBytes), se.readLimit("estimate", cl(MaxObjectBytes+1)))
	assert.Equal(t, objectReadLimit(50), se.readLimit("direct", cl(5<<20)), "a direct object is bounded by its file size")
	assert.Equal(t, int64(MaxObjectBytes), se.readLimit("unknown", nil))
}
