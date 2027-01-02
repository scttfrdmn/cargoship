//go:build unix

package resume

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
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
	raw := rawStderr(t, func() { n, _, err = CleanupOrphanedParentSnapshots(24 * time.Hour) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to delete orphaned parent snapshot "+id)
	assert.Zero(t, n)
	assert.Empty(t, raw, "nothing raw on the process's stderr")

	require.NoError(t, os.Chmod(dir, 0o700))
	n, _, err = CleanupOrphanedParentSnapshots(24 * time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "removed once it can be")
}

// TestCleanupOldStates_WarnsOfEachSnapshotItCantRemove pins #1936's review,
// N3: the snapshots that couldn't be removed are one error, joined, and
// CleanupOldStates wrote it with one "Warning:" before its first line only.
// Each is its own warning line now, with the "⚠️  Warning: " the CLI's
// warnings have (round 3, N2). #2319: and it returns an error, which
// matches ErrNotRemoved, since it didn't remove them.
func TestCleanupOldStates_WarnsOfEachSnapshotItCantRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes a file from a read-only directory")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := GetStateDir()
	require.NoError(t, err)
	old := time.Now().Add(-48 * time.Hour)
	ids := []string{"orphan-1906-a", "orphan-1906-b"}
	for _, id := range ids {
		require.NoError(t, SaveParentSnapshot(id, &ParentSnapshot{UploadID: "parent-1906"}))
		require.NoError(t, os.Chtimes(filepath.Join(dir, id+ParentSnapshotExtension), old, old))
	}
	require.NoError(t, os.Chmod(dir, 0o500)) // its entries can't be removed
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	var warn bytes.Buffer
	_, err = CleanupOldStates(24*time.Hour, &warn)
	require.ErrorIs(t, err, ErrNotRemoved)
	lines := strings.Split(strings.TrimSpace(warn.String()), "\n")
	require.Len(t, lines, len(ids), "a line for each:\n%s", warn.String())
	for i, id := range ids {
		assert.True(t, strings.HasPrefix(lines[i], "⚠️  Warning: failed to delete orphaned parent snapshot "+id), "%q", lines[i])
	}
}
