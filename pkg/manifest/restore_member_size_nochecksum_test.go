package manifest

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wellFormedChunk returns a .tar.zst with one regular member, name, holding
// data.
func wellFormedChunk(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}))
	_, err := tw.Write(data)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	var out bytes.Buffer
	zw, err := zstd.NewWriter(&out)
	require.NoError(t, err)
	_, err = zw.Write(raw.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return out.Bytes()
}

// TestExtractFromChunkData_HeaderSizeCheckedWithoutChecksum pins #1434's
// header-size half: the whole-chunk path compared the tar header's size with
// the manifest's only when the file had a checksum of its own (#985). A file
// recorded without one (--no-file-checksums, #548) in a chunk with no checksum
// either had no proof at all, so a header claiming more than the manifest
// records streamed that many bytes to disk, and the file restored at the
// header's size. The frame path and verify --deep always check; this path now
// does too, whenever verification is on.
func TestExtractFromChunkData_HeaderSizeCheckedWithoutChecksum(t *testing.T) {
	recorded := []byte("cargoship-test 1434 recorded")
	archived := append(append([]byte{}, recorded...), bytes.Repeat([]byte("x"), 64*1024)...)
	entry := FileEntry{Path: "/src/f.bin", Size: int64(len(recorded)), S3Key: "chunk-0.tar.zst"} // no Checksum
	m := &Manifest{Version: ManifestVersion, Bucket: "b", Prefix: "p", CompressionType: "zstd",
		SourcePath: "/src", Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0.tar.zst"}}, Files: []FileEntry{entry}}
	se := NewSelectiveExtractor(m, &mockS3Client{}, 0)
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	n, _, err := se.extractFromChunk(bytes.NewReader(wellFormedChunk(t, entry.Path, archived)), entry.S3Key,
		[]*FileEntry{&m.Files[0]}, root, dest)
	if fi, serr := os.Stat(filepath.Join(dest, "f.bin")); serr == nil {
		assert.Failf(t, "restored at the header's size", "f.bin is %d bytes; the manifest records %d", fi.Size(), entry.Size)
	}
	assert.Zero(t, n)
	require.Error(t, err, "a member larger than the manifest records must fail the file")
	assert.Contains(t, err.Error(), "the archive holds")
	noTempFiles(t, dest)
}
