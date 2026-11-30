package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestScanner_EmitsSlashPaths pins the write side of #1047. The scan's paths are
// what the tar member names and the manifest's file paths are made of, and on
// Windows they held backslashes: restored on Unix, "sub\a.txt" became one flat
// file with a backslash in its name. The scanner now emits them in slash form.
// filepath.ToSlash changes nothing on Unix, where a backslash is an ordinary
// name character, so this test can only fail on Windows.
func TestScanner_EmitsSlashPaths(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "sub", "deeper", "a.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(nested), 0o750))
	require.NoError(t, os.WriteFile(nested, []byte("cargoship-test slash names\n"), 0o600))

	output := make(chan *Job)
	s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 1}, output, nil)
	require.NoError(t, err)
	require.NoError(t, s.Start(context.Background()))
	var paths, dirs []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for job := range output {
			for _, f := range job.Chunk.Files {
				paths = append(paths, f.Path)
				dirs = append(dirs, f.Directory)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the scanner never closed its output")
	}
	require.NoError(t, s.Stop())
	require.NoError(t, s.Error())
	sort.Strings(paths)
	assert.Equal(t, []string{filepath.ToSlash(nested)}, paths, "scanned paths must be in slash form")
	assert.Equal(t, []string{filepath.ToSlash(filepath.Dir(nested))}, dirs, "scanned directories must be in slash form")
}

// TestArchiver_TarNamesUseSlashes pins the tar side of #1047: a member is named
// in slash form even when the chunk carries an OS-native path, as on Windows.
func TestArchiver_TarNamesUseSlashes(t *testing.T) {
	dir := t.TempDir()
	native := filepath.Join(dir, "sub", "b.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(native), 0o750))
	require.NoError(t, os.WriteFile(native, []byte("cargoship-test tar names\n"), 0o600))
	info, err := os.Stat(native)
	require.NoError(t, err)

	_, got := archiveFiles(t, dir, []chunking.File{{Path: native, Size: info.Size(), ModTime: info.ModTime()}})
	names := make([]string, 0, len(got))
	for name := range got {
		names = append(names, name)
	}
	assert.Equal(t, []string{filepath.ToSlash(native)}, names, "tar member names must be in slash form")
}
