package manifest

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_AShortNamePairIsRefused pins #2071. On Windows, to a
// volume that makes 8.3 short names, LongFileName.txt and a file named
// LONGFI~1.TXT, two files on a Linux or macOS source, restored as one: the
// second was written over the first, through the alias the volume gave it,
// and both were counted restored. Such a restore is refused now before
// anything is written. Where the destination keeps the names apart, both
// restore. Which it does is asked of the destination (opensAsOne).
func TestBatchRestore_AShortNamePairIsRefused(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files: []FileEntry{{Path: "/src/LongFileName.txt", Size: 128, S3Key: key},
			{Path: "/src/LONGFI~1.TXT", Size: 128, S3Key: key}}}
	client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
	one := opensAsOne(t, "LongFileName.txt", "LONGFI~1.TXT")
	t.Logf("the destination opens them as one: %v", one)
	if runtime.GOOS != "windows" {
		require.False(t, one)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(ctx, []string{"/src/LongFileName.txt",
		"/src/LONGFI~1.TXT"}, dest)
	if !one {
		require.NoError(t, err)
		assert.Equal(t, int64(2), stats.Restored, "%v", stats.Errors)
		return
	}
	require.Error(t, err, "two names one volume opens as one file must be refused, not merged: %+v", stats)
	assert.Contains(t, err.Error(), "as the 8.3 short name of")
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "a refused restore writes nothing")
}

// TestBatchRestore_AShortNameOverAFileThere pins #2071 step 3: under
// --overwrite, a stored LONGFI~1.TXT restored where LongFileName.txt already
// is, on a volume that gave that file the alias, replaced it. It fails now,
// and the file there is kept. Where the name opens no other file, it
// restores.
func TestBatchRestore_AShortNameOverAFileThere(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files:  []FileEntry{{Path: "/src/LONGFI~1.TXT", Size: 128, S3Key: key}}}
	client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
	dest := t.TempDir()
	there := filepath.Join(dest, "LongFileName.txt")
	require.NoError(t, os.WriteFile(there, []byte("the file there"), 0o600))
	_, aliased := os.Stat(filepath.Join(dest, "LONGFI~1.TXT"))
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	stats, err := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingOverwrite).BatchRestore(ctx,
		[]string{"/src/LONGFI~1.TXT"}, dest)
	require.NoError(t, err)
	if aliased != nil {
		assert.Equal(t, int64(1), stats.Restored, "the name opens no other file: %v", stats.Errors)
		return
	}
	assert.Equal(t, int64(0), stats.Restored)
	assert.Equal(t, int64(1), stats.Failed)
	require.Len(t, stats.Errors, 1)
	assert.Contains(t, stats.Errors[0], `refusing to restore LONGFI~1.TXT: Windows opens that name as the 8.3 short `+
		`name of "LongFileName.txt" in its directory, which the restore would replace`)
	got, rerr := os.ReadFile(there)
	require.NoError(t, rerr)
	assert.Equal(t, "the file there", string(got), "the file there is kept")
}
