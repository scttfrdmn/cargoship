package manifest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sharedSidecarManifest is a version of /src holding files at paths, each
// with an MD5, as one upload records them.
func sharedSidecarManifest(paths ...string) *Manifest {
	m := makeTestManifest(nil)
	m.SourcePath = "/src"
	for _, p := range paths {
		m.Files = append(m.Files, FileEntry{Path: p, Size: 3, ContentHash: "acbd18db4cc2f85cedef654fccc4a4d8",
			S3Key: "uploads/test-upload/shard-0/chunk-0.tar.zst"})
	}
	return m
}

// answers is a probe of the output directory that answers yes, with why the
// answer is assumed, if anything.
func answers(yes bool, assumed error) func(*os.Root) (bool, error) {
	return func(*os.Root) (bool, error) { return yes, assumed }
}

// dvcFilesIn is every .dvc file under dir, relative to it.
func dvcFilesIn(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && filepath.Ext(p) == ".dvc" {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	}))
	return out
}

// filesIn is every name directly in dir: the .dvc files an export left, and
// any probe file it failed to remove (.cargoship-case-probe-*).
func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// TestGenerateDVCFiles_RefusesTwoFilesThatShareASidecar pins #2413: on an
// output directory that ignores case, Data.csv's and data.csv's .dvc files
// are one file. The export wrote Data.csv.dvc, then found it at data.csv.dvc
// and kept it as an existing .dvc file, so data.csv had none and the export
// exited 0; with --force, data.csv's replaced Data.csv's. It is now refused
// before anything is written, naming both files, as a restore compares its
// output names (#2192).
//
// The #2414 review: a pair whose two normalization forms fold alike (ǰ, and
// Greek ΐ) was refused as one Windows makes by dropping trailing dots and
// spaces. The reason is now the normalization; two names that print alike
// are spelled out; a pair from two versions says which is older; and the
// remedy names what works for such a pair too.
func TestGenerateDVCFiles_RefusesTwoFilesThatShareASidecar(t *testing.T) {
	for _, tc := range []struct {
		name       string
		paths      []string
		depths     []int // each file's chain depth, when not all 0
		fold, norm func(*os.Root) (bool, error)
		want       []string
	}{
		{
			name: "names that differ in case", paths: []string{"/src/Data.csv", "/src/data.csv"},
			fold: answers(true, nil), norm: answers(false, nil),
			want: []string{"refusing to write .dvc files to ", "1 pair(s) of files",
				"/src/Data.csv and /src/data.csv (Data.csv.dvc and data.csv.dvc are one file there)",
				"the output directory's file system ignores case", "#2413"},
		},
		{
			name: "directories that differ in case", paths: []string{"/src/Sub/a.txt", "/src/sub/A.txt"},
			fold: answers(true, nil), norm: answers(true, nil),
			want: []string{"/src/Sub/a.txt and /src/sub/A.txt (Sub/a.txt.dvc and sub/A.txt.dvc are one file there)", "ignores case"},
		},
		{
			name: "names that differ in Unicode normalization", paths: []string{"/src/caf\u00e9.txt", "/src/cafe\u0301.txt"},
			fold: answers(false, nil), norm: answers(true, nil),
			want: []string{"/src/caf\u00e9.txt and /src/cafe\u0301.txt, spelled \"/src/caf\\u00e9.txt\" and \"/src/cafe\\u0301.txt\"",
				"ignores Unicode normalization (NFC/NFD)"},
		},
		{
			name: "a name whose two forms fold alike (U+01F0)", paths: []string{"/src/\u01f0.txt", "/src/j\u030c.txt"},
			fold: answers(true, nil), norm: answers(true, nil),
			want: []string{"spelled \"/src/\\u01f0.txt\" and \"/src/j\\u030c.txt\"",
				"as the output directory's file system ignores Unicode normalization (NFC/NFD), so"},
		},
		{
			name: "Greek iota with dialytika and tonos in both forms", paths: []string{"/src/\u0390.txt", "/src/\u03b9\u0308\u0301.txt"},
			fold: answers(true, nil), norm: answers(true, nil),
			want: []string{"as the output directory's file system ignores Unicode normalization (NFC/NFD), so"},
		},
		{
			name: "three names that differ in case", paths: []string{"/src/Data.csv", "/src/data.csv", "/src/DATA.csv"},
			fold: answers(true, nil), norm: answers(false, nil),
			want: []string{"2 pair(s) of files", "/src/Data.csv and /src/data.csv", "/src/Data.csv and /src/DATA.csv"},
		},
		{
			name: "a rename across versions", paths: []string{"/src/\u00e4.csv", "/src/\u00c4.csv"}, depths: []int{0, 1},
			fold: answers(true, nil), norm: answers(true, nil),
			want: []string{"/src/\u00c4.csv (older) and /src/\u00e4.csv (newer)",
				"a pair marked older and newer is an older version's name and a newer one's"},
		},
		{
			name: "a probe that failed", paths: []string{"/src/Data.csv", "/src/data.csv"},
			fold: answers(true, errors.New("cargoship-test 2413: read-only")), norm: answers(false, nil),
			want: []string{"the output directory's file system is assumed to ignore case"},
		},
	} {
		for _, force := range []bool{false, true} {
			name := tc.name
			if force {
				name += ", with --force"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				kept := 0
				m := sharedSidecarManifest(tc.paths...)
				for i, d := range tc.depths {
					m.Files[i].chainDepth = d
				}
				opts := &DVCGenerateOptions{Overwrite: force, OnSkip: func(string) { kept++ },
					caseProbe: tc.fold, normProbe: tc.norm}
				n, err := m.GenerateDVCFiles(dir, opts)
				require.Error(t, err, "wrote %d and kept %d", n, kept)
				for _, want := range tc.want {
					assert.Contains(t, err.Error(), want)
				}
				assert.NotContains(t, err.Error(), "trailing dots", "no name here has any")
				assert.NotContains(t, err.Error(), "takes them as one name", "a named reason covers each pair")
				for _, want := range []string{"No .dvc file was written. Export to a directory on a volume that tells these names apart",
					"then upload a full version, with a plain upload (a new dataset) or sync --force"} {
					assert.Contains(t, err.Error(), want)
				}
				assert.Zero(t, n, "nothing is written")
				assert.Zero(t, kept, "and nothing counted kept")
				assert.Empty(t, dvcFilesIn(t, dir))
			})
		}
	}

	t.Run("names no folding makes one ask no probe", func(t *testing.T) {
		dir := t.TempDir()
		probe := func(*os.Root) (bool, error) {
			t.Error("the output directory was probed, though no two names could be one file")
			return true, nil
		}
		opts := &DVCGenerateOptions{caseProbe: probe, normProbe: probe}
		n, err := sharedSidecarManifest("/src/a.csv", "/src/b.csv", "/src/sub/a.csv").GenerateDVCFiles(dir, opts)
		require.NoError(t, err)
		assert.Equal(t, 3, n)
	})
}

