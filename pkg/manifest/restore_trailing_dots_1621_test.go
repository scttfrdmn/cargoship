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

// opensAsOne reports whether a destination opens a and b, slash paths
// relative to it, as one file: a is created through an os.Root, as a restore
// creates its files, and b is looked up through it.
func opensAsOne(t *testing.T, a, b string) bool {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	a, b = filepath.FromSlash(a), filepath.FromSlash(b)
	require.NoError(t, root.MkdirAll(filepath.Dir(a), 0o700))
	require.NoError(t, root.WriteFile(a, []byte("cargoship-test 1621"), 0o600))
	_, err = root.Stat(b)
	return err == nil
}

// creates reports whether a destination can create name, a slash path
// relative to it, through an os.Root, its directories as a restore makes them
// (prepareParents). Windows can't create a file under a directory whose name
// ends in a space: making the directory drops the space, and opening the
// file keeps it.
func creates(t *testing.T, name string) bool {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, prepareParents(root, name))
	return root.WriteFile(filepath.FromSlash(name), []byte("cargoship-test 1621"), 0o600) == nil
}

// trailingPairs1621 are names a Linux or macOS source holds as two files
// that Windows may open as one: it drops a name's trailing dots and spaces
// when it cleans a path (GetFullPathName, which os.Root calls). windowsOne is
// whether it does: a directory's trailing space is kept, as only the path's
// end loses its spaces.
var trailingPairs1621 = []struct {
	name, a, b string
	windowsOne bool
}{
	{"a trailing dot", "report.txt", "report.txt.", true},
	{"a trailing space", "report.txt", "report.txt ", true},
	{"trailing dots and spaces", "report.txt", "report.txt. .", true},
	{"a directory's trailing dot", "d/f.txt", "d./f.txt", true},
	{"a directory's trailing space", "d/f.txt", "d /f.txt", false},
}

// requireWindowsOne fails the test when, on Windows, the probe's one isn't
// want (#2069's review, a44ff): a probe that wrongly found two names apart
// would turn a pin of the refusal into one that both restore.
func requireWindowsOne(t *testing.T, one, want bool, a, b string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		require.Equal(t, want, one, "whether Windows opens %q and %q as one file", a, b)
	}
}

// TestBatchRestore_NamesTheDestinationOpensAsOneAreRefused pins #1621 item 1.
// outputKey folded only case and Unicode normalization, so a restore on
// Windows of report.txt and report.txt., two files on the Linux or macOS
// source, wrote both to one file: the second replaced the first, and both
// were counted restored. Such a restore is now refused before anything is
// written, as two names for one file are, and the error says why. Wherever
// the destination keeps the names apart, both restore, but for a name it
// can't create at all, which fails (creates). Which names it opens as one is
// asked of the destination itself (opensAsOne).
func TestBatchRestore_NamesTheDestinationOpensAsOneAreRefused(t *testing.T) {
	for _, c := range trailingPairs1621 {
		t.Run(c.name, func(t *testing.T) {
			const key = "uploads/u/shard-0/chunk-0.tar.zst"
			a, b := "/src/"+c.a, "/src/"+c.b
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
				Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
				Files:  []FileEntry{{Path: a, Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: b, Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
			one := opensAsOne(t, c.a, c.b)
			requireWindowsOne(t, one, c.windowsOne, c.a, c.b)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(ctx, []string{a, b}, dest)
			if !one {
				require.NoError(t, err)
				if !creates(t, c.b) {
					assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
					assert.Equal(t, int64(1), stats.Failed, "a name the destination can't create fails")
					return
				}
				assert.Equal(t, int64(2), stats.Restored, "a destination that keeps the names apart restores both")
				return
			}
			require.Error(t, err, "two names the destination opens as one file must be refused, not merged: %+v", stats)
			assert.Contains(t, err.Error(), "collision")
			assert.Contains(t, err.Error(), "ignores trailing dots and spaces")
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "a refused restore writes nothing")
		})
	}
}

// TestBatchRestore_ATrailingDotRenamedAcrossVersions: two such names from
// different versions of a chain are a rename, or two files, as names that
// differ only in case are (#1043): where the destination opens them as one,
// the restore is refused by default (#1433), and the error says how they
// differ; with --newest-name-wins the newer version's file is restored.
func TestBatchRestore_ATrailingDotRenamedAcrossVersions(t *testing.T) {
	k1, k2 := "uploads/v1/shard-0/chunk-0.tar.zst", "uploads/v2/shard-0/chunk-0.tar.zst"
	v1 := &Manifest{Version: ManifestVersion, UploadID: "v1", Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: k1}},
		Files:  []FileEntry{{Path: "/src/report.txt.", Size: 128, S3Key: k1, ChunkID: 0, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	v2 := &Manifest{Version: ManifestVersion, UploadID: "v2", PreviousManifestID: "v1", Bucket: "b",
		CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: k2}},
		Files:  []FileEntry{{Path: "/src/report.txt", Size: 128, S3Key: k2, ChunkID: 0, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	client := &mockS3Client{chunks: map[string][]byte{k1: buildZstdTar(t, v1.Files), k2: buildZstdTar(t, v2.Files)}}
	eff := MergeChain([]*Manifest{v2, v1})
	targets := []string{"/src/report.txt.", "/src/report.txt"}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(eff, client, 0).BatchRestore(ctx, targets, dest)
	one := opensAsOne(t, "report.txt", "report.txt.")
	requireWindowsOne(t, one, true, "report.txt", "report.txt.")
	if !one {
		require.NoError(t, err)
		assert.Equal(t, int64(2), stats.Restored)
		return
	}
	require.ErrorIs(t, err, ErrSupersededNames, "a rename, or two files: refused by default (%+v)", stats)
	assert.Contains(t, err.Error(), "report.txt. (older) and /src/report.txt (newer)")
	assert.Contains(t, err.Error(), "trailing dots and spaces")
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "a refused restore writes nothing")

	// --newest-name-wins restores the newer version's file and leaves the
	// older out, counted superseded.
	stats, err = NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true).BatchRestore(ctx, targets, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
	assert.Equal(t, int64(1), stats.Superseded)
	require.Len(t, stats.SupersededPaths, 1)
	assert.Contains(t, stats.SupersededPaths[0], "report.txt.")
}

// TestSupersededError_NamesThisPlatformsDifferences pins #2069's review
// (a44ff's nit): the refusal of a rename the destination can't tell apart
// named trailing dots and spaces on every platform, though only Windows
// ignores them. It names them on Windows alone, as the restore summary does
// (SupersededDifference).
func TestSupersededError_NamesThisPlatformsDifferences(t *testing.T) {
	err := supersededError(map[string]string{"/src/Report.txt": "/src/report.txt"})
	require.ErrorIs(t, err, ErrSupersededNames)
	assert.Contains(t, err.Error(), "they differ only in case")
	if runtime.GOOS == "windows" {
		assert.Contains(t, err.Error(), "trailing dots and spaces")
		return
	}
	assert.NotContains(t, err.Error(), "trailing dots", "only Windows ignores them")
}
