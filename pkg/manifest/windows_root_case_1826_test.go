package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootedVersion is a version uploaded from root, storing paths.
func rootedVersion(id, prev, root string, paths ...string) *Manifest {
	return &Manifest{UploadID: id, PreviousManifestID: prev, SourcePath: root, Files: storedAt(paths...)}
}

// TestMixedSourceRoots_AWindowsRootsCaseNamesNoOtherRoot pins #1826: two
// Windows roots that differ only in case counted as two roots, so `upload
// c:\data --incremental` on a version of `C:\data` was refused as a chain
// of two roots, and restore and info warned of, or refused, one written
// before. NTFS and SMB compare names without case, and GetFullPathName keeps
// the case the user typed, so each spelling is one root. A deletion-only
// version, which records no file, agrees with the versions of its root that
// do. A macOS or Linux root is compared with its case, even on a
// case-insensitive volume.
func TestMixedSourceRoots_AWindowsRootsCaseNamesNoOtherRoot(t *testing.T) {
	deletionOnly := func(id, prev, root string, deleted ...string) *Manifest {
		return &Manifest{UploadID: id, PreviousManifestID: prev, SourcePath: root, DeletedPaths: deleted}
	}
	for _, c := range []struct {
		name  string
		chain []*Manifest
		mixed bool
	}{
		{"a drive letter", []*Manifest{
			rootedVersion("u2", "u1", `c:\data`, `c:\data\y.txt`), rootedVersion("u1", "", `C:\data`, `C:\data\x.txt`)}, false},
		{"a directory", []*Manifest{
			rootedVersion("u2", "u1", `C:\data`, `C:\data\y.txt`), rootedVersion("u1", "", `C:\Data`, `C:\Data\x.txt`)}, false},
		{"a UNC server", []*Manifest{
			rootedVersion("u2", "u1", `\\SERVER\share`, `\\SERVER\share\y.txt`),
			rootedVersion("u1", "", `\\server\share`, `\\server\share\x.txt`)}, false},
		{"slash spellings", []*Manifest{
			rootedVersion("u2", "u1", "c:/data", "c:/data/x.txt"), rootedVersion("u1", "", "C:/Data", "C:/Data/x.txt")}, false},
		{"a UNC root in slash form", []*Manifest{
			rootedVersion("u2", "u1", "//SERVER/share", "//SERVER/share/y.txt"),
			rootedVersion("u1", "", "//server/share", "//server/share/x.txt")}, false},
		{"a deletion-only version of a relative root", []*Manifest{
			deletionOnly("u2", "u1", "Data", `Data\x.txt`), rootedVersion("u1", "", "data", `data\x.txt`, `data\y.txt`)}, false},
		{"two deletion-only versions, each spelled its own way", []*Manifest{
			deletionOnly("u3", "u2", "DATA", `DATA\y.txt`), deletionOnly("u2", "u1", "Data", `Data\x.txt`),
			rootedVersion("u1", "", "data", `data\x.txt`, `data\y.txt`)}, false},
		{"a deletion-only version of a UNC root in slash form", []*Manifest{
			deletionOnly("u2", "u1", "//SERVER/share", "//SERVER/share/x.txt"),
			rootedVersion("u1", "", "//server/share", "//server/share/x.txt")}, false},

		{"a POSIX root", []*Manifest{
			rootedVersion("u2", "u1", "/Data", "/Data/y.txt"), rootedVersion("u1", "", "/data", "/data/x.txt")}, true},
		{"a POSIX relative root", []*Manifest{
			rootedVersion("u2", "u1", "Data", "Data/y.txt"), rootedVersion("u1", "", "data", "data/x.txt")}, true},
		{"a Windows root of other letters", []*Manifest{
			rootedVersion("u2", "u1", `C:\data2`, `C:\data2\y.txt`), rootedVersion("u1", "", `C:\Data`, `C:\Data\x.txt`)}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			roots := MixedSourceRoots(c.chain)
			if c.mixed {
				assert.Len(t, roots, 2)
				return
			}
			assert.Nil(t, roots)
		})
	}
}

// TestFilesOutsideRoot_AWindowsRootsCase (#1826): a Windows writer's path is
// under its root when it is but for the root's case, so a chain merged from
// versions that spell the root two ways holds each file under the newest
// one's root. Only the root's part is compared without case, at a segment
// boundary. A POSIX path keeps its case.
func TestFilesOutsideRoot_AWindowsRootsCase(t *testing.T) {
	for _, c := range []struct {
		root string
		file string
		want int
	}{
		{"C:/Data", "c:/data/x.txt", 0},
		{`C:\Data`, `c:\data\sub\x.txt`, 0},
		{`c:\data`, `C:\Data\x.txt`, 0},
		{`\\SERVER\share`, `\\server\share\x.txt`, 0},
		{"//SERVER/share", "//server/share/x.txt", 0},
		{"data", `DATA\x.txt`, 0},

		{"C:/Data", "c:/database/x.txt", 1},
		{"C:/Data", "d:/data/x.txt", 1},
		{"/Data", "/data/x.txt", 1},
		{"Data", "data/x.txt", 1},
	} {
		got := FilesOutsideRoot(c.root, storedAt(c.file))
		assert.Equal(t, c.want, got.Files, "%q under %q", c.file, c.root)
	}
}

