package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// restoreTemps2660 are names of the exact form a stopped restore leaves:
// ".cargoship-restore-", 24 lower-case hex digits, ".tmp".
var restoreTemps2660 = []string{
	".cargoship-restore-0123456789abcdef01234567.tmp",
	"sub/.cargoship-restore-89abcdef0123456789abcdef.tmp",
}

// nearMisses2660 are names close to a restore's temporary file that aren't
// one, so they are backed up as any file is. The last is a file under a
// directory that has the exact name: the rule is of files. No two fold to one
// name, as a case-insensitive file system would make them.
var nearMisses2660 = []string{
	"keep.txt",
	".cargoship-restore-0123456789abcdef0123456.tmp",    // 23 hex digits
	".cargoship-restore-0123456789abcdef012345678.tmp",  // 25
	".cargoship-restore-ABCDEF0123456789ABCDEF01.tmp",   // upper case
	".cargoship-restore-0123456789abcdef0123456g.tmp",   // not hex
	".cargoship-restore-0123456789abcdef01234567.part",  // another suffix
	".cargoship-restore-0123456789abcdef01234567.tmp.1", // and more after it
	"cargoship-restore-0123456789abcdef01234567.tmp",    // no leading dot
	".cargoship-restore-member",                         // createAtomic's probe-like names
	".cargoship-restore-fedcba9876543210fedcba98.tmp/inner.txt",
}

// writeTree2660 writes each name under a new root, and returns the root.
func writeTree2660(t *testing.T, names ...[]string) string {
	t.Helper()
	root := t.TempDir()
	for _, list := range names {
		for _, n := range list {
			p := filepath.Join(root, filepath.FromSlash(n))
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte("cargoship-test 2660 "+n+"\n"), 0o600))
		}
	}
	return root
}

// scanned2660 runs the pipeline's scanner over root and returns the paths it
// chunked, relative to root in slash form.
func scanned2660(t *testing.T, root string) (*ScannerStage, []string) {
	t.Helper()
	output := make(chan *Job, 64)
	s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 2}, output, nil)
	require.NoError(t, err)
	require.NoError(t, s.Start(context.Background()))
	var got []string
	for job := range output {
		for _, f := range job.Chunk.Files {
			rel, err := filepath.Rel(root, f.Path)
			require.NoError(t, err)
			got = append(got, filepath.ToSlash(rel))
		}
	}
	require.NoError(t, s.Stop())
	require.NoError(t, s.Error())
	return s, got
}

// TestScanner_LeavesOutAStoppedRestoresTemporaryFiles pins #2660: a restore
// or download stopped before v0.55.0 left full-size
// .cargoship-restore-<24 hex>.tmp files in its destination, and upload's
// scanner backed them up as source files, so a later upload or sync of that
// directory stored them and billed for them. Only the exact form is left
// out; a name that only looks like one is backed up.
func TestScanner_LeavesOutAStoppedRestoresTemporaryFiles(t *testing.T) {
	root := writeTree2660(t, restoreTemps2660, nearMisses2660)
	s, got := scanned2660(t, root)
	assert.ElementsMatch(t, nearMisses2660, got, "the scan leaves out exactly the restore's temporary files")
	assert.Equal(t, int64(len(restoreTemps2660)), s.SkippedRestoreTemps())
	assert.Zero(t, s.SkippedSymlinks()+s.SkippedNonRegular())

	// The workload estimate counts what the scan stores, by its rule.
	files, _, err := EstimateWorkload(context.Background(), root)
	require.NoError(t, err)
	assert.Equal(t, int64(len(nearMisses2660)), files)
	include := append(append([]string{}, restoreTemps2660...), nearMisses2660...)
	for i := range include {
		include[i] = filepath.FromSlash(include[i])
	}
	files, _, err = estimateIncluded(context.Background(), root, include)
	require.NoError(t, err)
	assert.Equal(t, int64(len(nearMisses2660)), files)
}

// TestScanner_LeavesOutARestoresTemporaryFileInTheIncludeList pins #2660 for
// a scan of a change set: a temporary file the list names, as a resumed
// upload's planned before v0.55.0 can, is left out, named and counted, and a
// file the list doesn't name isn't.
func TestScanner_LeavesOutARestoresTemporaryFileInTheIncludeList(t *testing.T) {
	root := writeTree2660(t, restoreTemps2660, []string{"keep.txt", "other.txt"})
	output := make(chan *Job, 64)
	s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 2,
		IncludeOnlyFiles: []string{"keep.txt", filepath.FromSlash(restoreTemps2660[0])}}, output, nil)
	require.NoError(t, err)
	require.NoError(t, s.Start(context.Background()))
	var got []string
	for job := range output {
		for _, f := range job.Chunk.Files {
			got = append(got, filepath.Base(f.Path))
		}
	}
	require.NoError(t, s.Stop())
	require.NoError(t, s.Error())
	assert.Equal(t, []string{"keep.txt"}, got)
	assert.Equal(t, int64(1), s.SkippedRestoreTemps(), "the one the list names")
}

