package manifest

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestore_AChunkThatDoesntDecodeIsNamed pins #2366 item 4: a restore of
// a chunk that fails to decode said only why, as in "tar read: window size
// exceeded", and not which chunk, so nothing said which object to check or
// put back. Each such failure names the chunk's key now: a chunk that isn't
// what its extension says, one whose zstd frame declares too large a window
// (#2303), and one whose member is cut short.
func TestRestore_AChunkThatDoesntDecodeIsNamed(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0"
	for _, tc := range []struct {
		name, key string
		body      []byte
		want      string
	}{
		{"a zstd frame declaring a huge window", key + ".tar.zst", crafted2303, `tar read of chunk "` + key + `.tar.zst": `},
		{"a plain tar that isn't one", key + ".tar", bytes.Repeat([]byte{0xff}, 1024), `tar read of chunk "` + key + `.tar": `},
		{"a gzip chunk that isn't one", key + ".tar.gz", []byte("cargoship-test 2366: not gzip"), `gzip reader for chunk "` + key + `.tar.gz": `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
				Chunks: []ChunkEntry{{ID: 0, S3Key: tc.key}},
				Files:  []FileEntry{{Path: "/src/a.txt", Size: 1, S3Key: tc.key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			client := &mockS3Client{chunks: map[string][]byte{tc.key: tc.body}}
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{"/src/a.txt"}, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Failed)
			assert.Contains(t, strings.Join(stats.Errors, "\n"), tc.want)
		})
	}

	t.Run("a member cut short", func(t *testing.T) {
		filePath := "/abs/src/big.bin"
		content := bytes.Repeat([]byte("cargoship"), 4096)
		chunk := makeTruncatedTarZst(t, filePath, content, 20000)
		client := &mockS3Client{chunks: map[string][]byte{"p/chunk-0.tar.zst": chunk}}
		m := &Manifest{Version: ManifestVersion, Bucket: "b", Prefix: "p", CompressionType: "zstd", TotalChunks: 1, TotalFiles: 1,
			Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0.tar.zst", FileCount: 1, FilePaths: []string{filePath}}},
			Files:  []FileEntry{{Path: filePath, Size: int64(len(content)), S3Key: "chunk-0.tar.zst"}}}
		dest := t.TempDir()
		stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{filePath}, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Failed)
		assert.Contains(t, strings.Join(stats.Errors, "\n"), `but the stored chunk "`)
		assert.Contains(t, strings.Join(stats.Errors, "\n"), `chunk-0.tar.zst" ended after 20000`)
		_, rerr := os.ReadFile(filepath.Join(dest, filePath))
		assert.Error(t, rerr, "nothing short is left")
	})
}

