package manifest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkTree makes a tree of files regular files and links symlinks to a file
// outside it.
func linkTree(t *testing.T, links, files int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	target := filepath.Join(t.TempDir(), "target.txt")
	require.NoError(t, os.WriteFile(target, []byte("cargoship-test\n"), 0o600))
	root := t.TempDir()
	for i := 0; i < files; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("f%d.txt", i)), []byte("cargoship-test\n"), 0o600))
	}
	for i := 0; i < links; i++ {
		require.NoError(t, os.Symlink(target, filepath.Join(root, fmt.Sprintf("l%02d.txt", i))))
	}
	return root
}

// TestScanLocalTree_ReportsSkippedSymlinks: the delta scan records the symlinks
// it skips, so sync can name them (#1239). It used to drop them silently.
func TestScanLocalTree_ReportsSkippedSymlinks(t *testing.T) {
	root := linkTree(t, 2, 1)
	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	require.Len(t, tree.Files, 1)
	assert.Equal(t, int64(2), tree.Symlinks)
	assert.Zero(t, tree.NonRegular)
	require.Len(t, tree.Skipped, 2)
	for _, e := range tree.Skipped {
		assert.True(t, filepath.IsAbs(e.Path), e.Path)
		assert.Equal(t, "symbolic link (not followed)", e.Reason())
	}
	assert.NoError(t, tree.NothingToUpload(root), "a tree with a regular file has something to upload")
}

// TestScanLocalTree_CapsNamedEntries: past MaxNamedSkipped entries the scan
// only counts.
func TestScanLocalTree_CapsNamedEntries(t *testing.T) {
	root := linkTree(t, MaxNamedSkipped+5, 0)
	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(MaxNamedSkipped+5), tree.Symlinks)
	assert.Len(t, tree.Skipped, MaxNamedSkipped)
}

// TestScanLocalTree_ExcludedSymlinkIsNotCounted: an excluded entry was left out
// on purpose, so it is not reported.
func TestScanLocalTree_ExcludedSymlinkIsNotCounted(t *testing.T) {
	root := linkTree(t, 1, 0)
	tree, err := ScanLocalTree(root, []string{"l00.txt"})
	require.NoError(t, err)
	assert.Zero(t, tree.Symlinks)
	assert.Empty(t, tree.Skipped)
	assert.NoError(t, tree.NothingToUpload(root), "a tree emptied by exclusions is an empty tree")
}

// TestLocalTree_NothingToUpload covers the decision and the message.
func TestLocalTree_NothingToUpload(t *testing.T) {
	tests := []struct {
		name       string
		tree       LocalTree
		wantErr    bool
		wantPhrase string
	}{
		{name: "empty", tree: LocalTree{}},
		{name: "files", tree: LocalTree{Files: []FileInfo{{Path: "a"}}, Symlinks: 3}},
		{name: "one symlink", tree: LocalTree{Symlinks: 1}, wantErr: true,
			wantPhrase: "nothing to upload: 1 symbolic link skipped, and /src holds no regular files"},
		{name: "symlinks and a FIFO", tree: LocalTree{Symlinks: 4, NonRegular: 1}, wantErr: true,
			wantPhrase: "nothing to upload: 4 symbolic links and 1 non-regular file (FIFO, socket or device) skipped"},
		{name: "FIFOs", tree: LocalTree{NonRegular: 2}, wantErr: true,
			wantPhrase: "nothing to upload: 2 non-regular files (FIFOs, sockets or devices) skipped"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.tree.NothingToUpload("/src")
			if !tt.wantErr {
				assert.NoError(t, err)
				return
			}
			var nothing *NothingToUploadError
			require.True(t, errors.As(err, &nothing), "got %v", err)
			assert.Contains(t, err.Error(), tt.wantPhrase)
		})
	}
}

// TestSkippedEntry_Reason names a non-regular file's type.
func TestSkippedEntry_Reason(t *testing.T) {
	assert.Equal(t, "not a regular file (p---------)", SkippedEntry{Type: fs.ModeNamedPipe}.Reason())
}

// TestScanLocalTree_DirectoriesAreNotSkipped: subdirectories are walked, never
// recorded as skipped non-regular files. #1239's skip list counted every
// directory, so each sync warned "Skipping <dir>: not a regular file", and a
// source of only empty subdirectories failed sync and every ghostship cycle
// with "nothing to upload".
func TestScanLocalTree_DirectoriesAreNotSkipped(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "empty"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "b", "f.txt"), []byte("cargoship-test\n"), 0o600))

	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	require.Len(t, tree.Files, 1)
	assert.Zero(t, tree.NonRegular, "directories counted as non-regular files")
	assert.Empty(t, tree.Skipped, "directories reported as skipped")

	onlyDirs := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(onlyDirs, "x", "y"), 0o755))
	tree, err = ScanLocalTree(onlyDirs, nil)
	require.NoError(t, err)
	assert.Empty(t, tree.Skipped)
	assert.NoError(t, tree.NothingToUpload(onlyDirs), "a tree of empty directories is an empty tree, as for upload")
}

// TestScanLocalTree_SymlinkedRoot pins #1336: a source that is itself a
// symbolic link to a directory is skipped like any other link, as the upload
// scanner skips it, so sync and the ghostship cycle refuse it the way upload
// does. The walk didn't follow the root and skipped it as ".", so the scan saw
// nothing and sync reported everything up to date.
func TestScanLocalTree_SymlinkedRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	target := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(target, "a.txt"), []byte("cargoship-test\n"), 0o600))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, link))

	tree, err := ScanLocalTree(link, nil)
	require.NoError(t, err)
	assert.Empty(t, tree.Files, "a symbolic link is not followed, the root included")
	assert.Equal(t, int64(1), tree.Symlinks)
	require.Len(t, tree.Skipped, 1)
	assert.Equal(t, link, tree.Skipped[0].Path)
	var nothing *NothingToUploadError
	require.ErrorAs(t, tree.NothingToUpload(link), &nothing, "a symlinked root must not look like an empty tree")
}

// TestScanLocalTree_FileRoot: a source that is a regular file, not a
// directory, is refused. The walk skipped the root as ".", so a ghostship
// watch_paths entry naming a file reported no changes forever (#1336).
func TestScanLocalTree_FileRoot(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	require.NoError(t, os.WriteFile(f, []byte("cargoship-test\n"), 0o600))
	_, err := ScanLocalTree(f, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not a directory")
}
