package manifest

import (
	"archive/tar"
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// framedUncheckedChunk is a framed .tar.zst chunk (#436) holding one file with
// no checksum of its own (--no-file-checksums), cut into two frames in the
// middle of the file, as the archiver cuts a large file. A framed chunk records
// no whole-object checksum (#522); its frames' checksums are its integrity. It
// returns the manifest, the file's bytes, the stored object, and the object
// with one byte of the file's content flipped inside the second frame, which
// still decodes (the frames carry no zstd content checksum of their own).
func framedUncheckedChunk(t *testing.T) (*Manifest, []byte, []byte, []byte) {
	t.Helper()
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	const name = "/src/big.bin"
	// Incompressible after a fixed text prefix, so zstd stores the content as
	// raw blocks and a flipped byte stays decodable.
	rng := rand.New(rand.NewSource(1167))
	content := append([]byte("cargoship-frame-proof-"), make([]byte, 64<<10)...)
	_, _ = rng.Read(content[len("cargoship-frame-proof-"):])

	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
	_, err := tw.Write(content)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	stream := tarBuf.Bytes()

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderCRC(false), zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	cut := int64(512 + len(content)/2) // mid-file
	f1 := enc.EncodeAll(stream[:cut], nil)
	f2 := enc.EncodeAll(stream[cut:], nil)
	good := append(append([]byte{}, f1...), f2...)

	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256, FormatFeatures: []string{FormatFeatureFrames}}
	m.Files = []FileEntry{{Path: name, Size: int64(len(content)), S3Key: key, ArchiveOffset: 512, ObjectETag: "e", Mode: new(uint32(0o644))}}
	m.Chunks = []ChunkEntry{{ID: 0, S3Key: key, CompressedSize: int64(len(good)), Frames: []FrameEntry{
		{CompressedOffset: 0, CompressedSize: int64(len(f1)), UncompressedOffset: 0, UncompressedSize: cut, Checksum: sha256hex(f1)},
		{CompressedOffset: int64(len(f1)), CompressedSize: int64(len(f2)), UncompressedOffset: cut,
			UncompressedSize: int64(len(stream)) - cut, Checksum: sha256hex(f2)},
	}}}
	require.Nil(t, findFrame(m.Chunks[0].Frames, 512, int64(len(content))), "the file must span frames")

	bad := append([]byte(nil), good...)
	probe := content[len(content)-64 : len(content)-32] // in the second frame
	i := bytes.Index(bad[len(f1):], probe)
	require.Positive(t, i, "the second frame must store the content raw")
	bad[len(f1)+i] ^= 0x01
	return m, content, good, bad
}

// TestBatchRestore_FramedChunkFileWithNoChecksum pins #1167: a file with no
// checksum of its own that spans frames is restored from the whole chunk
// (no single frame holds it), and it was written unverified, because #978's
// check used the whole-object checksum, which a framed chunk doesn't record.
// The chunk's frame checksums now cover it: one corrupt frame and the restore
// refuses, unless --no-verify.
func TestBatchRestore_FramedChunkFileWithNoChecksum(t *testing.T) {
	m, content, good, bad := framedUncheckedChunk(t)
	key := m.Chunks[0].S3Key
	name := m.Files[0].Path

	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, &sizedObject{key: key, data: bad}, 0).
		BatchRestore(restoreCtx(t), []string{name}, dest)
	require.NoError(t, err)
	assert.Zero(t, stats.Restored, "a file in a chunk whose frames fail their checksums may not be restored")
	assert.Equal(t, int64(1), stats.Failed)
	assert.True(t, hasReason(stats, "chunk checksum mismatch"), "reasons: %v", stats.Errors)
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "no file and no temporary file may be left")

	dest = t.TempDir()
	stats, err = NewSelectiveExtractor(m, &sizedObject{key: key, data: good}, 0).
		BatchRestore(restoreCtx(t), []string{name}, dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	got, err := os.ReadFile(filepath.Join(dest, "big.bin"))
	require.NoError(t, err)
	assert.Equal(t, content, got, "an intact framed chunk restores")

	dest = t.TempDir()
	stats, err = NewSelectiveExtractor(m, &sizedObject{key: key, data: bad}, 0).SetVerify(false).
		BatchRestore(restoreCtx(t), []string{name}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "--no-verify restores what is stored")

	// A framed chunk from before per-frame checksums (#439) records no digest
	// at all, so there is nothing to check the file against: it restores as
	// stored, as before.
	for i := range m.Chunks[0].Frames {
		m.Chunks[0].Frames[i].Checksum = ""
	}
	dest = t.TempDir()
	stats, err = NewSelectiveExtractor(m, &sizedObject{key: key, data: bad}, 0).
		BatchRestore(restoreCtx(t), []string{name}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
}
