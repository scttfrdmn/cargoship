package manifest

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// windowsWriterCases are a Windows writer's versions whose root restore
// didn't take for a Windows one before #1836: a relative root, spelled with
// `\` or without one, beside the absolute and UNC roots of a writer before
// v0.45.0 (#1047), which it did.
var windowsWriterCases = []struct {
	name, root string
	files      []string // top.txt, then sub\y.txt
}{
	{name: `relative .\data`, root: `.\data`, files: []string{`data\top.txt`, `data\sub\y.txt`}},
	{name: "relative data", root: "data", files: []string{`data\top.txt`, `data\sub\y.txt`}},
	// #1886 review round 2: a "." root is judged by the whole version, and
	// one whose paths hold no "/" is a Windows writer's.
	{name: "relative ., before v0.45.0", root: ".", files: []string{"top.txt", `sub\y.txt`}},
	// #1886 review round 3: so is a version that records no root.
	{name: "no root, before v0.45.0", root: "", files: []string{"top.txt", `sub\y.txt`}},
	{name: `relative data\`, root: `data\`, files: []string{`data\top.txt`, `data\sub\y.txt`}},
	{name: "absolute, before v0.45.0", root: `C:\data`, files: []string{`C:\data\top.txt`, `C:\data\sub\y.txt`}},
	{name: "UNC, before v0.45.0", root: `\\srv\share\data`,
		files: []string{`\\srv\share\data\top.txt`, `\\srv\share\data\sub\y.txt`}},
}

// windowsWriterArchive is a chunked archive of root holding files.
func windowsWriterArchive(t *testing.T, root string, files []string) (*Manifest, *mockS3Client) {
	t.Helper()
	const key = "uploads/win/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, UploadID: "win", Bucket: "b", CompressionType: "zstd",
		SourcePath: root, Chunks: []ChunkEntry{{ID: 0, S3Key: key}}}
	for _, p := range files {
		m.Files = append(m.Files, FileEntry{Path: p, Size: 64, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	return m, &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
}

// restoredTree returns every file under dest, slash-separated and sorted.
func restoredTree(t *testing.T, dest string) []string {
	t.Helper()
	var got []string
	require.NoError(t, filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dest, p)
		got = append(got, filepath.ToSlash(rel))
		return err
	}))
	sort.Strings(got)
	return got
}

// TestBatchRestore_AWindowsWritersRelativeRootRestoresItsTree pins #1836. On
// POSIX, a Windows writer's version with a relative root, as `.\data`
// holding `data\sub\y.txt`, restored each file as one name, `data\sub\y.txt`,
// with no sub/ directory, exit 0. Restore took `\` for a separator only under
// an absolute Windows root. #1833 taught the root rule that such a version's
// paths say it is a Windows one (windowsFile), and restore now asks the same.
func TestBatchRestore_AWindowsWritersRelativeRootRestoresItsTree(t *testing.T) {
	for _, tc := range windowsWriterCases {
		t.Run(tc.name, func(t *testing.T) {
			m, client := windowsWriterArchive(t, tc.root, tc.files)
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), tc.files, dest)
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			assert.Equal(t, []string{"sub/y.txt", "top.txt"}, restoredTree(t, dest))

			for _, target := range []string{"sub/y.txt", `sub\y.txt`, "y.txt"} {
				dest := t.TempDir()
				stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{target}, dest)
				require.NoError(t, err, target)
				require.Zero(t, stats.Failed, "%s: %v", target, stats.Errors)
				assert.Equal(t, []string{"sub/y.txt"}, restoredTree(t, dest), "restore --file %s", target)
				// #1886 review round 3: the version's `\` is a separator, so
				// `sub\y.txt` named the file exactly, and nothing is said.
				assert.Empty(t, stats.Slashed, "restore --file %s", target)
				assert.Empty(t, NewSelectiveExtractor(m, client, 0).SlashedTargets([]string{target}, dest),
					"restore --dry-run --file %s", target)
			}

			for _, p := range tc.files {
				rel, err := RestoreRelativePath(m, p)
				require.NoError(t, err)
				assert.Contains(t, []string{"top.txt", "sub/y.txt"}, rel, "the shell shows %s where get writes it", p)
			}
			q := NewManifestQuery(m)
			assert.Len(t, q.ListFiles("sub/*.txt"), 1, "a pattern matches the path under the root, slashed")
		})
	}
}

// TestRestorePath_APOSIXWritersBackslashStaysInItsName: a POSIX writer's
// path holds "/", so a `\` in a name under its root is still part of the
// name (#1836 keeps #1047's rule), relative root or absolute.
func TestRestorePath_APOSIXWritersBackslashStaysInItsName(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip(`on Windows, \ is a separator`)
	}
	for root, p := range map[string]string{
		"/home/u/data": `/home/u/data/sub/odd\name.txt`,
		"data":         `data/sub/odd\name.txt`,
		"./data":       `data/sub/odd\name.txt`,
	} {
		got, err := RestoreRelativePath(&Manifest{SourcePath: root}, p)
		require.NoError(t, err)
		assert.Equal(t, `sub/odd\name.txt`, got, "%s under %s", p, root)
	}
}

// TestDVCRelPath_AWindowsWritersPaths: dvc export, and dvc's local copy
// path, lay a Windows writer's version out as restore does (#1836). The
// absolute root's paths were one name on POSIX too.
func TestDVCRelPath_AWindowsWritersPaths(t *testing.T) {
	for _, tc := range windowsWriterCases {
		got, err := dvcRelPath(readingOf(tc.root, entriesOf(tc.files)), tc.files[1])
		require.NoError(t, err, tc.name)
		assert.Equal(t, "sub/y.txt", got, tc.name)
	}
	got, err := dvcRelPath(oneFile("", `D:\data\x.txt`), `D:\data\x.txt`)
	require.NoError(t, err)
	assert.Equal(t, "data/x.txt", got, "with no root, the path's drive is dropped as restore drops it")
	if filepath.Separator == '/' {
		got, err := dvcRelPath(oneFile("/home/u/data", `/home/u/data/sub/odd\name.txt`), `/home/u/data/sub/odd\name.txt`)
		require.NoError(t, err)
		assert.Equal(t, `sub/odd\name.txt`, got, "a POSIX writer's name keeps its \\")
	}
}

// TestWindowsFile: the one judgement of a Windows writer's path the root
// rule, restore, ListFiles and dvc export share (#1836).
func TestWindowsFile(t *testing.T) {
	tests := []struct {
		root, p string
		want    bool
	}{
		{`C:\data`, `C:\data\x.txt`, true},
		{`C:/data`, `C:/data/x.txt`, true},
		{`\\srv\share`, `\\srv\share\x.txt`, true},
		{`.\data`, `data\x.txt`, true},
		{"data", `data\x.txt`, true},
		{"data", "data/x.txt", false},
		{"data", `data/odd\name.txt`, false},
		{"/home/u", `/home/u/odd\name.txt`, false},
		{"", `D:\data\x.txt`, true},
		{"", `sub\x.txt`, true},
		{"", "/home/u/x.txt", false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, oneFile(tt.root, tt.p).windowsFile(tt.p), "%q under %q", tt.p, tt.root)
	}
}
