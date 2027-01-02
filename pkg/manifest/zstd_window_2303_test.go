package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// crafted2303 is #2303's 10-byte zstd frame: it declares a 512 MiB window
// (window descriptor 0x98) and holds one raw block, "x". The default
// decoder sized its history to the window before decoding anything.
var crafted2303 = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x98, 0x09, 0x00, 0x00, 'x'}

// craftedAllocCeiling is far more than a bounded decoder of crafted2303
// allocates, and far less than the 512 MiB its window asks for.
const craftedAllocCeiling = 64 << 20

// crafted2303Manifest is an upload of /src/a.txt in one .tar.zst chunk,
// with no frame index, so a restore decodes the chunk as a whole stream.
func crafted2303Manifest() (*Manifest, string) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	return &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files:  []FileEntry{{Path: "/src/a.txt", Size: 1, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}, key
}

// TestRestore_AChunkDeclaringAHugeWindowFailsFast pins #2303 at the
// restore: a chunk whose frame declares a 512 MiB window made each of the
// restore's groups allocate 512 MiB before any check, about 8 GiB across
// the 16 a restore runs at once. The chunk's decoder is bounded to the
// window CargoShip writes, so the restore fails the file at once, naming
// the window, without the allocation.
func TestRestore_AChunkDeclaringAHugeWindowFailsFast(t *testing.T) {
	m, key := crafted2303Manifest()
	client := &mockS3Client{chunks: map[string][]byte{key: crafted2303}}
	se := NewSelectiveExtractor(m, client, 0)
	var stats *RestoreStats
	var err error
	alloc := totalAlloc(t, func() {
		stats, err = se.BatchRestore(restoreCtx(t), []string{"/src/a.txt"}, t.TempDir())
	})
	require.NoError(t, err)
	t.Logf("the restore allocated %d MiB: %v", alloc>>20, stats.Errors)
	assert.Equal(t, int64(0), stats.Restored)
	assert.Equal(t, int64(1), stats.Failed)
	assert.Contains(t, strings.Join(stats.Errors, "\n"), "window", "the failure names the window: %v", stats.Errors)
	assert.Less(t, alloc, uint64(craftedAllocCeiling), "the restore allocated %d MiB for a 10-byte chunk", alloc>>20)
}

// TestDeepVerify_AChunkDeclaringAHugeWindowFailsFast pins #2303 at verify
// --deep, whose chunk decoder was unbounded the same way.
func TestDeepVerify_AChunkDeclaringAHugeWindowFailsFast(t *testing.T) {
	m, key := crafted2303Manifest()
	client := &mockS3Client{chunks: map[string][]byte{key: crafted2303}}
	var res *FilesVerifyResult
	var err error
	alloc := totalAlloc(t, func() {
		res, err = NewDeepVerifier(m, client).VerifyFiles(context.Background())
	})
	require.NoError(t, err)
	t.Logf("verify --deep allocated %d MiB: %+v", alloc>>20, res)
	assert.False(t, res.Passed(), "a chunk that doesn't decode fails verify: %+v", res)
	assert.Contains(t, fmt.Sprintf("%+v", res), "window", "the failure names the window")
	assert.Less(t, alloc, uint64(craftedAllocCeiling), "verify --deep allocated %d MiB for a 10-byte chunk", alloc>>20)
}

// bigChunk2303 is a .tar.zst chunk, as the archiver writes it, of one member
// of size bytes, at level, and the member's SHA-256. The member is random
// lines that repeat at distances up to several MiB, so the encoder uses its
// whole window and the stream is much larger than it.
func bigChunk2303(t *testing.T, level zstd.EncoderLevel, size int) ([]byte, string) {
	t.Helper()
	rng := rand.New(rand.NewChaCha8([32]byte{'c', 'a', 'r', 'g', 'o', 's', 'h', 'i', 'p', '-', '2', '3', '0', '3'}))
	lines := make([]string, 1<<16)
	for i := range lines {
		lines[i] = fmt.Sprintf("cargoship-test 2303 line %d %x\n", i, rng.Uint64())
	}
	var member bytes.Buffer
	for member.Len() < size {
		member.WriteString(lines[rng.IntN(len(lines))])
	}
	data := member.Bytes()[:size]
	var out bytes.Buffer
	enc, err := zstd.NewWriter(&out, zstd.WithEncoderLevel(level))
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "/src/big.txt", Mode: 0o644, Size: int64(size), Typeflag: tar.TypeReg}))
	_, err = tw.Write(data)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	sum := sha256.Sum256(data)
	return out.Bytes(), hex.EncodeToString(sum[:])
}

// TestRestore_ChunksLargerThanTheWindowStillDecode: the bound is on the
// window a frame declares, not on what a chunk decodes to. A chunk the
// encoder writes at each level, three times the bound, restores and
// verifies --deep as before, and so does one of its frames decoded whole
// (decodeZstdFrame, whose DecodeAll output cap is the frame's recorded size).
func TestRestore_ChunksLargerThanTheWindowStillDecode(t *testing.T) {
	const size = 24 << 20
	for _, level := range []zstd.EncoderLevel{zstd.SpeedFastest, zstd.SpeedDefault, zstd.SpeedBetterCompression, zstd.SpeedBestCompression} {
		t.Run(level.String(), func(t *testing.T) {
			chunk, sum := bigChunk2303(t, level, size)
			const key = "uploads/u/shard-0/chunk-0.tar.zst"
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
				ChecksumAlgorithm: ChecksumAlgorithmSHA256,
				Chunks:            []ChunkEntry{{ID: 0, S3Key: key, CompressedSize: int64(len(chunk))}},
				Files:             []FileEntry{{Path: "/src/big.txt", Size: size, S3Key: key, Checksum: sum, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			client := &mockS3Client{chunks: map[string][]byte{key: chunk}}

			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{"/src/big.txt"}, dest)
			require.NoError(t, err)
			require.Equal(t, int64(1), stats.Restored, "errors: %v", stats.Errors)
			got, err := os.ReadFile(filepath.Join(dest, "big.txt"))
			require.NoError(t, err)
			gotSum := sha256.Sum256(got)
			assert.Equal(t, sum, hex.EncodeToString(gotSum[:]))

			res, err := NewDeepVerifier(m, client).VerifyFiles(context.Background())
			require.NoError(t, err)
			assert.True(t, res.Passed(), "%+v", res)

			// The chunk is one frame: a tar header, the member (a whole
			// number of blocks) and the two end-of-archive blocks.
			const tarLen = 512 + size + 1024
			raw, err := decodeZstdFrame(chunk, tarLen)
			require.NoError(t, err, "a frame that decodes to more than the bound decodes whole")
			assert.Len(t, raw, tarLen)
		})
	}
}
