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

// TestGenerateDVCFiles_RefusesTwoFilesThatShareASidecar pins #2413: on an
// output directory that ignores case, Data.csv's and data.csv's .dvc files
// are one file. The export wrote Data.csv.dvc, then found it at data.csv.dvc
// and kept it as an existing .dvc file, so data.csv had none and the export
// exited 0; with --force, data.csv's replaced Data.csv's. It is now refused
// before anything is written, naming both files, as a restore compares its
// output names (#2192).
func TestGenerateDVCFiles_RefusesTwoFilesThatShareASidecar(t *testing.T) {
	for _, tc := range []struct {
		name       string
		paths      []string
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
			want: []string{"/src/caf\u00e9.txt and /src/cafe\u0301.txt", "ignores Unicode normalization (NFC/NFD)"},
		},
		{
			name: "three names that differ in case", paths: []string{"/src/Data.csv", "/src/data.csv", "/src/DATA.csv"},
			fold: answers(true, nil), norm: answers(false, nil),
			want: []string{"2 pair(s) of files", "/src/Data.csv and /src/data.csv", "/src/Data.csv and /src/DATA.csv"},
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
				opts := &DVCGenerateOptions{Overwrite: force, OnSkip: func(string) { kept++ },
					caseProbe: tc.fold, normProbe: tc.norm}
				n, err := sharedSidecarManifest(tc.paths...).GenerateDVCFiles(dir, opts)
				require.Error(t, err, "wrote %d and kept %d", n, kept)
				for _, want := range tc.want {
					assert.Contains(t, err.Error(), want)
				}
				assert.Contains(t, err.Error(), "export to a directory on a volume that tells these names apart")
				assert.Zero(t, n, "nothing is written")
				assert.Zero(t, kept, "and nothing counted kept")
				assert.Empty(t, dvcFilesIn(t, dir))
			})
		}
	}

	t.Run("names the output directory tells apart", func(t *testing.T) {
		dir := t.TempDir()
		if destIgnoresCase(t, dir) {
			t.Skip("the temp directory ignores case, so both can't be written here")
		}
		opts := &DVCGenerateOptions{caseProbe: answers(false, nil), normProbe: answers(false, nil)}
		n, err := sharedSidecarManifest("/src/Data.csv", "/src/data.csv").GenerateDVCFiles(dir, opts)
		require.NoError(t, err)
		assert.Equal(t, 2, n)
		assert.ElementsMatch(t, []string{"Data.csv.dvc", "data.csv.dvc"}, dvcFilesIn(t, dir))
	})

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

// TestGenerateDVCFiles_SharedSidecarOnThisDisk is #2413 on the disk the
// test runs on, as the probes see it: refused where it ignores case (the
// macOS default), both written where it doesn't (Linux's).
func TestGenerateDVCFiles_SharedSidecarOnThisDisk(t *testing.T) {
	dir := t.TempDir()
	kept := 0
	n, err := sharedSidecarManifest("/src/Data.csv", "/src/data.csv").GenerateDVCFiles(dir,
		&DVCGenerateOptions{OnSkip: func(string) { kept++ }})
	if !destIgnoresCase(t, dir) {
		require.NoError(t, err)
		assert.Equal(t, 2, n)
		return
	}
	require.Error(t, err, "wrote %d and kept %d", n, kept)
	assert.Contains(t, err.Error(), "/src/Data.csv and /src/data.csv (Data.csv.dvc and data.csv.dvc are one file there)")
	assert.Contains(t, err.Error(), "ignores case")
	assert.Zero(t, kept)
	assert.Empty(t, dvcFilesIn(t, dir))
}
