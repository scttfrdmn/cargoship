//go:build unix

package resume

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCleanupOrphanedParentSnapshots_ReturnsTheOnesItCantRemove pins #1906:
// a parent snapshot that couldn't be removed was printed raw on os.Stderr,
// and CleanupOrphanedParentSnapshots returned no error, so an agent's sweep
// logged nothing. Its error names the snapshot now, and prints nothing.
func TestCleanupOrphanedParentSnapshots_ReturnsTheOnesItCantRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes a file from a read-only directory")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const id = "orphan-1906"
	require.NoError(t, SaveParentSnapshot(id, &ParentSnapshot{UploadID: "parent-1906"}))
	dir, err := GetStateDir()
	require.NoError(t, err)
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(dir, id+ParentSnapshotExtension), old, old))
	require.NoError(t, os.Chmod(dir, 0o500)) // its entries can't be removed
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	var n int
	raw := rawStderr(t, func() { n, err = CleanupOrphanedParentSnapshots(24 * time.Hour) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to delete orphaned parent snapshot "+id)
	assert.Zero(t, n)
	assert.Empty(t, raw, "nothing raw on the process's stderr")

	require.NoError(t, os.Chmod(dir, 0o700))
	n, err = CleanupOrphanedParentSnapshots(24 * time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "removed once it can be")
}