// TestIncrementalScan_LeavesOutAStoppedRestoresTemporaryFiles pins #2660 for
// upload --incremental, whose change set FilterFiles works out: a temporary
// file in it would make a version of nothing, as the pipeline leaves it out.
func TestIncrementalScan_LeavesOutAStoppedRestoresTemporaryFiles(t *testing.T) {
	root := writeTree2660(t, restoreTemps2660, nearMisses2660)
	sc, err := NewIncrementalScanner(&manifest.Manifest{}, "")
	require.NoError(t, err)
	got, err := sc.FilterFiles(root)
	require.NoError(t, err)
	for i := range got {
		got[i] = filepath.ToSlash(got[i])
	}
	assert.ElementsMatch(t, nearMisses2660, got)

	var left []string
	for _, p := range sc.RestoreTemps() {
		rel, err := filepath.Rel(root, p)
		require.NoError(t, err)
		left = append(left, filepath.ToSlash(rel))
	}
	assert.ElementsMatch(t, restoreTemps2660, left, "each recorded, for the caller to name")
	assert.Empty(t, sc.NotRegular())
}

// TestOversizeDirectFile_SkipsARestoresTemporaryFile pins #2660 for direct
// mode's size check, which walks the tree the scan stores: a restore's
// temporary file over 5 GiB, which the scan leaves out, didn't make an
// automatic choice of direct mode fall back to chunks, or fail an explicit
// one.
func TestOversizeDirectFile_SkipsARestoresTemporaryFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a sparse file over 5 GiB")
	}
	root := writeTree2660(t, []string{"keep.txt"})
	big := filepath.Join(root, restoreTemps2660[0])
	f, err := os.Create(big)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(MaxSinglePutSize+1)) // sparse
	require.NoError(t, f.Close())

	found, _, err := oversizeDirectFile(root, &PipelineConfig{})
	require.NoError(t, err)
	assert.Empty(t, found, "the restore's temporary file isn't stored, so its size doesn't count")
}

// TestScanner_RestoreTempOnlyTreeHasNothingToUpload pins #2660 review: a
// source whose every entry is a stopped restore's temporary file was named,
// and scanned as an empty success, so upload wrote a manifest of no files
// and exited 0, the shape #1239 refuses for a tree of links. It fails with a
// nothing-to-upload error now that counts them, alone or beside a link, and
// a full walk only, as #1239's: a change set's walk says nothing of the
// tree's other files.
func TestScanner_RestoreTempOnlyTreeHasNothingToUpload(t *testing.T) {
	root := writeTree2660(t, restoreTemps2660)
	var got []string
	var scanErr error
	var s *ScannerStage
	stderr := captureStderr(t, func() {
		got, scanErr = scanTree(t, &ScannerConfig{RootPath: root, Workers: 2}, &s)
	})
	assert.Empty(t, got)
	require.Error(t, scanErr, "a tree of a restore's temporary files only must not scan as an empty success")
	var nothing *manifest.NothingToUploadError
	require.ErrorAs(t, scanErr, &nothing)
	assert.Equal(t, int64(2), nothing.RestoreTemps)
	assert.Zero(t, nothing.Symlinks+nothing.NonRegular)
	assert.Contains(t, scanErr.Error(), "nothing to upload: 2 temporary files of a stopped restore or download skipped")
	assert.Contains(t, scanErr.Error(), "rename one that is yours to back it up")
	assert.NotContains(t, scanErr.Error(), "holds no regular files", "they are regular files")
	for _, n := range restoreTemps2660 {
		assert.Contains(t, stderr, filepath.Base(n), "each is named")
	}

	t.Run("beside a link", func(t *testing.T) {
		skipWithoutSymlinks(t)
		root := writeTree2660(t, restoreTemps2660[:1])
		require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), filepath.Join(root, "link")))
		var scanErr error
		_ = captureStderr(t, func() { _, scanErr = scanTree(t, &ScannerConfig{RootPath: root, Workers: 2}) })
		require.ErrorAs(t, scanErr, &nothing)
		assert.Contains(t, scanErr.Error(),
			"nothing to upload: 1 symbolic link and 1 temporary file of a stopped restore or download skipped")
		assert.Contains(t, scanErr.Error(), "does not follow symbolic links")
	})

	t.Run("a change set's walk", func(t *testing.T) {
		root := writeTree2660(t, restoreTemps2660, []string{"keep.txt"})
		var scanErr error
		_ = captureStderr(t, func() {
			_, scanErr = scanTree(t, &ScannerConfig{RootPath: root, Workers: 2,
				IncludeOnlyFiles: []string{filepath.FromSlash(restoreTemps2660[0])}})
		})
		assert.NoError(t, scanErr, "the walk of a change set sees only the set")
	})
}
