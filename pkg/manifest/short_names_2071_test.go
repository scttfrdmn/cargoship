package manifest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMayAlias pins #2071's alias matcher, the same on every platform: the
// ~1 to ~4 scheme, the hashed form past four, extensions, a name that is
// already a short one, case, no extension, and dots.
func TestMayAlias(t *testing.T) {
	for _, c := range []struct {
		name, long, short string
		want              bool
	}{
		{"~1", "LongFileName.txt", "LONGFI~1.TXT", true},
		{"~4", "LongFileName.txt", "LONGFI~4.TXT", true},
		{"another base", "LongFileName.txt", "LONGFX~1.TXT", false},
		{"a longer number, fewer characters", "LongFileName.txt", "LONGF~12.TXT", true},
		{"a longer number, all six characters", "LongFileName.txt", "LONGFI~12.TXT", false},
		{"the hashed form", "LongFileName.txt", "LO1A2B~1.TXT", true},
		{"the hashed form, any hash", "LongFileName.txt", "LOFFFF~7.TXT", true},
		{"the hashed form errs toward refusing", "LogFile-2026.txt", "LO1A2B~1.TXT", true},
		{"the hashed form, other first characters", "LongFileName.txt", "LX1A2B~1.TXT", false},
		{"not hex", "LongFileName.txt", "LO1A2G~1.TXT", false},
		{"another extension", "LongFileName.txt", "LONGFI~1.DOC", false},
		{"an extension cut to three", "LongFileName.html", "LONGFI~1.HTM", true},
		{"a long extension, a short base", "a.config", "A~1.CON", true},
		{"no extension", "LongFileName", "LONGFI~1", true},
		{"no extension, one in the short name", "LongFileName", "LONGFI~1.TXT", false},
		{"an extension, none in the short name", "LongFileName.txt", "LONGFI~1", false},
		{"already a short name", "README.TXT", "README~1.TXT", false},
		{"already a short name, in lower case", "readme.txt", "README~1.TXT", false},
		{"a case difference", "longfilename.TXT", "longfi~1.txt", true},
		{"dots but the last are dropped", "archive.tar.gz", "ARCHIV~1.GZ", true},
		{"many dots", "my.long.file.name.txt", "MYLONG~1.TXT", true},
		{"spaces are dropped", "My Documents", "MYDOCU~1", true},
		{"a short base with a space", "a b.txt", "AB~1.TXT", true},
		{"characters a short name can't hold are _", "a+b=c;d.txt", "A_B_C_~1.TXT", true},
		{"a leading dot names it by its extension", ".gitignore", "GITIGN~1", true},
		{"beyond ASCII matches what follows", "résumé final.doc", "R_SUM_~1.DOC", true},
		{"beyond ASCII, as itself", "résumé final.doc", "RXXXXX~1.DOC", true},
		{"beyond ASCII, a base that differs before it", "résumé final.doc", "XESUME~1.DOC", false},
		{"not the alias form", "LongFileName.txt", "LONGFILE.TXT", false},
		{"no digits", "LongFileName.txt", "LONGFI~.TXT", false},
		{"seven digits", "LongFileName.txt", "L~1234567.TXT", false},
		{"one name", "LONGFI~1.TXT", "LONGFI~1.TXT", false},
	} {
		assert.Equal(t, c.want, mayAlias(c.long, c.short), "%s: %q, %q", c.name, c.long, c.short)
	}
}

// TestShortAliasPairs pins that pairs are found among the names of one
// directory, a directory's names included, and not across directories.
func TestShortAliasPairs(t *testing.T) {
	pairs := shortAliasPairs(map[string]string{
		"/src/LongFileName.txt":  "LongFileName.txt",
		"/src/LONGFI~1.TXT":      "LONGFI~1.TXT",
		"/src/LongDirName/f.txt": "LongDirName/f.txt",
		"/src/longdi~1/g.txt":    "longdi~1/g.txt",
		"/src/a/LongOther.txt":   "a/LongOther.txt",
		"/src/b/LONGOT~1.TXT":    "b/LONGOT~1.TXT",
	})
	assert.Equal(t, [][2]storedName{
		{{"longdi~1", "/src/longdi~1/g.txt"}, {"LongDirName", "/src/LongDirName/f.txt"}},
		{{"LONGFI~1.TXT", "/src/LONGFI~1.TXT"}, {"LongFileName.txt", "/src/LongFileName.txt"}},
	}, pairs)
	assert.Empty(t, shortAliasPairs(map[string]string{"/src/x.txt": "x.txt"}))
}

