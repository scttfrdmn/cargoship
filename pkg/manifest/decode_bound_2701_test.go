package manifest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bombFile2701 is the file the #2701 chunks hold after their junk member.
var bombFile2701 = framedFile{"data/a.txt", []byte("cargoship-test 2701: the file asked for\n")}

// rleZeros2701 is a zstd frame, as no encoder writes one, that decodes to n
// zero bytes, n a multiple of 128 KiB, in RLE blocks of 128 KiB: 4 bytes a
// block, about 32,000:1. Its window is 128 KiB (descriptor 0x38) and it
// records no content size.
func rleZeros2701(n int64) []byte {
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

// tarAfterJunk2701 is a tar archive's bytes: a member junk.bin of junk zero
// bytes, junk a multiple of 512, then the members of files, then its end. The
// junk member's bytes aren't in it: head is its header, and tail what follows
// its bytes.
func tarAfterJunk2701(t *testing.T, junk int64, files ...framedFile) (head, tail []byte) {
	t.Helper()
	var h bytes.Buffer
	require.NoError(t, tar.NewWriter(&h).WriteHeader(&tar.Header{Name: "junk.bin", Mode: 0o644, Size: junk,
		Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}))
	require.Equal(t, 512, h.Len())
	var rest bytes.Buffer
	tw := tar.NewWriter(&rest)
	for _, f := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.content)),
			Typeflag: tar.TypeReg}))
		_, err := tw.Write(f.content)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return h.Bytes(), rest.Bytes()
}

// zstdOf2701 is a zstd frame of b, as an encoder writes it.
func zstdOf2701(t *testing.T, b []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	defer func() { _ = enc.Close() }()
	return enc.EncodeAll(b, nil)
}

// bombChunk2701 is a chunk object, compressed as its key's extension says, of
// a tar of a junk member of junk zero bytes and then bombFile2701. A .tar.zst
// one is three frames, the junk's bytes RLE blocks (rleZeros2701), so it is a
// few bytes a MiB of junk.
func bombChunk2701(t *testing.T, key string, junk int64) []byte {
	t.Helper()
	head, tail := tarAfterJunk2701(t, junk, bombFile2701)
	switch {
	case strings.HasSuffix(key, ".tar.zst"):
		return slices.Concat(zstdOf2701(t, head), rleZeros2701(junk), zstdOf2701(t, tail))
	case strings.HasSuffix(key, ".tar.gz"):
		var out bytes.Buffer
		gz, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
		require.NoError(t, err)
		_, err = gz.Write(head)
		require.NoError(t, err)
		_, err = io.CopyN(gz, zeroReader2701{}, junk)
		require.NoError(t, err)
		_, err = gz.Write(tail)
		require.NoError(t, err)
		require.NoError(t, gz.Close())
		return out.Bytes()
	default:
		return slices.Concat(head, make([]byte, junk), tail)
	}
}

// zeroReader2701 reads zero bytes without end.
type zeroReader2701 struct{}

func (zeroReader2701) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// bombManifest2701 is an upload of bombFile2701, with its checksum, in the one
// chunk at key, whose entry records size file bytes in one file.
func bombManifest2701(key string, size int64) *Manifest {
	f := bombFile2701
	return &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: key, FileCount: 1, FilePaths: []string{f.name}, UncompressedSize: size,
			CreatedAt: time.Now(), UploadedAt: time.Now()}},
		Files: []FileEntry{{Path: f.name, Size: int64(len(f.content)), ModTime: time.Now(), ChunkID: 0, S3Key: key,
			Checksum: sha256hex(f.content)}},
	}
}