// TestGenerateDVCFiles_WritesWhatTheOutputDirectoryTellsApart pins the
// other side of #2413 (#2414 review): a pair the output directory keeps
// apart, as its probes answer, is not refused. The temp directory's own
// folding decides whether both are written or one is kept as the other's,
// so the export is checked for no refusal, and for each file written or
// kept.
func TestGenerateDVCFiles_WritesWhatTheOutputDirectoryTellsApart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		paths      []string
		fold, norm bool
	}{
		{"a volume that keeps case and normalization (ext4)", []string{"/src/Data.csv", "/src/data.csv"}, false, false},
		{"a case-sensitive APFS volume, names that differ in case", []string{"/src/Data.csv", "/src/data.csv"}, false, true},
		{"an NTFS volume, names that differ in normalization", []string{"/src/caf\u00e9.txt", "/src/cafe\u0301.txt"}, true, false},
		{"an NTFS volume, \u00df and ss", []string{"/src/stra\u00dfe.txt", "/src/strasse.txt"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			kept := 0
			opts := &DVCGenerateOptions{OnSkip: func(string) { kept++ },
				caseProbe: answers(tc.fold, nil), normProbe: answers(tc.norm, nil)}
			n, err := sharedSidecarManifest(tc.paths...).GenerateDVCFiles(dir, opts)
			require.NoError(t, err)
			assert.Equal(t, 2, n+kept, "wrote %d and kept %d", n, kept)
		})
	}
}

// TestSharedSidecarsError_SaysOnlyWhatHolds pins the #2414 review on
// Windows' paths, on any OS: a POSIX writer's a\b and a/b are one path there,
// which neither case, normalization nor trailing dots made. The refusal said
// it was Windows' trailing dots and spaces; it now says only that the output
// directory takes them as one name.
func TestSharedSidecarsError_SaysOnlyWhatHolds(t *testing.T) {
	out := filepath.Join("o", "a", "b.txt.dvc")
	pairs := [][2]dvcSidecar{{
		{entry: `/src/a\b.txt`, rel: `a\b.txt.dvc`, out: out},
		{entry: "/src/a/b.txt", rel: "a/b.txt.dvc", out: out},
	}}
	err := sharedSidecarsError("o", pairs, true, false, false, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "as the output directory's file system takes them as one name, so")
	assert.Contains(t, err.Error(), `/src/a\b.txt and /src/a/b.txt (a\b.txt.dvc and a/b.txt.dvc are one file there)`)
	for _, not := range []string{"trailing dots", "ignores case", "normalization", "spelled"} {
		assert.NotContains(t, err.Error(), not)
	}
}

// TestGenerateDVCFiles_SharedSidecarOnThisDisk is #2413 on the disk the
// test runs on, as the probes see it: refused where it ignores case (the
// macOS default), both written where it doesn't (Linux's). Either way the
// probes leave no file behind (#2414 review).
func TestGenerateDVCFiles_SharedSidecarOnThisDisk(t *testing.T) {
	dir := t.TempDir()
	ignoresCase := destIgnoresCase(t, dir)
	kept := 0
	n, err := sharedSidecarManifest("/src/Data.csv", "/src/data.csv").GenerateDVCFiles(dir,
		&DVCGenerateOptions{OnSkip: func(string) { kept++ }})
	if !ignoresCase {
		require.NoError(t, err)
		assert.Equal(t, 2, n)
		assert.ElementsMatch(t, []string{"Data.csv.dvc", "data.csv.dvc"}, filesIn(t, dir), "and no probe file")
		return
	}
	require.Error(t, err, "wrote %d and kept %d", n, kept)
	assert.Contains(t, err.Error(), "/src/Data.csv and /src/data.csv (Data.csv.dvc and data.csv.dvc are one file there)")
	assert.Contains(t, err.Error(), "ignores case")
	assert.Zero(t, kept)
	assert.Empty(t, filesIn(t, dir), "no .dvc file, and no probe file")
}
