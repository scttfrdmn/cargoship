package manifest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// badSpanArchive is a two-frame chunk of two files with no checksum of their
// own (the #548 default), and the frame index the archiver wrote for it. The
// second frame holds the tar trailer after b.txt, so a span shifted by 512
// bytes still covers the file and the random-access path still picks it.
func badSpanArchive(t *testing.T) (*Manifest, []byte, []framedFile) {
	t.Helper()
	files := []framedFile{
		{"data/a.txt", bytes.Repeat([]byte("a"), 20000)},
		{"data/b.txt", bytes.Repeat([]byte("b"), 10000)},
	}
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	chunk, frames, offsets := buildStdlibFramedChunk(t, files, 16*1024)
	require.Len(t, frames, 2, "the test needs one file per frame")
	m := framedManifest(key, files, frames, offsets)
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.Chunks[0].CompressedSize = int64(len(chunk))
	return m, chunk, files
}

// TestDeepVerify_FrameUncompressedSpans pins #1427: verify --deep checked a
// frame's compressed tiling, magic and checksum, never its uncompressed offset
// and size, which the random-access restore slices by. A frame index whose
// second frame starts 512 bytes early passed, and restore then wrote the wrong
// bytes. Each frame is now decoded and must give exactly its recorded size,
// and the uncompressed spans must tile the tar stream from 0.
func TestDeepVerify_FrameUncompressedSpans(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(f []FrameEntry)
		want   string
	}{
		{"second frame starts early", func(f []FrameEntry) { f[1].UncompressedOffset -= 512 }, "uncompressed offset"},
		{"second frame starts late", func(f []FrameEntry) { f[1].UncompressedOffset += 512 }, "uncompressed offset"},
		{"first frame short, spans still tile", func(f []FrameEntry) {
			f[0].UncompressedSize -= 512
			f[1].UncompressedOffset -= 512
			f[1].UncompressedSize += 512
		}, "decodes to"},
		{"first frame does not start at 0", func(f []FrameEntry) {
			f[0].UncompressedOffset += 512
			f[1].UncompressedOffset += 512
		}, "uncompressed offset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, chunk, _ := badSpanArchive(t)
			tc.mutate(m.Chunks[0].Frames)
			res, err := NewDeepVerifier(m, &rangeDownloader{object: chunk, honorRange: true}).VerifyChunks(context.Background())
			require.NoError(t, err)
			require.Len(t, res.Chunks, 1)
			assert.False(t, res.Passed(), "a frame index with wrong uncompressed spans passed: %+v", res.Chunks[0])
			assert.Equal(t, ChunkVerifyMismatch, res.Chunks[0].Status)
			assert.Contains(t, res.Chunks[0].Err, tc.want)
		})
	}

	// The index the archiver wrote passes, and a chunk whose frames record no
	// checksum is still STRUCTURE ONLY (#1334), its spans checked.
	m, chunk, _ := badSpanArchive(t)
	res, err := NewDeepVerifier(m, &rangeDownloader{object: chunk, honorRange: true}).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.True(t, res.Passed(), "%+v", res.Chunks)
	assert.Equal(t, ChunkVerifyOK, res.Chunks[0].Status)
	for i := range m.Chunks[0].Frames {
		m.Chunks[0].Frames[i].Checksum = ""
	}
	res, err = NewDeepVerifier(m, &rangeDownloader{object: chunk, honorRange: true}).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ChunkVerifyStructureOnly, res.Chunks[0].Status, "%+v", res.Chunks[0])
	m.Chunks[0].Frames[1].UncompressedOffset -= 512
	res, err = NewDeepVerifier(m, &rangeDownloader{object: chunk, honorRange: true}).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ChunkVerifyMismatch, res.Chunks[0].Status, "a structure-only chunk's spans are part of its structure")
}

// TestBatchRestore_FrameWithWrongUncompressedOffset pins the restore half of
// #1427: the random-access path sliced a frame at ArchiveOffset minus the
// frame's recorded uncompressed offset, and checked the tar header before the
// slice only when it parsed. With the offset 512 bytes off, the header didn't
// parse, the slice was the wrong bytes, and a file with no checksum of its own
// restored them: Restored=1, Failed=0. The member's header must now parse and
// name the entry, with its size; otherwise the file is restored from the whole
// chunk, which finds it by name.
func TestBatchRestore_FrameWithWrongUncompressedOffset(t *testing.T) {
	for _, shift := range []int64{-512, 512} {
		m, chunk, files := badSpanArchive(t)
		m.Chunks[0].Frames[1].UncompressedOffset += shift
		want := files[1]
		require.NotNil(t, findFrame(m.Chunks[0].Frames, m.Files[1].ArchiveOffset, m.Files[1].Size),
			"the frame path must still pick a frame for the file")

		dest := t.TempDir()
		stats, err := NewSelectiveExtractor(m, &rangeDownloader{object: chunk, honorRange: true}, 0).
			BatchRestore(context.Background(), []string{want.name}, dest)
		require.NoError(t, err)
		got, rerr := os.ReadFile(filepath.Join(dest, filepath.FromSlash(want.name)))
		if stats.Restored == 1 {
			require.NoError(t, rerr)
			assert.True(t, bytes.Equal(want.content, got), "shift %d: restore wrote the wrong bytes: %d bytes, %q...",
				shift, len(got), got[:min(len(got), 16)])
		} else {
			assert.True(t, os.IsNotExist(rerr), "shift %d: a failed restore left a file", shift)
		}
		assert.Equal(t, int64(1), stats.Restored, "shift %d: the whole chunk holds the file intact: %v", shift, stats.Errors)
	}
}

// TestBatchRestore_FrameHeaderNamesAnotherFile pins the name half of #1427:
// a frame offset that is off by exactly one member puts a valid header before
// the slice, the previous file's, of the same size. Its size agreed, so the
// previous file's bytes were written under this file's name.
func TestBatchRestore_FrameHeaderNamesAnotherFile(t *testing.T) {
	files := []framedFile{
		{"data/a.txt", bytes.Repeat([]byte("a"), 20000)},
		{"data/x.txt", bytes.Repeat([]byte("x"), 1000)},
		{"data/y.txt", bytes.Repeat([]byte("y"), 1000)},
	}
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	chunk, frames, offsets := buildStdlibFramedChunk(t, files, 16*1024)
	require.Len(t, frames, 2, "a.txt in one frame, x.txt and y.txt in the next")
	m := framedManifest(key, files, frames, offsets)
	member := offsets["data/y.txt"] - offsets["data/x.txt"] // header, data and padding
	m.Chunks[0].Frames[1].UncompressedOffset += member
	require.NotNil(t, findFrame(m.Chunks[0].Frames, offsets["data/y.txt"], 1000))

	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, &rangeDownloader{object: chunk, honorRange: true}, 0).
		BatchRestore(context.Background(), []string{"data/y.txt"}, dest)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
	got, err := os.ReadFile(filepath.Join(dest, "data", "y.txt"))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(files[2].content, got), "restore wrote %q... as data/y.txt", got[:min(len(got), 16)])
}