// TestRestore_AChunkDecodingToMoreThanItsEntryRecordsFails pins #2701 at the
// restore. A chunk's stream is decoded to its end, the members no file asks
// for included, before the chunk's checksum is known, and nothing bounded
// it: a chunk of 128 KiB of zstd RLE blocks ahead of the file asked for
// decoded to 4 GiB, and the restore restored the file. The decode is bounded
// now by what the chunk's entry records it holds, so the restore fails the
// chunk, saying so, once its stream passes that, and writes nothing.
func TestRestore_AChunkDecodingToMoreThanItsEntryRecordsFails(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0"
	size := int64(len(bombFile2701.content))
	for _, tc := range []struct {
		name, key string
		junk      int64
	}{
		{"zstd, 4 GiB of RLE blocks", key + ".tar.zst", 4 << 30},
		{"gzip", key + ".tar.gz", 32 << 20},
		{"a plain tar", key + ".tar", 32 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := bombChunk2701(t, tc.key, tc.junk)
			t.Logf("a %d-byte chunk holding %d MiB of junk", len(obj), tc.junk>>20)
			client := &mockS3Client{chunks: map[string][]byte{tc.key: obj}}
			dest := t.TempDir()
			start := time.Now()
			stats, err := NewSelectiveExtractor(bombManifest2701(tc.key, size), client, 0).
				BatchRestore(restoreCtx(t), []string{bombFile2701.name}, dest)
			t.Logf("the restore took %v: %v", time.Since(start), stats.Errors)
			require.NoError(t, err)
			assert.Equal(t, int64(0), stats.Restored)
			assert.Equal(t, int64(1), stats.Failed)
			msg := strings.Join(stats.Errors, "\n")
			assert.Contains(t, msg, `tar read of chunk "`+tc.key+`": the chunk decodes to more than its manifest entry allows`)
			bound := 2*size + decodeMemberOverhead + decodeArchiveOverhead
			assert.Contains(t, msg, fmt.Sprintf("more than %d bytes, the most its entry allows for 1 file(s) of %d bytes", bound, size))
			assert.Contains(t, msg, "(#2701)")
			assert.NoFileExists(t, filepath.Join(dest, filepath.FromSlash(bombFile2701.name)))
		})
	}
}

// TestRestore_AChunkItsEntryDoesntBoundStillRestores pins #2701's limits: a
// chunk whose entry records no UncompressedSize, or no file, as a legacy one
// may, has no bound, and with --no-verify the restore restores the stored
// bytes as they are, the chunk's whole stream decoded.
func TestRestore_AChunkItsEntryDoesntBoundStillRestores(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.gz"
	size := int64(len(bombFile2701.content))
	obj := bombChunk2701(t, key, 32<<20)
	for _, tc := range []struct {
		name   string
		edit   func(m *Manifest)
		verify bool
	}{
		{"no UncompressedSize", func(m *Manifest) { m.Chunks[0].UncompressedSize = 0 }, true},
		{"no file", func(m *Manifest) { m.Chunks[0].FileCount, m.Chunks[0].FilePaths = 0, nil }, true},
		{"--no-verify", func(*Manifest) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := bombManifest2701(key, size)
			tc.edit(m)
			client := &mockS3Client{chunks: map[string][]byte{key: obj}}
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).SetVerify(tc.verify).
				BatchRestore(restoreCtx(t), []string{bombFile2701.name}, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
			assert.Equal(t, int64(0), stats.Failed)
			got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(bombFile2701.name)))
			require.NoError(t, err)
			assert.Equal(t, bombFile2701.content, got)
		})
	}
}

// TestDeepVerify_AChunkDecodingToMoreThanItsEntryRecordsFails pins #2701 at
// verify --deep, which decoded the same chunk to its end, and hashed its 4
// GiB junk member, then passed it.
func TestDeepVerify_AChunkDecodingToMoreThanItsEntryRecordsFails(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	size := int64(len(bombFile2701.content))
	client := &mockS3Client{chunks: map[string][]byte{key: bombChunk2701(t, key, 4<<30)}}
	start := time.Now()
	res, err := NewDeepVerifier(bombManifest2701(key, size), client).VerifyFiles(context.Background())
	t.Logf("verify --deep took %v", time.Since(start))
	require.NoError(t, err)
	assert.False(t, res.Passed(), "%+v", res)
	assert.Equal(t, 1, res.Mismatched, "%+v", res)
	out := fmt.Sprintf("%+v", res)
	assert.Contains(t, out, "the chunk decodes to more than its manifest entry allows")
	assert.Contains(t, out, "(#2701)")
}