// TestRelativeToSource_AWindowsRootsCase (#1826): a path under an absolute
// Windows root but for its case relates to it, cleaned, so a sync's delta
// against a merged chain finds each file. A POSIX root keeps its case.
func TestRelativeToSource_AWindowsRootsCase(t *testing.T) {
	for _, c := range []struct{ root, path, want string }{
		{"C:/Data", "c:/data/sub/x.txt", "sub/x.txt"},
		{"C:/Data/", "c:/data/x.txt", "x.txt"},
		{"c:/data", "C:/Data", "Data"},
		{"C:/Data", "c:/database/x.txt", "c:/database/x.txt"},
		{"/Data", "/data/x.txt", "/data/x.txt"},
		{"Data", "data/x.txt", "data/x.txt"},
	} {
		assert.Equal(t, c.want, RelativeToSource(c.root, c.path), "%q under %q", c.path, c.root)
	}
}

// caseChain is #1826's failure scenario, merged: `upload C:\Data` stores x
// and sub\y, and `upload c:\data --incremental` on it stores a new x, of
// another size, so the restored bytes say which version's it is.
func caseChain(t *testing.T) (*Manifest, *mockS3Client) {
	t.Helper()
	const oldKey, newKey = "uploads/old/shard-0/chunk-0.tar.zst", "uploads/new/shard-0/chunk-0.tar.zst"
	old := &Manifest{Version: ManifestVersion, UploadID: "old", Bucket: "b", CompressionType: "zstd",
		SourcePath: `C:\Data`, Chunks: []ChunkEntry{{ID: 0, S3Key: oldKey}},
		Files: []FileEntry{{Path: `C:\Data\x.txt`, Size: 10, S3Key: oldKey, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: `C:\Data\sub\y.txt`, Size: 20, S3Key: oldKey, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	upd := &Manifest{Version: ManifestVersion, UploadID: "new", PreviousManifestID: "old", Bucket: "b",
		CompressionType: "zstd", SourcePath: `c:\data`, Chunks: []ChunkEntry{{ID: 0, S3Key: newKey}},
		Files: []FileEntry{{Path: `c:\data\x.txt`, Size: 30, S3Key: newKey, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	client := &mockS3Client{chunks: map[string][]byte{oldKey: buildZstdTar(t, old.Files), newKey: buildZstdTar(t, upd.Files)}}
	return MergeChain([]*Manifest{upd, old}), client
}

// TestMergeChain_AWindowsRootsCase (#1826): the newer version's c:\data\x.txt
// replaces the older one's C:\Data\x.txt, and a tombstone of c:\data\y.txt
// removes C:\Data\y.txt. MergeChain keyed each by its whole path, so the
// merged dataset held both copies of x.txt. The names under the root keep
// their case: x.txt and X.txt can be two files. A POSIX root keeps its case.
func TestMergeChain_AWindowsRootsCase(t *testing.T) {
	merged, _ := caseChain(t)
	assert.ElementsMatch(t, []string{`C:\Data\sub\y.txt`, `c:\data\x.txt`}, paths(merged.Files))
	assert.Zero(t, OutsideSourceRoot(merged).Files, "every file is under the newest version's root")

	gone := &Manifest{UploadID: "u2", PreviousManifestID: "u1", SourcePath: `c:\data`, DeletedPaths: []string{`c:\data\y.txt`}}
	m := MergeChain([]*Manifest{gone, rootedVersion("u1", "", `C:\Data`, `C:\Data\x.txt`, `C:\Data\y.txt`)})
	assert.Equal(t, []string{`C:\Data\x.txt`}, paths(m.Files), "the tombstone removes y.txt")

	// A tombstone an older version records, spelled as its root is, removes
	// the file too: of an absolute root, and of a relative one, whose
	// deletion-only version is judged by the versions of its root that
	// record files.
	for _, root := range []string{`C:\Data`, "Data"} {
		older := &Manifest{UploadID: "u2", PreviousManifestID: "u1", SourcePath: root, DeletedPaths: []string{root + `\y.txt`}}
		newer := `c:\data`
		if root == "Data" {
			newer = "data"
		}
		m = MergeChain([]*Manifest{rootedVersion("u3", "u2", newer, newer+`\x.txt`), older,
			rootedVersion("u1", "", root, root+`\x.txt`, root+`\y.txt`)})
		assert.Equal(t, []string{newer + `\x.txt`}, paths(m.Files), "%s: the older tombstone removes y.txt", root)
	}

	// A version's tombstone of a path it also stores decides nothing (#1004),
	// under the older spelling too.
	both := rootedVersion("u1", "", `C:\Data`, `C:\Data\x.txt`)
	both.DeletedPaths = []string{`C:\Data\x.txt`}
	m = MergeChain([]*Manifest{rootedVersion("u2", "u1", `c:\data`, `c:\data\z.txt`), both})
	assert.ElementsMatch(t, []string{`C:\Data\x.txt`, `c:\data\z.txt`}, paths(m.Files), "#1004: x.txt is stored")

	m = MergeChain([]*Manifest{rootedVersion("u2", "u1", `c:\data`, `c:\data\X.txt`), rootedVersion("u1", "", `C:\Data`, `C:\Data\x.txt`)})
	assert.ElementsMatch(t, []string{`C:\Data\x.txt`, `c:\data\X.txt`}, paths(m.Files), "x.txt and X.txt are two names")

	m = MergeChain([]*Manifest{rootedVersion("u2", "u1", "/data", "/data/x.txt"), rootedVersion("u1", "", "/Data", "/Data/x.txt")})
	assert.ElementsMatch(t, []string{"/Data/x.txt", "/data/x.txt"}, paths(m.Files), "a POSIX root keeps its case")
}

// TestMergeChain_ACaseOnlyRenameUnderTheRootKeepsBothNames pins what #1826
// leaves alone: a file renamed only in case under one root, Foo.txt to
// foo.txt, is two names in the merged dataset, as on main. On a
// case-sensitive directory they are two files.
func TestMergeChain_ACaseOnlyRenameUnderTheRootKeepsBothNames(t *testing.T) {
	m := MergeChain([]*Manifest{rootedVersion("u2", "u1", `C:\data`, `C:\data\foo.txt`), rootedVersion("u1", "", `C:\data`, `C:\data\Foo.txt`)})
	assert.ElementsMatch(t, []string{`C:\data\Foo.txt`, `C:\data\foo.txt`}, paths(m.Files))
}

// TestBatchRestore_AWindowsRootsCaseRestoresOneTree (#1826): a restore of
// the merged chain writes x.txt once, the newer version's, and sub/y.txt
// under the destination, as the tree under one root. The older version's
// files weren't under the newer root as spelled, so each was written under
// its whole path, Data/..., beside the newer x.txt.
func TestBatchRestore_AWindowsRootsCaseRestoresOneTree(t *testing.T) {
	merged, client := caseChain(t)
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(merged, client, 0).BatchRestore(restoreCtx(t), paths(merged.Files), dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)

	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.ElementsMatch(t, []string{"x.txt", "sub"}, names, "one tree, nothing under Data")
	if fi, err := os.Stat(filepath.Join(dest, "x.txt")); assert.NoError(t, err) {
		assert.Equal(t, int64(30), fi.Size(), "the newer version's x.txt")
	}
	_, err = os.Stat(filepath.Join(dest, "sub", "y.txt"))
	assert.NoError(t, err)
}

// TestDVCRelPath_AWindowsRootsCase (#1826): dvc export writes the older
// version's file of a merged chain at its place under the root too.
func TestDVCRelPath_AWindowsRootsCase(t *testing.T) {
	merged, _ := caseChain(t)
	rel, err := dvcRelPath(readingOf(merged.SourcePath, merged.Files), `C:\Data\sub\y.txt`)
	require.NoError(t, err)
	assert.Equal(t, "sub/y.txt", rel)

	// A UNC root in slash form, as a Windows writer has recorded one since
	// v0.45.0, is judged by its files (uncRoot).
	files := storedAt("//SERVER/share/a.txt", "//server/share/sub/y.txt")
	rel, err = dvcRelPath(readingOf("//SERVER/share", files), "//server/share/sub/y.txt")
	require.NoError(t, err)
	assert.Equal(t, "sub/y.txt", rel)
}

// TestListFiles_AWindowsRootsCase (#1826): a pattern relative to the root
// matches the older version's file of a merged chain.
func TestListFiles_AWindowsRootsCase(t *testing.T) {
	merged, _ := caseChain(t)
	assert.Equal(t, []string{`C:\Data\sub\y.txt`}, paths(NewManifestQuery(merged).ListFiles("sub/*.txt")))
}

// paths returns the paths of files.
func paths(files []FileEntry) []string {
	out := make([]string, len(files))
	for i := range files {
		out[i] = files[i].Path
	}
	return out
}
