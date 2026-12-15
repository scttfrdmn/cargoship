package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// seenNames records each name the scan's walk gives the pair check, and
// whether it was a directory.
type seenNames struct {
	mu    sync.Mutex
	names map[string]bool
}

func (s *seenNames) See(path string, dir bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.names == nil {
		s.names = make(map[string]bool)
	}
	s.names[path] = dir
	return false
}

// drainScan runs s's walk of root to its end and returns its error.
func drainScan(t *testing.T, s *ScannerStage, root string) error {
	t.Helper()
	files, errs := s.streamFiles(context.Background(), root)
	for range files {
	}
	return <-errs
}

// lockDir2297 makes dir unreadable for the test, and reports whether it is:
// a test run as root, or on Windows, reads it all the same.
func lockDir2297(t *testing.T, dir string) bool {
	t.Helper()
	if runtime.GOOS == "windows" {
		return false
	}
	require.NoError(t, os.Chmod(dir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	_, err := os.ReadDir(dir)
	return err != nil
}

// TestStreamFiles_EveryNameTheWalkListsReachesThePairCheck pins #2297's
// review, round 2, point 1. The scan gave the pair check only the
// callbacks with no error or no info, as filepath.WalkDir calls a directory
// it can't read back twice. filepath.Walk reads a directory's names before
// its callback, and calls back once for one it can't read, with its info
// and the error: the name of an unreadable directory, excluded so the scan
// goes on (#705), never reached the check. Below a root that ignores case,
// vol/Private unreadable beside the file vol/private recorded that the
// source ignores case there, and the version's vol/private hid an older
// version's vol/Private/x. An excluded name, and a link's, reach it too.
func TestStreamFiles_EveryNameTheWalkListsReachesThePairCheck(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"a.txt", "skip/in.txt", "locked/in.txt"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, f), []byte("cargoship-test\n"), 0o644))
	}
	link := runtime.GOOS != "windows"
	if link {
		require.NoError(t, os.Symlink("a.txt", filepath.Join(root, "link")))
	}
	locked := lockDir2297(t, filepath.Join(root, "locked"))

	s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 1, ExcludePatterns: []string{"skip", "locked"}},
		make(chan *Job, 1), nil)
	require.NoError(t, err)
	seen := &seenNames{}
	s.casePairs, s.keepsCase = seen, func() {}
	require.NoError(t, drainScan(t, s, root))

	assert.Contains(t, seen.names, filepath.Join(root, "a.txt"))
	assert.Equal(t, true, seen.names[filepath.Join(root, "skip")], "an excluded directory's name")
	assert.NotContains(t, seen.names, filepath.Join(root, "skip", "in.txt"), "the walk doesn't read an excluded directory")
	if link {
		assert.Contains(t, seen.names, filepath.Join(root, "link"), "a link's name")
	}
	assert.Nil(t, s.casePairs, "released once the walk ends (round 2, point 3)")
	if !locked {
		t.Log("the test reads a directory it locked, as root does: an unreadable one isn't tried")
		return
	}
	assert.Equal(t, true, seen.names[filepath.Join(root, "locked")], "an excluded directory whose names can't be read")
}

// TestStreamFiles_AnUnreadableDirectoryBesideItsPairKeepsCase is the
// reviewer's case on a filesystem that can hold the pair: vol/ holds the
// file private beside the directory Private/, which can't be read and is
// excluded. The scan finds the pair, so the version records that its source
// keeps case.
func TestStreamFiles_AnUnreadableDirectoryBesideItsPairKeepsCase(t *testing.T) {
	root := t.TempDir()
	vol := filepath.Join(root, "vol")
	require.NoError(t, os.MkdirAll(filepath.Join(vol, "Private"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(vol, "Private", "x"), []byte("cargoship-test x\n"), 0o644))
	if _, err := os.Stat(filepath.Join(vol, "private")); err == nil {
		t.Skip("this filesystem ignores case: it can't hold private beside Private/")
	}
	require.NoError(t, os.WriteFile(filepath.Join(vol, "private"), []byte("cargoship-test private\n"), 0o644))
	if !lockDir2297(t, filepath.Join(vol, "Private")) {
		t.Skip("the test reads a directory it locked, as root does")
	}

	s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 1, ExcludePatterns: []string{"vol/Private"}},
		make(chan *Job, 1), nil)
	require.NoError(t, err)
	keeps := false
	s.casePairs, s.keepsCase = &manifest.CasePairs{}, func() { keeps = true }
	require.NoError(t, drainScan(t, s, root))
	assert.True(t, keeps, "vol/ holds private and Private/, so the source keeps case there")
}
