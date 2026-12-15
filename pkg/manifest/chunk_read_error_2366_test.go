package manifest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		{"a zstd frame declaring a huge window", key + ".tar.zst", crafted2303, "tar read of chunk " + key + ".tar.zst: "},
		{"a plain tar that isn't one", key + ".tar", bytes.Repeat([]byte{0xff}, 1024), "tar read of chunk " + key + ".tar: "},
		{"a gzip chunk that isn't one", key + ".tar.gz", []byte("cargoship-test 2366: not gzip"), "gzip reader for chunk " + key + ".tar.gz: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
				Chunks: []ChunkEntry{{ID: 0, S3Key: tc.key}},
				Files:  []FileEntry{{Path: "/src/a.txt", Size: 1, S3Key: tc.key}}}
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
		assert.Contains(t, strings.Join(stats.Errors, "\n"), "but the stored chunk ")
		assert.Contains(t, strings.Join(stats.Errors, "\n"), "chunk-0.tar.zst ended after 20000")
		_, rerr := os.ReadFile(filepath.Join(dest, filePath))
		assert.Error(t, rerr, "nothing short is left")
	})
}