// TestRestore_AChunkThatDoesntCheckOutIsNamed pins the #2411 review's items
// 3 and 4: a frame that failed to decode, and a file whose stored bytes or
// size didn't match the manifest, named only the file, not the chunk they
// were read from. Each names the chunk's key now, quoted, as its GET does.
func TestRestore_AChunkThatDoesntCheckOutIsNamed(t *testing.T) {
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	a := framedFile{"data/a.txt", bytes.Repeat([]byte("cargoship-test 2411 a|"), 400)}
	framed := func(t *testing.T, edit func(m *Manifest)) (*Manifest, *rangeDownloader) {
		t.Helper()
		obj, frames, offsets := buildStdlibFramedChunk(t, []framedFile{a}, 64*1024)
		m := framedManifest(key, []framedFile{a}, frames, offsets)
		m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
		m.Chunks[0].CompressedSize = int64(len(obj))
		m.Files[0].Checksum = sha256hex(a.content)
		edit(m)
		return m, &rangeDownloader{object: obj, honorRange: true}
	}
	whole := func(t *testing.T, edit func(m *Manifest)) (*Manifest, *rangeDownloader) {
		t.Helper()
		obj := plainTarZst(t, []framedFile{a})
		m := framedManifest(key, []framedFile{a}, nil, nil)
		m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
		m.Files[0].Checksum = sha256hex(a.content)
		edit(m)
		return m, &rangeDownloader{object: obj, honorRange: true}
	}
	wrongSum := sha256hex([]byte("cargoship-test 2411 another file"))
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, edit func(m *Manifest)) (*Manifest, *rangeDownloader)
		edit  func(m *Manifest)
		want  string
	}{
		{"a frame that decodes to another size", framed, func(m *Manifest) { m.Chunks[0].Frames[0].UncompressedSize++ },
			`data/a.txt: frame of chunk "` + key + `": decode zstd frame: `},
		{"a frame whose checksum differs", framed, func(m *Manifest) { m.Chunks[0].Frames[0].Checksum = wrongSum },
			`data/a.txt: frame checksum mismatch in "` + key + `"`},
		{"a framed file whose checksum differs", framed, func(m *Manifest) { m.Files[0].Checksum = wrongSum },
			`checksum mismatch for data/a.txt in chunk "` + key + `": `},
		{"a member whose checksum differs", whole, func(m *Manifest) { m.Files[0].Checksum = wrongSum },
			`checksum mismatch for data/a.txt in chunk "` + key + `": `},
		{"a member of another size", whole, func(m *Manifest) { m.Files[0].Size-- },
			`data/a.txt in chunk "` + key + `": the archive holds`},
		// Round 2, nit 3: the frame path's own size check.
		{"a framed file of another size", framed, func(m *Manifest) { m.Files[0].Size-- },
			`data/a.txt in chunk "` + key + `": the archive holds 8800 bytes but the manifest records 8799 (the file changed while it was being uploaded)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, dl := tc.build(t, tc.edit)
			stats, err := NewSelectiveExtractor(m, dl, 0).SetVerify(true).BatchRestore(restoreCtx(t), []string{a.name}, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
			assert.Contains(t, strings.Join(stats.Errors, "\n"), tc.want)
		})
	}

	// Round 2, nits 2 and 3: the whole chunk's digest, the drain after the
	// tar's end, and a requested file the chunk doesn't hold, each with the
	// key quoted.
	t.Run("a chunk whose digest differs", func(t *testing.T) {
		fx := newDedupFixture(t, false)
		fx.m.Chunks[0].Checksum = wrongSum
		stats, err := NewSelectiveExtractor(fx.m, &rangeDownloader{object: fx.object, honorRange: true}, 0).SetVerify(true).
			BatchRestore(restoreCtx(t), []string{dedupOrig}, t.TempDir())
		require.NoError(t, err)
		assert.Contains(t, strings.Join(stats.Errors, "\n"), `chunk checksum mismatch in "chunk-0.tar.zst": `)
	})
	t.Run("a chunk whose read fails after its tar's end", func(t *testing.T) {
		fx := newDedupFixture(t, false)
		se := NewSelectiveExtractor(fx.m, &mockS3Client{}, 0).SetVerify(true)
		dest := t.TempDir()
		root, err := os.OpenRoot(dest)
		require.NoError(t, err)
		defer func() { _ = root.Close() }()
		var orig *FileEntry
		for i := range fx.m.Files {
			if fx.m.Files[i].Path == dedupOrig {
				orig = &fx.m.Files[i]
			}
		}
		r := io.MultiReader(bytes.NewReader(fx.object), iotest.ErrReader(errors.New("cargoship-test 2411: the connection dropped")))
		_, _, err = se.extractFromChunk(r, "chunk-0.tar.zst", []*FileEntry{orig}, root, dest)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `read "chunk-0.tar.zst": cargoship-test 2411: the connection dropped`)
	})
	t.Run("a file the chunk doesn't hold", func(t *testing.T) {
		b := framedFile{"data/b.txt", []byte("cargoship-test 2411 b")}
		m := framedManifest(key, []framedFile{a, b}, nil, nil)
		stats, err := NewSelectiveExtractor(m, &rangeDownloader{object: plainTarZst(t, []framedFile{a}), honorRange: true}, 0).
			BatchRestore(restoreCtx(t), []string{b.name}, t.TempDir())
		require.NoError(t, err)
		assert.Contains(t, strings.Join(stats.Errors, "\n"), `1 requested file(s) missing from chunk "`+key+`": data/b.txt`)
	})

	t.Run("a duplicate whose checksum differs", func(t *testing.T) {
		fx := newDedupFixture(t, false)
		for i := range fx.m.Files {
			if fx.m.Files[i].Path == dedupDup {
				fx.m.Files[i].Checksum = wrongSum
			}
		}
		stats, err := NewSelectiveExtractor(fx.m, &rangeDownloader{object: fx.object, honorRange: true}, 0).SetVerify(true).
			BatchRestore(restoreCtx(t), []string{dedupOrig, dedupDup}, t.TempDir())
		require.NoError(t, err)
		assert.Contains(t, strings.Join(stats.Errors, "\n"), `checksum mismatch for `+dedupDup+` in chunk "chunk-0.tar.zst": `)
	})
}
