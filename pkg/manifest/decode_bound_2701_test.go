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

	"github.com/scttfrdmn/cargoship/internal/version"
)

// by2701 is the release an entry of the #2701 tests records it was written
// by, so that its decode is bounded (ChunkEntry.WrittenBy).
const by2701 = "0.55.0"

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
			CreatedAt: time.Now(), UploadedAt: time.Now(), WrittenBy: by2701}},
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
	const over = decodeArchiveOverhead
	for _, tc := range []struct {
		name  string
		c     *ChunkEntry
		files chunkFiles
		want  int64
	}{
		{"no entry", nil, chunkFiles{n: 1, bytes: 10}, 0},
		{"no writer (#2716 review, round 2)", &ChunkEntry{UncompressedSize: 1000, FileCount: 3}, chunkFiles{n: 3, bytes: 10}, 0},
		{"no UncompressedSize", &ChunkEntry{WrittenBy: by2701, FileCount: 3}, chunkFiles{n: 3, bytes: 10}, 0},
		{"no file", &ChunkEntry{WrittenBy: by2701, UncompressedSize: 10}, chunkFiles{}, 0},
		{"a size no chunk has", &ChunkEntry{WrittenBy: by2701, UncompressedSize: 1 << 62, FileCount: 1}, chunkFiles{n: 1}, 0},
		{"files whose sizes sum past any chunk", &ChunkEntry{WrittenBy: by2701, UncompressedSize: 10, FileCount: 1}, chunkFiles{n: 1, bytes: -1}, 0},
		{"FileCount", &ChunkEntry{WrittenBy: by2701, UncompressedSize: 1000, FileCount: 3}, chunkFiles{}, 2000 + 3*decodeMemberOverhead + over},
		{"FilePaths, if more", &ChunkEntry{WrittenBy: by2701, UncompressedSize: 1000, FileCount: 1, FilePaths: []string{"a", "b"}}, chunkFiles{},
			2000 + 2*decodeMemberOverhead + over},
		{"the entries naming it, if more", &ChunkEntry{WrittenBy: by2701, UncompressedSize: 1000, FileCount: 1}, chunkFiles{n: 4, bytes: 10},
			2000 + 4*decodeMemberOverhead + over},
		{"its files' bytes, if more", &ChunkEntry{WrittenBy: by2701, UncompressedSize: 1000, FileCount: 1}, chunkFiles{n: 1, bytes: 50000},
			100000 + decodeMemberOverhead + over},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, chunkDecodeBound(tc.c, tc.files).bound)
		})
	}

	cb := chunkDecodeBound(&ChunkEntry{WrittenBy: by2701, S3Key: "k", UncompressedSize: 1, FileCount: 1}, chunkFiles{})
	n, err := io.Copy(io.Discard, decodeBounded(io.LimitReader(zeroReader2701{}, cb.bound), cb))
	require.NoError(t, err, "a stream of exactly the bound is within it")
	assert.Equal(t, cb.bound, n)

	r := decodeBounded(io.LimitReader(zeroReader2701{}, cb.bound+1), cb)
	n, err = io.Copy(io.Discard, r)
	assert.Equal(t, cb.bound, n, "no byte past the bound is handed on")
	require.ErrorIs(t, err, errChunkDecodeBound)
	assert.ErrorIs(t, err, errIntegrity)
	_, err = r.Read(make([]byte, 1))
	assert.ErrorIs(t, err, errChunkDecodeBound, "it keeps failing")
	assert.False(t, errors.Is(err, io.EOF))
}

// TestChunkBounds_TheLooserOfTwoEntriesWithOneKey pins chunkBounds' choice,
// which bounds a chunk two entries record by the one that bounds it least,
// and gives a key no chunk is recorded at no bound.
func TestChunkBounds_TheLooserOfTwoEntriesWithOneKey(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []ChunkEntry
		want   int64
	}{
		{"the larger", []ChunkEntry{{S3Key: "k", WrittenBy: by2701, UncompressedSize: 10, FileCount: 1}, {S3Key: "k", WrittenBy: by2701, UncompressedSize: 20, FileCount: 1}},
			40 + decodeMemberOverhead + decodeArchiveOverhead},
		{"the larger, first", []ChunkEntry{{S3Key: "k", WrittenBy: by2701, UncompressedSize: 20, FileCount: 1}, {S3Key: "k", WrittenBy: by2701, UncompressedSize: 10, FileCount: 1}},
			40 + decodeMemberOverhead + decodeArchiveOverhead},
		{"none", []ChunkEntry{{S3Key: "k", WrittenBy: by2701, UncompressedSize: 10, FileCount: 1}, {S3Key: "k", FileCount: 1}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b chunkBounds
			m := &Manifest{Chunks: tc.chunks}
			assert.Equal(t, tc.want, b.of(m, "k").bound)
			assert.Zero(t, b.of(m, "other").bound)
		})
	}
}

// TestChunkBounds_CountTheFilesEntriesOfTheChunk: the bound counts the entries
// that name a chunk, and the member sizes they record (a split part's
// Length), where its entry records fewer (#2701 review).
func TestChunkBounds_CountTheFilesEntriesOfTheChunk(t *testing.T) {
	m := &Manifest{
		Chunks: []ChunkEntry{{S3Key: "k", WrittenBy: by2701, UncompressedSize: 10, FileCount: 1}, {S3Key: "j", WrittenBy: by2701, UncompressedSize: 10, FileCount: 1}},
		Files: []FileEntry{
			{Path: "/a", S3Key: "k", Size: 1000},
			{Path: "/b", S3Key: "k", Size: 1 << 30, Length: 3000, PartIndex: 1, TotalParts: 2},
			{Path: "/c", S3Key: "j", Size: 5},
			{Path: "/d", Size: 1 << 40}, // names no chunk
		},
	}
	var b chunkBounds
	assert.Equal(t, chunkBound{bound: 8000 + 2*decodeMemberOverhead + decodeArchiveOverhead, files: 2, size: 4000}, b.of(m, "k"))
	assert.Equal(t, chunkBound{bound: 20 + decodeMemberOverhead + decodeArchiveOverhead, files: 1, size: 10}, b.of(m, "j"))
}

