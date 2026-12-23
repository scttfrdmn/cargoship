//go:build windows

package config

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSharedEditDir_RefusesNothingOnWindows pins the #2791 review, round 3,
// finding 1: only sharedDirReason was a no-op on Windows, so sharedEditDir
// still refused there, where the help says none is checked, wherever it
// couldn't resolve the path: an Lstat that fails, as one of a name holding
// a NUL does, a Getwd or EvalSymlinks that fails on a subst or mapped drive,
// a chain of more than maxEditLinks links. It refuses nothing there now.
func TestSharedEditDir_RefusesNothingOnWindows(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, "cargoship.yaml"),
		"cargoship.yaml",
		filepath.Join(dir, "a\x00b", "cargoship.yaml"),
	}
	// A chain of links longer than unix follows, where symbolic links may
	// be made (Developer Mode, or an elevated run).
	if err := os.Symlink(filepath.Join(dir, "l0"), filepath.Join(dir, "l1")); err == nil {
		for i := 2; i <= 42; i++ {
			require.NoError(t, os.Symlink(filepath.Join(dir, "l"+strconv.Itoa(i-1)), filepath.Join(dir, "l"+strconv.Itoa(i))))
		}
		paths = append(paths, filepath.Join(dir, "l42"))
	}
	for _, p := range paths {
		file, d, link, why := sharedEditDir(p)
		assert.Empty(t, why, "%q", p)
		assert.Empty(t, file, "%q", p)
		assert.Empty(t, d, "%q", p)
		assert.False(t, link, "%q", p)
	}

	path := filepath.Join(dir, "cargoship.yaml")
	e, err := StartConfigEdit(path, "# example\n")
	require.NoError(t, err)
	assert.Equal(t, path, e.Path)
}
