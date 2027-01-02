package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestExecuteRebalancing_AChunkDecodingToMoreThanItsEntryRecordsFails pins
// #2725 at balance. Balance reads each source chunk of the files it moves,
// every member decoded to the archive's end, and nothing bounded that decode
// as restore's is (#2701): a chunk of 128 KiB of zstd RLE blocks ahead of
// the file moved decoded to 4 GiB, and the balance moved the file. The decode
// is bounded now as restore's is, so the balance fails, saying why, before
// it writes anything. A chunk whose entry records no writer, as none before
// v0.55.0 does, isn't bounded, as before.
func TestExecuteRebalancing_AChunkDecodingToMoreThanItsEntryRecordsFails(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	const body = "cargoship-test 2725: the file balance moves\n"
	for _, tc := range []struct {
		name, by string
		junk     int64
		fails    bool
	}{
		{"its entry records its writer, 4 GiB of RLE blocks", "0.55.0", 4 << 30, true},
		{"its entry records its writer, and the chunk is within its bound", "0.55.0", 0, false},
		{"its entry records no writer", "", 32 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sum := sha256.Sum256([]byte(body))
			m := &manifest.Manifest{
				Version: manifest.ManifestVersion, UploadID: "u", Bucket: "b", Prefix: "p", ShardCount: 2,
				CompressionType: "zstd", ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256,
				Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
				Chunks: []manifest.ChunkEntry{{ID: 0, ShardID: 0, S3Key: key, FileCount: 1, FilePaths: []string{"a.txt"},
					UncompressedSize: int64(len(body)), WrittenBy: tc.by}},
				Files: []manifest.FileEntry{{Path: "a.txt", Size: int64(len(body)), S3Key: key,
					Checksum: hex.EncodeToString(sum[:]), ObjectETag: "e", Mode: new(uint32(0o644))}},
				TotalChunks: 1, TotalFiles: 1,
			}
			store := &chunkStore{objects: map[string][]byte{"p/" + key: junkThenFile2725(t, tc.junk, "a.txt", body)},
				put: map[string][]byte{}}
			config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "u",
				CompressionType: "zstd"}

			start := time.Now()
			err := executeRebalancing(context.Background(), m, movesOf(m), &RebalanceResult{}, config, "")
			t.Logf("the balance took %v", time.Since(start))
			if !tc.fails {
				require.NoError(t, err)
				require.Len(t, store.put, 1, "a.txt moved to a new chunk")
				return
			}
			require.Error(t, err)
			assert.True(t, errors.Is(err, manifest.ErrChunkDecodeBound), "%v", err)
			assert.Contains(t, err.Error(), "failed to extract files from chunk p/"+key)
			assert.Contains(t, err.Error(), "the most its entry allows for 1 file(s)")
			assert.Contains(t, err.Error(), "(#2701)")
			assert.Empty(t, store.put, "the balance wrote nothing")
		})
	}
}

// TestExecuteRebalancing_ANewChunkRecordsTheReleaseThatWroteIt pins #2725's
// second half: balance built each new chunk's entry itself, not through
// Builder.AddChunk, so it recorded no writer (WrittenBy), and a moved file's
// chunk was never bounded, at restore, verify --deep or a later balance
// (#2701). Its entry records this release now, and the sizes balance wrote,
// so its decode is bounded, and the chunk balance wrote is within it.
func TestExecuteRebalancing_ANewChunkRecordsTheReleaseThatWroteIt(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar"
	files := map[string]string{"a.txt": "cargoship-test 2725 a\n", "b.txt": "cargoship-test 2725 b, a little longer\n"}
	m := &manifest.Manifest{
		Version: manifest.ManifestVersion, UploadID: "u", Bucket: "b", Prefix: "p", ShardCount: 2,
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{{ID: 0, ShardID: 0, S3Key: key, FileCount: 2, FilePaths: []string{"a.txt", "b.txt"},
			UncompressedSize: int64(len(files["a.txt"]) + len(files["b.txt"])), WrittenBy: "0.55.0"}},
		Files: []manifest.FileEntry{{Path: "a.txt", Size: int64(len(files["a.txt"])), S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "b.txt", Size: int64(len(files["b.txt"])), S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}},
		TotalChunks: 1, TotalFiles: 2,
	}
	store := &chunkStore{objects: map[string][]byte{"p/" + key: tarOf(t, files)}, put: map[string][]byte{}}
	config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "u", CompressionType: "none"}
	require.NoError(t, executeRebalancing(context.Background(), m, movesOf(m), &RebalanceResult{}, config, ""))

	var written []manifest.ChunkEntry
	for _, c := range m.Chunks {
		if manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, c.S3Key) {
			written = append(written, c)
		}
	}
	require.Len(t, written, 1, "%+v", m.Chunks)
	c := written[0]
	assert.Equal(t, version.Version, c.WrittenBy, "the chunk balance wrote records the release that wrote it")
	assert.Equal(t, int64(len(files["a.txt"])+len(files["b.txt"])), c.UncompressedSize)

	bounds := manifest.NewChunkDecodeBounds(m)
	body := store.put["p/"+c.S3Key]
	require.NotEmpty(t, body)
	_, err := io.Copy(io.Discard, bounds.Of(c.S3Key).Reader(bytes.NewReader(body)))
	require.NoError(t, err, "the chunk balance wrote is within its bound")
	_, err = io.Copy(io.Discard, bounds.Of(c.S3Key).Reader(io.LimitReader(zeros2725{}, 64<<20)))
	assert.True(t, errors.Is(err, manifest.ErrChunkDecodeBound), "its decode is bounded: %v", err)
}

// zeros2725 reads zero bytes without end.
type zeros2725 struct{}

func (zeros2725) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// junkThenFile2725 is a .tar.zst chunk of a member junk.bin of junk zero
// bytes, junk a multiple of 128 KiB, its bytes zstd RLE blocks
// (rleZeros2725), then a member name of body.
func junkThenFile2725(t *testing.T, junk int64, name, body string) []byte {
	t.Helper()
	var head bytes.Buffer
	require.NoError(t, tar.NewWriter(&head).WriteHeader(&tar.Header{Name: "junk.bin", Mode: 0o644, Size: junk,
		Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}))
	var tail bytes.Buffer
	tw := tar.NewWriter(&tail)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)),
		Typeflag: tar.TypeReg}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	defer func() { _ = enc.Close() }()
	if junk == 0 {
		return enc.EncodeAll(slices.Concat(head.Bytes(), tail.Bytes()), nil)
	}
	return slices.Concat(enc.EncodeAll(head.Bytes(), nil), rleZeros2725(junk), enc.EncodeAll(tail.Bytes(), nil))
}

// rleZeros2725 is a zstd frame, as no encoder writes one, that decodes to n
// zero bytes, n a multiple of 128 KiB, in RLE blocks of 128 KiB: 4 bytes a
// block, about 32,000:1. Its window is 128 KiB (descriptor 0x38) and it
// records no content size. It is pkg/manifest's rleZeros2701.
func rleZeros2725(n int64) []byte {
	const block = 128 << 10
	blocks := n / block
	out := make([]byte, 0, 6+4*blocks)
	out = append(out, 0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x38)
	for i := int64(0); i < blocks; i++ {
		h := uint32(block<<3 | 1<<1) // Block_Size, Block_Type RLE
		if i == blocks-1 {
			h |= 1 // Last_Block
		}
		out = append(out, byte(h), byte(h>>8), byte(h>>16), 0x00)
	}
	return out
}
