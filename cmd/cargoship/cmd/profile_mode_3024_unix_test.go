//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProfileCollect_FilesAreTheOwnersAlone_3024 pins #3024 review: the
// profile files were made with os.Create, 0666 less the umask, so under the
// usual umask of 022 a heap profile, which holds the process's memory, could
// be read by every user who can reach its directory. Each is 0600 now.
func TestProfileCollect_FilesAreTheOwnersAlone_3024(t *testing.T) {
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	dir := t.TempDir()
	require.NoError(t, runProfileCollect3024(t, "--memory", "--goroutine", "--allocs", "--output-dir", dir))
	files, err := filepath.Glob(filepath.Join(dir, "*.prof"))
	require.NoError(t, err)
	require.Len(t, files, 3)
	for _, f := range files {
		fi, err := os.Stat(f)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm(), "%s", filepath.Base(f))
	}
}
