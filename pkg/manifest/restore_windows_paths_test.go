package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// windowsArchive is a chunked archive written on Windows before names were
// normalized at archive time: the source path and every file path use `\`.
func windowsArchive(t *testing.T) (*Manifest, *mockS3Client) {
	t.Helper()
	const key = "uploads/win/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, UploadID: "win", Bucket: "b", CompressionType: "zstd",
		SourcePath: `C:\Users\lab\data`,
		Chunks:     []ChunkEntry{{ID: 0, S3Key: key}},
		Files: []FileEntry{
			{Path: `C:\Users\lab\data\top.txt`, Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: `C:\Users\lab\data\runs\day1\result.csv`, Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))},
		}}
	return m, &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
}

// TestBatchRestore_WindowsArchiveRestoresItsTree pins the restore half of
// #1047: on Unix, `\` is an ordinary filename character, so a Windows archive's
// `C:\Users\lab\data\runs\day1\result.csv` restored as ONE flat file with that
// whole string as its name. A manifest from a Windows source now has its `\`
// read as the separator it was, and restores to the dataset-relative tree.
func TestBatchRestore_WindowsArchiveRestoresItsTree(t *testing.T) {
	m, client := windowsArchive(t)
	se := NewSelectiveExtractor(m, client, 0)
	dest := t.TempDir()
	stats, err := se.BatchRestore(restoreCtx(t), []string{m.Files[0].Path, m.Files[1].Path}, dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(2), stats.Restored)

	for _, rel := range []string{"top.txt", filepath.Join("runs", "day1", "result.csv")} {
		_, statErr := os.Stat(filepath.Join(dest, rel))
		assert.NoError(t, statErr, "%s must restore at its place in the tree", rel)
	}
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.ElementsMatch(t, []string{"top.txt", "runs"}, names, "nothing may restore flat, with `\\` in its name")
}

// TestBatchRestore_WindowsArchiveResolvesSlashTargets: a --file target given
// with `/` finds a Windows archive's `\` path.
func TestBatchRestore_WindowsArchiveResolvesSlashTargets(t *testing.T) {
	m, client := windowsArchive(t)
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{"runs/day1/result.csv"}, dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	_, statErr := os.Stat(filepath.Join(dest, "runs", "day1", "result.csv"))
	assert.NoError(t, statErr)
}

// TestRestorePath_BackslashIsAFilenameOnUnixSources: a `\` in a name from a
// Unix source is part of the name, not a separator, and stays that way. On
// Windows, which can't hold it in a name, the name is refused: it restored as
// odd/name.txt (#2092 review, L1).
func TestRestorePath_BackslashIsAFilenameOnUnixSources(t *testing.T) {
	se := NewSelectiveExtractor(&Manifest{SourcePath: "/home/u/data"}, nil, 0)
	dest := t.TempDir()
	got, err := se.restorePath(dest, `/home/u/data/odd\name.txt`)
	if filepath.Separator == '/' {
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dest, `odd\name.txt`), got)
		return
	}
	var unwritable *unwritableError
	require.ErrorAs(t, err, &unwritable)
	assert.Contains(t, err.Error(), `the file name "odd\\name.txt" holds a backslash`)
}
func TestWindowsSourcePath(t *testing.T) {
	for p, want := range map[string]bool{
		`C:\Users\lab`:     true,
		`d:/data`:          true,
		`\\server\share\x`: true,
		`/home/u/data`:     false,
		`relative/dir`:     false,
		"":                 false,
		`C:`:               false,
		`a:b.txt`:          false,
		`1:\x`:             false,
	} {
		assert.Equal(t, want, windowsSourcePath(p), "%q", p)
	}
}

// TestRestorePath_WindowsEntryWithoutSourcePath: with no recorded source path,
// the entry's own shape says it is a Windows path, and its drive is dropped.
func TestRestorePath_WindowsEntryWithoutSourcePath(t *testing.T) {
	se := NewSelectiveExtractor(&Manifest{}, nil, 0)
	dest := t.TempDir()
	got, err := se.restorePath(dest, `D:\data\runs\x.txt`)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dest, "data", "runs", "x.txt"), got)
}
