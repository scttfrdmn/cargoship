package manifest

import (
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// entriesOf is a version's file entries at paths.
func entriesOf(paths []string) []FileEntry {
	fs := make([]FileEntry, len(paths))
	for i, p := range paths {
		fs[i] = FileEntry{Path: p}
	}
	return fs
}

// oneFile is how a version whose root is root, and which records only p,
// has its paths read.
func oneFile(root, p string) pathReading {
	return readingOf(root, entriesOf([]string{p}))
}

// TestRestore_ADotRootIsJudgedByTheWholeVersion pins #1886's review round 2.
// A root of "." or none says nothing of the writer's OS. A v0.51.1 ghostship
// agent with a relative watch path records ".", and a POSIX writer's
// top-level `a\b.txt` as named. #1886's first round judged each path alone,
// so restore, the shell's paths, ListFiles and dvc export all read `a\b.txt`
// as a/b.txt, where main kept the name. One path of the version with "/"
// says it is a POSIX writer's.
func TestRestore_ADotRootIsJudgedByTheWholeVersion(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip(`on Windows, \ is a separator`)
	}
	files := []string{`a\b.txt`, "sub/c.txt"}
	for _, root := range []string{".", ""} {
		t.Run("root "+strconv.Quote(root), func(t *testing.T) {
			m, client := windowsWriterArchive(t, root, files)
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), files, dest)
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			assert.Equal(t, files, restoredTree(t, dest))

			for _, p := range files {
				rel, err := RestoreRelativePath(m, p)
				require.NoError(t, err)
				assert.Equal(t, p, rel, "the shell shows %s as named", p)
			}
			assert.Empty(t, NewManifestQuery(m).ListFiles("a/*.txt"), `a\b.txt is one name`)

			for i := range m.Files {
				m.Files[i].ContentHash = "0123456789abcdef0123456789abcdef"
			}
			out := t.TempDir()
			n, err := m.GenerateDVCFiles(out, nil)
			require.NoError(t, err)
			assert.Equal(t, 2, n)
			assert.Equal(t, []string{`a\b.txt.dvc`, "sub/c.txt.dvc"}, restoredTree(t, out))
			local, err := DVCLocalPath(m, "/local", `a\b.txt`)
			require.NoError(t, err)
			assert.Equal(t, `/local/a\b.txt`, local)
		})
	}
}

// TestFilesOutsideRoot_ADotRootIsJudgedByTheWholeVersion (#1886 review round
// 2): the root rule reads a "." version's paths as restore reads them. A
// POSIX writer's top-level name `..\x` is a name under the root, as restore
// writes it on POSIX; a Windows writer's version, whose paths hold no "/",
// names a file above it. On Windows `\` is a separator in any path, so
// there restore reads the POSIX name as above the root too, and so does the
// rule.
func TestFilesOutsideRoot_ADotRootIsJudgedByTheWholeVersion(t *testing.T) {
	stored := func(paths ...string) []FileEntry {
		var fs []FileEntry
		for _, p := range paths {
			fs = append(fs, FileEntry{Path: p, S3Key: "k/" + p, ObjectETag: "e", Mode: new(uint32(0o644))})
		}
		return fs
	}
	posixName := 0 // under the root
	if runtime.GOOS == "windows" {
		posixName = 1
	}
	assert.Equal(t, posixName, FilesOutsideRoot(".", stored(`..\x`, "sub/c.txt")).Files, "a POSIX writer's name")
	out := FilesOutsideRoot(".", stored(`..\x`, `sub\c.txt`))
	assert.Equal(t, 1, out.Files, "a Windows writer's path above the root")
	assert.Equal(t, `..\x`, out.First)

	// A selection of the version's files, as download checks, is read by
	// the whole version, as restore reads it.
	m := &Manifest{SourcePath: ".", Files: stored(`..\x`, "sub/c.txt")}
	assert.Equal(t, posixName, SelectionOutsideRoot(m, m.Files[:1]).Files, "selected alone, still a POSIX writer's name")
	assert.Equal(t, 1, FilesOutsideRoot(".", m.Files[:1]).Files, "taken alone for a version, a Windows writer's")
}

