package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScanLocalTree_LeavesOutAStoppedRestoresTemporaryFiles pins #2660 for
// the scan sync's delta (and ghostship's cycles, and resume's checks) work
// from. Its rule is the pipeline scanner's: a file it listed that the
// pipeline leaves out would be new to the delta each run, and never stored.
func TestScanLocalTree_LeavesOutAStoppedRestoresTemporaryFiles(t *testing.T) {
	temps := []string{
		".cargoship-restore-0123456789abcdef01234567.tmp",
		"sub/.cargoship-restore-89abcdef0123456789abcdef.tmp",
	}
	kept := []string{
		"keep.txt",
		".cargoship-restore-0123456789abcdef0123456.tmp",   // 23 hex digits
		".cargoship-restore-ABCDEF0123456789ABCDEF01.tmp",  // upper case
		".cargoship-restore-0123456789abcdef01234567.part", // another suffix
		".cargoship-restore-fedcba9876543210fedcba98.tmp/inner.txt",
	}
	root := t.TempDir()
	for _, n := range append(append([]string{}, temps...), kept...) {
		p := filepath.Join(root, filepath.FromSlash(n))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test 2660\n"), 0o600))
	}

	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	var got []string
	for _, f := range tree.Files {
		got = append(got, filepath.ToSlash(f.Path))
	}
	assert.ElementsMatch(t, kept, got)

	// Each recorded, by its absolute path, for the caller to name.
	var left []string
	for _, p := range tree.RestoreTemps {
		rel, err := filepath.Rel(tree.Root, p)
		require.NoError(t, err)
		left = append(left, filepath.ToSlash(rel))
	}
	assert.ElementsMatch(t, temps, left)
	assert.Zero(t, tree.Symlinks+tree.NonRegular, "they aren't counted as entries that aren't regular files")
}

// TestIsRestoreTempName pins the exact form #2660 leaves out, and that every
// name a restore writes a file to is of it.
func TestIsRestoreTempName(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{".cargoship-restore-0123456789abcdef01234567.tmp", true},
		{".cargoship-restore-000000000000000000000000.tmp", true},
		{".cargoship-restore-ffffffffffffffffffffffff.tmp", true},
		{".cargoship-restore-0123456789abcdef0123456.tmp", false},   // 23 hex digits
		{".cargoship-restore-0123456789abcdef012345678.tmp", false}, // 25
		{".cargoship-restore-0123456789ABCDEF01234567.tmp", false},  // upper case
		{".cargoship-restore-0123456789abcdef0123456g.tmp", false},  // not hex
		{".cargoship-restore-0123456789abcdef01234567.part", false}, // another suffix
		{".cargoship-restore-0123456789abcdef01234567.TMP", false},
		{".cargoship-restore-0123456789abcdef01234567.tmp.1", false},
		{".cargoship-restore-0123456789abcdef01234567", false},
		{"cargoship-restore-0123456789abcdef01234567.tmp", false}, // no leading dot
		{"x.cargoship-restore-0123456789abcdef01234567.tmp", false},
		{".cargoship-restore-member", false},
		{".cargoship-restore-probe-0123456789abcdef01234567.tmp", true}, // the short-name probe's (#2888)
		{".cargoship-restore-.tmp", false},
		{"sub/.cargoship-restore-0123456789abcdef01234567.tmp", false}, // a base name only
		{"", false},
	} {
		assert.Equal(t, tc.want, IsRestoreTempName(tc.name), tc.name)
	}

	// The names the restore's writers make, by the same construction.
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	a, err := createAtomic(root, "file.txt", 0o644)
	require.NoError(t, err)
	assert.True(t, IsRestoreTempName(filepath.Base(a.tmp)), a.tmp)
	require.NoError(t, a.f.Close())
	assert.True(t, IsRestoreTempName(restoreTempName), restoreTempName)
}

// TestLocalTree_RestoreTempOnlyTreeHasNothingToUpload pins #2660 review for
// the delta scan: a source holding only a stopped restore's temporary files
// has nothing to upload, as a tree of links has (#1239), and sync and a
// fleet cycle refuse it. They read it as an empty source: "no changes", or
// with an empty source allowed and delete tracking, every file deleted.
func TestLocalTree_RestoreTempOnlyTreeHasNothingToUpload(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{".cargoship-restore-0123456789abcdef01234567.tmp", "sub/.cargoship-restore-89abcdef0123456789abcdef.tmp"} {
		p := filepath.Join(root, filepath.FromSlash(n))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test 2660\n"), 0o600))
	}
	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	err = tree.NothingToUpload(root)
	var nothing *NothingToUploadError
	require.ErrorAs(t, err, &nothing)
	assert.Equal(t, int64(2), nothing.RestoreTemps)
	assert.Contains(t, err.Error(), "nothing to upload: 2 temporary files of a stopped restore or download skipped, and "+
		root+" holds nothing else")

	// Excluded, they are an empty tree, as an excluded link is.
	tree, err = ScanLocalTree(root, []string{".cargoship-restore-*"})
	require.NoError(t, err)
	assert.NoError(t, tree.NothingToUpload(root))
}
