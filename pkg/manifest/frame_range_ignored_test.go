package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawFramedChunk is a two-frame .tar.zst chunk, one file per frame, of
// incompressible content with zstd's own content checksum off, so a flipped
// byte still decodes and only the frame checksum (#439) can catch it. The
// files record no checksum of their own (the #548 default).
func rawFramedChunk(t *testing.T) (*Manifest, []byte, []framedFile) {
	t.Helper()
	rng := rand.New(rand.NewSource(1429))
	files := []framedFile{{"data/a.bin", make([]byte, 20000)}, {"data/b.bin", make([]byte, 20000)}}
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	offsets := map[string]int64{}
	var cut int64
	for i, f := range files {
		_, _ = rng.Read(f.content)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.content)), Typeflag: tar.TypeReg}))
		offsets[f.name] = int64(tarBuf.Len())
		_, err := tw.Write(f.content)
		require.NoError(t, err)
		require.NoError(t, tw.Flush())
		if i == 0 {
			cut = int64(tarBuf.Len())
		}
	}
	require.NoError(t, tw.Close())
	stream := tarBuf.Bytes()

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderCRC(false), zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	f1 := enc.EncodeAll(stream[:cut], nil)
	f2 := enc.EncodeAll(stream[cut:], nil)
	chunk := append(append([]byte{}, f1...), f2...)
	frames := []FrameEntry{
		{CompressedOffset: 0, CompressedSize: int64(len(f1)), UncompressedOffset: 0, UncompressedSize: cut, Checksum: sha256hex(f1)},
		{CompressedOffset: int64(len(f1)), CompressedSize: int64(len(f2)), UncompressedOffset: cut,
			UncompressedSize: int64(len(stream)) - cut, Checksum: sha256hex(f2)},
	}
	m := framedManifest("backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst", files, frames, offsets)
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.Chunks[0].CompressedSize = int64(len(chunk))
	require.NotNil(t, findFrame(frames, offsets["data/b.bin"], 20000), "b.bin must lie in one frame")
	return m, chunk, files
}

// TestBatchRestore_RangeIgnoredStillChecksTheFrame pins #1429: the random-access
// restore verified a frame's checksum only when the response was partial. An
// endpoint that ignores Range returns the whole object, so the check was
// skipped, the whole object was decoded, and a tampered frame restored. The
// frame is now cut out of the whole object, checked, and decoded alone.
func TestBatchRestore_RangeIgnoredStillChecksTheFrame(t *testing.T) {
	m, chunk, files := rawFramedChunk(t)
	want := files[1]
	fr := m.Chunks[0].Frames[1]

	tampered := append([]byte(nil), chunk...)
	i := bytes.Index(tampered[fr.CompressedOffset:], want.content[100:132])
	require.Positive(t, i, "the frame must store b.bin raw")
	tampered[fr.CompressedOffset+int64(i)] ^= 0x01

	for _, honor := range []bool{true, false} {
		dest := t.TempDir()
		stats, err := NewSelectiveExtractor(m, &rangeDownloader{object: tampered, honorRange: honor}, 0).
			BatchRestore(context.Background(), []string{want.name}, dest)
		require.NoError(t, err)
		assert.Zero(t, stats.Restored, "honorRange=%v: a tampered frame was restored", honor)
		assert.True(t, hasReason(stats, "frame checksum mismatch"), "honorRange=%v: reasons %v", honor, stats.Errors)
		entries, rerr := os.ReadDir(dest)
		require.NoError(t, rerr)
		assert.Empty(t, entries, "honorRange=%v: nothing may be written", honor)
	}

	// Only the file's frame is decoded: another frame that doesn't decode is
	// not read.
	broken := append([]byte(nil), chunk...)
	copy(broken[0:4], "junk")
	for _, honor := range []bool{true, false} {
		dest := t.TempDir()
		stats, err := NewSelectiveExtractor(m, &rangeDownloader{object: broken, honorRange: honor}, 0).
			BatchRestore(context.Background(), []string{want.name}, dest)
		require.NoError(t, err)
		require.Equal(t, int64(1), stats.Restored, "honorRange=%v: %v", honor, stats.Errors)
		got, err := os.ReadFile(filepath.Join(dest, "data", "b.bin"))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want.content, got), "honorRange=%v: wrong bytes", honor)
	}
}

// TestFrameBytes covers cutting a frame out of a GET's body (#1429).
func TestFrameBytes(t *testing.T) {
	object := []byte("0123456789")
	for _, tc := range []struct {
		name    string
		body    []byte
		partial bool
		fr      FrameEntry
		want    string
	}{
		{"whole object", object, false, FrameEntry{CompressedOffset: 3, CompressedSize: 4}, "3456"},
		{"honored range", []byte("3456"), true, FrameEntry{CompressedOffset: 3, CompressedSize: 4}, "3456"},
		{"frame past the end", object, false, FrameEntry{CompressedOffset: 8, CompressedSize: 4}, ""},
		{"negative offset", object, false, FrameEntry{CompressedOffset: -1, CompressedSize: 4}, ""},
		{"empty frame", object, false, FrameEntry{CompressedOffset: 3}, ""},
		{"partial answer of another length", []byte("34567"), true, FrameEntry{CompressedOffset: 3, CompressedSize: 4}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := frameBytes(tc.body, tc.partial, &tc.fr)
			if tc.want == "" {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
		})
	}
}