// TestPathReading: a version's paths are judged a Windows writer's per file
// under a named root, and as a whole under "." or none (#1886 review round
// 2): only when no path holds "/" and one holds `\`.
func TestPathReading(t *testing.T) {
	tests := []struct {
		name  string
		root  string
		files []string
		p     string
		want  bool
	}{
		{name: "dot, mixed", root: ".", files: []string{`a\b.txt`, "sub/c.txt"}, p: `a\b.txt`},
		{name: "dot, backslashes only", root: ".", files: []string{"top.txt", `sub\y.txt`}, p: `sub\y.txt`, want: true},
		{name: "dot, no separator", root: ".", files: []string{"top.txt"}, p: "top.txt"},
		{name: "none, mixed", root: "", files: []string{`a\b.txt`, "sub/c.txt"}, p: `a\b.txt`},
		{name: "none, backslashes only", root: "", files: []string{`sub\y.txt`}, p: `sub\y.txt`, want: true},
		{name: "none, an absolute Windows path in a mixed version", root: "",
			files: []string{`D:\data\x.txt`, "sub/c.txt"}, p: `D:\data\x.txt`, want: true},
		{name: "a named relative root stays per file", root: "data",
			files: []string{`data\b.txt`, "data/sub/c.txt"}, p: `data\b.txt`, want: true},
		{name: `.\data stays per file`, root: `.\data`, files: []string{"data/sub/c.txt"}, p: "data/sub/c.txt", want: true},
		{name: "a POSIX absolute root", root: "/home/u", files: []string{`/home/u/odd\name.txt`},
			p: `/home/u/odd\name.txt`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, readingOf(tt.root, entriesOf(tt.files)).windowsFile(tt.p))
		})
	}
}

// TestBatchRestore_ABackslashTargetIsTriedAsWrittenFirst pins #1886's
// review round 2 (X2): a POSIX writer's name may hold a `\`, so restore
// --file `odd\name.txt` finds sub/odd\name.txt as written, not
// sub/odd/name.txt, which it names read slashed, and doesn't say it read the
// `\` as a separator.
func TestBatchRestore_ABackslashTargetIsTriedAsWrittenFirst(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip(`on Windows, \ is a separator`)
	}
	m, client := windowsWriterArchive(t, "/home/u/data", []string{"/home/u/data/sub/odd/name.txt",
		`/home/u/data/sub/odd\name.txt`})
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{`odd\name.txt`}, dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, []string{`sub/odd\name.txt`}, restoredTree(t, dest))
	assert.Empty(t, stats.Slashed)
}

// TestBatchRestore_SaysWhenItReadATargetsBackslashAsASeparator (#1886 review
// round 2): a `\` target no file is named as written, retried with its `\`
// read as separators, is named in RestoreStats.Slashed, for restore to say
// on stderr which file it restored. Round 3: by where it is written under
// the destination, not by the uploading host's path, and a dry run's
// SlashedTargets says the same.
func TestBatchRestore_SaysWhenItReadATargetsBackslashAsASeparator(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip(`on Windows, \ is a separator`)
	}
	m, client := windowsWriterArchive(t, "/home/u/data", []string{"/home/u/data/top.txt", "/home/u/data/sub/y.txt"})
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{`sub\y.txt`}, dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, []string{"sub/y.txt"}, restoredTree(t, dest))
	want := []string{`sub\y.txt as ` + filepath.Join(dest, "sub", "y.txt")}
	assert.Equal(t, want, stats.Slashed)
	assert.Equal(t, want, NewSelectiveExtractor(m, client, 0).SlashedTargets([]string{`sub\y.txt`, "top.txt", "none.txt"}, dest),
		"only the target read slashed")
}