// TestRestore_AChunkWhoseFileOutgrewItsScanRestores pins the #2701 review's
// first item. Before #1820 a chunk's UncompressedSize was the sizes the scan
// found, and its files' entries the sizes they were archived at (#910): a log
// scanned at 1 MiB and archived at 50 MiB, as it grew in between, is a 50 MiB
// member of a chunk whose entry records 1 MiB. Bounded by the entry alone,
// its decode was refused, and the restore and verify --deep with it, though
// the bytes and their checksum hold. The bound takes the files' sizes too.
// Such a chunk records no writer, so isn't bounded at all (the #2716 review,
// round 2); this one records one, so the files' sizes are what bound it.
func TestRestore_AChunkWhoseFileOutgrewItsScanRestores(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	grown := framedFile{"logs/app.log", bytes.Repeat([]byte("cargoship-test 2701 review: a log line\n"), (50<<20)/38)}
	obj := plainTarZst(t, []framedFile{grown})
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: key, FileCount: 1, FilePaths: []string{grown.name}, UncompressedSize: 1 << 20,
			CreatedAt: time.Now(), UploadedAt: time.Now(), WrittenBy: by2701}},
		Files: []FileEntry{{Path: grown.name, Size: int64(len(grown.content)), ModTime: time.Now(), S3Key: key,
			Checksum: sha256hex(grown.content)}},
	}
	client := &mockS3Client{chunks: map[string][]byte{key: obj}}

	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{grown.name}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
	assert.Zero(t, stats.Failed)
	got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(grown.name)))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(grown.content, got))

	res, err := NewDeepVerifier(m, client).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.True(t, res.Passed(), "%+v", res.Files)
}

// TestBuilder_AddChunkRecordsTheRelease pins that a chunk an upload writes
// records the release that wrote it (ChunkEntry.WrittenBy), which a restore
// and a deep verify bound its decode by, and that an entry recording one
// keeps it (the #2716 review, round 2).
func TestBuilder_AddChunkRecordsTheRelease(t *testing.T) {
	b, err := NewBuilder("u", "/src", "b", "p", "us-west-2")
	require.NoError(t, err)
	b.AddChunk(ChunkEntry{ID: 0, S3Key: "k0"})
	b.AddChunk(ChunkEntry{ID: 1, S3Key: "k1", WrittenBy: "0.99.0"})
	m := b.Build()
	require.Len(t, m.Chunks, 2)
	assert.Equal(t, version.Version, m.Chunks[0].WrittenBy)
	assert.NotEmpty(t, m.Chunks[0].WrittenBy)
	assert.Equal(t, "0.99.0", m.Chunks[1].WrittenBy)

	data, err := m.ToJSON()
	require.NoError(t, err)
	assert.Contains(t, string(data), `"written_by": "`+version.Version+`"`)
}

// TestRestore_AChunkWrittenBeforeArchivedSizesIsntBounded pins the #2716
// review's second round. Before #910 (v0.42.0), the archiver read a file
// that grew after the scan whole when it read files in parallel, and stored
// it at that size, while the chunk's entry and the file's both recorded the
// scan's. Restore refuses that member, as v0.54.0 did (checkMemberSize), but
// v0.54.0 passed over it to restore the chunk's other files, which hold.
// Bounded by the entries, the decode failed at the grown member, and the
// other files with it. No manifest records which release wrote a chunk
// before written_by, so a chunk entry that doesn't record one isn't bounded.
func TestRestore_AChunkWrittenBeforeArchivedSizesIsntBounded(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	grown := framedFile{"logs/app.log", bytes.Repeat([]byte("cargoship-test 2716 review: a log line\n"), (50<<20)/38)}
	intact := framedFile{"data/b.txt", []byte("cargoship-test 2716 review: a file that holds\n")}
	obj := plainTarZst(t, []framedFile{grown, intact})
	const scanned = 1 << 20
	m := &Manifest{Version: "2.0", Bucket: "b", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: key, FileCount: 2, FilePaths: []string{grown.name, intact.name},
			UncompressedSize: scanned + int64(len(intact.content)), CreatedAt: time.Now(), UploadedAt: time.Now()}},
		Files: []FileEntry{
			{Path: grown.name, Size: scanned, ModTime: time.Now(), S3Key: key, Checksum: sha256hex(grown.content)},
			{Path: intact.name, Size: int64(len(intact.content)), ModTime: time.Now(), S3Key: key,
				Checksum: sha256hex(intact.content)},
		},
	}
	client := &mockS3Client{chunks: map[string][]byte{key: obj}}

	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{intact.name}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
	assert.Zero(t, stats.Failed)
	got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(intact.name)))
	require.NoError(t, err)
	assert.Equal(t, intact.content, got)

	// verify --deep reports the grown member, as v0.54.0 did, and the file
	// that holds as verified.
	res, err := NewDeepVerifier(m, client).VerifyFiles(context.Background())
	require.NoError(t, err)
	status := map[string]ChunkVerifyStatus{}
	for _, f := range res.Files {
		status[f.Path] = f.Status
	}
	assert.Equal(t, ChunkVerifyMismatch, status[grown.name], "%+v", res.Files)
	assert.Equal(t, ChunkVerifyOK, status[intact.name], "%+v", res.Files)
}