// TestOutputCollisions_AShortNamePair pins #2071's refusal, before anything
// is written, on a destination that makes 8.3 short names, naming both
// stored files, and that the destination is asked only of a pair.
func TestOutputCollisions_AShortNamePair(t *testing.T) {
	dest := t.TempDir()
	m := &Manifest{SourcePath: "/src", Files: []FileEntry{{Path: "/src/LongFileName.txt"}, {Path: "/src/LONGFI~1.TXT"},
		{Path: "/src/other.txt"}}}
	entries := []*FileEntry{&m.Files[0], &m.Files[1], &m.Files[2]}
	asked := 0
	probe := func(makes bool) func() (bool, error) {
		return func() (bool, error) { asked++; return makes, nil }
	}
	se := NewSelectiveExtractor(m, nil, 0)
	_, _, err := se.outputCollisions(dest, entries, true, false, probe(true), assumedAnswers{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 output path collision(s)")
	assert.Contains(t, err.Error(), `/src/LONGFI~1.TXT and /src/LongFileName.txt restore under one name there, as `+
		`Windows opens "LONGFI~1.TXT" as the 8.3 short name of "LongFileName.txt"`)
	assert.Contains(t, err.Error(), "the destination volume makes 8.3 short names (Windows): restore on Linux or "+
		"macOS, or to a volume that makes none")
	assert.Equal(t, 1, asked)

	_, _, err = se.outputCollisions(dest, entries, true, false, probe(false), assumedAnswers{})
	assert.NoError(t, err, "a volume that makes no short names keeps them apart")
	asked = 0
	_, _, err = se.outputCollisions(dest, entries[1:], true, false, probe(true), assumedAnswers{})
	assert.NoError(t, err)
	assert.Zero(t, asked, "no pair, no probe")
}

// TestOutputCollisions_TheRestoresOwnTemporaryFiles pins the #2093 review's
// L1, on every platform: a stored name of the alias form the restore's own
// temporary files get, CARGOS~N.TMP, or CA????~N.TMP past four, is refused
// before anything is written, in each directory a file is restored to and at
// the top, where a member with copies waits. A file with no checksum of its
// own waits as one until its chunk is proven (#978), and a file of that name
// committed meanwhile replaced it through its alias.
func TestOutputCollisions_TheRestoresOwnTemporaryFiles(t *testing.T) {
	const temps = "restores under a name of the restore's own temporary files there, as Windows opens %q as the 8.3 " +
		"short name of one (.cargoship-restore-<hex>.tmp)"
	for _, c := range []struct {
		name  string
		paths []string
		short string // the name refused, or "" when none is
	}{
		{"~1, at the top", []string{"/src/CARGOS~1.TMP"}, "CARGOS~1.TMP"},
		{"~4, in lower case, beside another file", []string{"/src/d/cargos~4.tmp", "/src/d/x.txt"}, "cargos~4.tmp"},
		{"a longer number", []string{"/src/d/CARGO~12.TMP"}, "CARGO~12.TMP"},
		{"the hashed form", []string{"/src/d/CA1A2B~1.TMP"}, "CA1A2B~1.TMP"},
		{"a directory of that name at the top, where a member with copies waits", []string{"/src/CARGOS~1.TMP/x.txt"},
			"CARGOS~1.TMP"},
		{"a directory of that name where a file is restored", []string{"/src/d/CARGOS~1.TMP/x.txt", "/src/d/y.txt"},
			"CARGOS~1.TMP"},
		{"another extension", []string{"/src/d/CARGOS~1.TXT"}, ""},
		{"another base", []string{"/src/d/CARGOX~1.TMP"}, ""},
		{"a directory that holds only directories", []string{"/src/d/CARGOS~1.TMP/x.txt"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &Manifest{SourcePath: "/src"}
			for _, p := range c.paths {
				m.Files = append(m.Files, FileEntry{Path: p})
			}
			var entries []*FileEntry
			for i := range m.Files {
				entries = append(entries, &m.Files[i])
			}
			asked := 0
			probe := func(makes bool) func() (bool, error) {
				return func() (bool, error) { asked++; return makes, nil }
			}
			se := NewSelectiveExtractor(m, nil, 0)
			_, _, err := se.outputCollisions(t.TempDir(), entries, true, false, probe(true), assumedAnswers{})
			if c.short == "" {
				assert.NoError(t, err)
				assert.Zero(t, asked, "no pair, no probe")
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "1 output path collision(s)")
			assert.Contains(t, err.Error(), c.paths[0]+" "+fmt.Sprintf(temps, c.short))
			assert.Contains(t, err.Error(), "the destination volume makes 8.3 short names (Windows)")
			assert.Equal(t, 1, asked)

			_, _, err = se.outputCollisions(t.TempDir(), entries, true, false, probe(false), assumedAnswers{})
			assert.NoError(t, err, "a volume that makes no short names gives the temporary files none")
		})
	}
}

// TestAliasedTarget_TheFileOfThatName pins that step 3 refuses nothing a
// name opens as itself, on any platform: a file or directory of that name
// is replaced, or written into, as any is, and a name that opens nothing is
// written. Each directory it looks in is read once (#2093 review, L2).
func TestAliasedTarget_TheFileOfThatName(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	// Each dirNames reads the destination as a restore finds it, before it
	// writes anything (aliasedTargets).
	names := newDirNames(root)
	assert.NoError(t, names.aliasedTarget("LONGFI~1.TXT"), "nothing there")
	assert.NoError(t, names.aliasedTarget("LONGDI~1/a.txt"), "nothing there, nor under it")
	assert.Zero(t, names.reads, "a name that opens nothing isn't looked for")

	require.NoError(t, root.WriteFile("LONGFI~1.TXT", []byte("x"), 0o600))
	require.NoError(t, root.Mkdir("d", 0o700))
	require.NoError(t, root.WriteFile("d/LONGFI~1.TXT", []byte("x"), 0o600))
	require.NoError(t, root.Mkdir("LONGDI~1", 0o700))
	require.NoError(t, root.WriteFile("LONGDI~1/a.txt", []byte("x"), 0o600))
	names = newDirNames(root)
	assert.NoError(t, names.aliasedTarget("LONGFI~1.TXT"), "the file of that name")
	assert.NoError(t, names.aliasedTarget("longfi~1.txt"), "in another case")
	assert.NoError(t, names.aliasedTarget("d/LONGFI~1.TXT"), "in a directory")
	assert.NoError(t, names.aliasedTarget("LONGDI~1/a.txt"), "under the directory of that name")
	assert.NoError(t, names.aliasedTarget("LONGDI~1/LONGFI~2.TXT"), "a new file under it")
	assert.Equal(t, 2, names.reads, "the destination and d, each once")

	// A tree copied off a FAT volume: many names of the form in a
	// directory, which is read once, not once a name.
	require.NoError(t, root.Mkdir("fat", 0o700))
	for i := range 50 {
		require.NoError(t, root.WriteFile(fmt.Sprintf("fat/FILE~%d.TXT", i+1), []byte("x"), 0o600))
	}
	names = newDirNames(root)
	for i := range 50 {
		assert.NoError(t, names.aliasedTarget(fmt.Sprintf("fat/FILE~%d.TXT", i+1)))
	}
	assert.Equal(t, 1, names.reads, "the directory is read once")
}

// TestAliasedTargets_OnlyWhereShortNamesAre pins #2093 review's L2: step 3
// asks nothing off Windows (no probe), nor of a volume the probe finds makes
// no short names, nor probes for a restore with no name of the alias form.
func TestAliasedTargets_OnlyWhereShortNamesAre(t *testing.T) {
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	m := &Manifest{Version: ManifestVersion, SourcePath: "/src", Files: []FileEntry{{Path: "/src/LONGFI~1.TXT"},
		{Path: "/src/plain.txt"}}}
	se := NewSelectiveExtractor(m, &mockS3Client{}, 0)
	entries := []*FileEntry{&m.Files[0], &m.Files[1]}
	asked := 0
	probe := func(makes bool) func() (bool, error) { return func() (bool, error) { asked++; return makes, nil } }

	assert.Nil(t, se.aliasedTargets(root, dest, entries, nil), "off Windows")
	assert.Nil(t, se.aliasedTargets(root, dest, entries[1:], probe(true)), "no name of the form")
	assert.Zero(t, asked, "and no probe")
	// #2105: it runs before the existing-file policy, so no entry is
	// skipped yet; a target the manifest doesn't hold has no entry.
	assert.Nil(t, se.aliasedTargets(root, dest, []*FileEntry{nil, &m.Files[1]}, probe(true)), "no entry")
	assert.Zero(t, asked)
	assert.Nil(t, se.aliasedTargets(root, dest, entries, probe(false)), "a volume that makes none")
	assert.Equal(t, 1, asked)
	if runtime.GOOS != "windows" {
		assert.Nil(t, shortNamesProbe(root, dest, io.Discard), "only Windows probes")
	}
}

// TestBatchRestore_AGenuineShortNameIsOverwritten pins the other direction
// of #2071 step 3, on every platform: under --overwrite, a file really named
// LONGFI~1.TXT at the destination, not another file's alias, is replaced by
// the stored LONGFI~1.TXT, as any file is. Step 3 compares the directory's
// names, so it refuses only a name that opens a file of another name.
func TestBatchRestore_AGenuineShortNameIsOverwritten(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files:  []FileEntry{{Path: "/src/LONGFI~1.TXT", Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
	dest := t.TempDir()
	there := filepath.Join(dest, "LONGFI~1.TXT")
	require.NoError(t, os.WriteFile(there, []byte("the file there"), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	stats, err := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingOverwrite).BatchRestore(ctx,
		[]string{"/src/LONGFI~1.TXT"}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
	assert.Zero(t, stats.Failed)
	got, rerr := os.ReadFile(there)
	require.NoError(t, rerr)
	assert.Len(t, got, 128, "the stored file replaced it")
}
