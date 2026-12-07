package pipeline

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestScan_EveryFileItFindsHasAnIdentity pins the third item of the #1732
// security review's round 3. On Windows the scan read an identity by opening
// the path again, and recorded none when that open failed, and the open then
// skipped the check. The identity is read in the directory the scan holds
// open now, and a file it can't be read for is skipped when gone, or fails
// the scan; no file is emitted without one.
func TestScan_EveryFileItFindsHasAnIdentity(t *testing.T) {
	src := t.TempDir()
	for _, rel := range []string{"a.txt", "d/b.txt", "d/e/c.dat"} {
		path := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte("cargoship-test 1732 "+rel+"\n"), 0o600))
	}
	found := scan1732(t, src, nil)
	require.Len(t, found, 3)
	for rel, file := range found {
		assert.NotEmpty(t, scannedID(file), "%s has an identity", rel)
	}
}

// scan1732 scans src with the scanner, calling visited (if set) with each
// path the walk has visited, and returns the files it found, by their paths
// relative to src.
func scan1732(t *testing.T, src string, visited func(path string)) map[string]chunking.File {
	t.Helper()
	found := map[string]chunking.File{}
	_ = captureStderr(t, func() {
		output := make(chan *Job, 10)
		s, err := NewScannerStage(&ScannerConfig{RootPath: src, Workers: 1}, output, nil)
		require.NoError(t, err)
		s.visited = visited
		require.NoError(t, s.Start(context.Background()))
		for job := range output {
			for _, f := range job.Chunk.Files {
				rel, err := filepath.Rel(src, filepath.FromSlash(f.Path))
				require.NoError(t, err)
				found[filepath.ToSlash(rel)] = f
			}
		}
		require.NoError(t, s.Stop())
	})
	return found
}

// TestScannerStage_TrailError pins what the walk does with a path whose
// directory it couldn't open, or whose identity it couldn't read (#1732
// review round 3): as walkError does with one Walk couldn't stat.
func TestScannerStage_TrailError(t *testing.T) {
	root := filepath.Join("src")
	ioErr := errors.New("input/output error")
	for _, tc := range []struct {
		name  string
		path  string
		isDir bool
		err   error
		want  error // nil: skipped
		links int64
	}{
		{"the root is always an error", root, true, fs.ErrNotExist, fs.ErrNotExist, 0},
		{"a directory gone is skipped", filepath.Join(root, "d"), true, &fs.PathError{Op: "openat", Path: "d", Err: fs.ErrNotExist}, filepath.SkipDir, 0},
		{"a directory no longer one is skipped", filepath.Join(root, "d"), true, errNoLongerDir, filepath.SkipDir, 0},
		{"a directory now a link is skipped as a link", filepath.Join(root, "d"), true, errNowLink, filepath.SkipDir, 1},
		{"a file gone is skipped", filepath.Join(root, "f"), false, fs.ErrNotExist, nil, 0},
		{"anything else fails the walk", filepath.Join(root, "f"), false, ioErr, ioErr, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &ScannerStage{config: &ScannerConfig{}}
			var got error
			_ = captureStderr(t, func() { got = s.trailError(root, tc.path, tc.isDir, tc.err) })
			if tc.want == nil {
				assert.NoError(t, got)
			} else {
				assert.ErrorIs(t, got, tc.want)
			}
			assert.Equal(t, tc.links, s.SkippedSymlinks())
		})
	}
}