// TestDeepVerify_AChunkItsEntryDoesntBoundStillPasses is #2701's limit at
// verify --deep: an entry with no UncompressedSize gives no bound.
func TestDeepVerify_AChunkItsEntryDoesntBoundStillPasses(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.gz"
	m := bombManifest2701(key, 0)
	client := &mockS3Client{chunks: map[string][]byte{key: bombChunk2701(t, key, 32<<20)}}
	res, err := NewDeepVerifier(m, client).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.True(t, res.Passed(), "%+v", res)
}

// TestChunkDecodeBound pins the bound #2701 holds a chunk's decode to, and
// that a stream of exactly the bound is within it.
func TestChunkDecodeBound(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    *ChunkEntry
		want int64
	}{
		{"no entry", nil, 0},
		{"no UncompressedSize", &ChunkEntry{FileCount: 3}, 0},
		{"no file", &ChunkEntry{UncompressedSize: 10}, 0},
		{"a size no chunk has", &ChunkEntry{UncompressedSize: 1 << 62, FileCount: 1}, 0},
		{"FileCount", &ChunkEntry{UncompressedSize: 1000, FileCount: 3}, 2000 + 3*decodeMemberOverhead + decodeArchiveOverhead},
		{"FilePaths, if more", &ChunkEntry{UncompressedSize: 1000, FileCount: 1, FilePaths: []string{"a", "b"}},
			2000 + 2*decodeMemberOverhead + decodeArchiveOverhead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, chunkDecodeBound(tc.c))
		})
	}

	c := &ChunkEntry{S3Key: "k", UncompressedSize: 1, FileCount: 1}
	bound := chunkDecodeBound(c)
	n, err := io.Copy(io.Discard, decodeBounded(io.LimitReader(zeroReader2701{}, bound), c))
	require.NoError(t, err, "a stream of exactly the bound is within it")
	assert.Equal(t, bound, n)

	r := decodeBounded(io.LimitReader(zeroReader2701{}, bound+1), c)
	n, err = io.Copy(io.Discard, r)
	assert.Equal(t, bound, n, "no byte past the bound is handed on")
	require.ErrorIs(t, err, errChunkDecodeBound)
	assert.ErrorIs(t, err, errIntegrity)
	_, err = r.Read(make([]byte, 1))
	assert.ErrorIs(t, err, errChunkDecodeBound, "it keeps failing")
	assert.False(t, errors.Is(err, io.EOF))
}

// TestChunkAt_TheLooserOfTwoEntriesWithOneKey pins chunkAt's choice, which
// bounds a chunk two entries record by the one that bounds it least.
func TestChunkAt_TheLooserOfTwoEntriesWithOneKey(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []ChunkEntry
		want   int64
	}{
		{"the larger", []ChunkEntry{{S3Key: "k", UncompressedSize: 10, FileCount: 1}, {S3Key: "k", UncompressedSize: 20, FileCount: 1}},
			40 + decodeMemberOverhead + decodeArchiveOverhead},
		{"the larger, first", []ChunkEntry{{S3Key: "k", UncompressedSize: 20, FileCount: 1}, {S3Key: "k", UncompressedSize: 10, FileCount: 1}},
			40 + decodeMemberOverhead + decodeArchiveOverhead},
		{"none", []ChunkEntry{{S3Key: "k", UncompressedSize: 10, FileCount: 1}, {S3Key: "k", FileCount: 1}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := NewSelectiveExtractor(&Manifest{Chunks: tc.chunks}, &mockS3Client{}, 0)
			assert.Equal(t, tc.want, chunkDecodeBound(se.chunkAt("k")))
			assert.Nil(t, se.chunkAt("other"))
		})
	}
}
