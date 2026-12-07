//go:build unix

package cmd

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSweepOrphanedSnapshots_LogsASnapshotItCantRemove pins #1906: an
// agent's daily sweep printed a parent snapshot it couldn't remove as a raw
// "Warning: failed to delete orphaned parent snapshot …" line on stderr,
// outside its log, and logged nothing. It is logged at warn now, naming the
// snapshot.
func TestSweepOrphanedSnapshots_LogsASnapshotItCantRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes a file from a read-only directory")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const id = "orphan-1906"
	require.NoError(t, resume.SaveParentSnapshot(id, &resume.ParentSnapshot{UploadID: "parent-1906"}))
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	old := time.Now().Add(-2 * orphanSnapshotAge)
	require.NoError(t, os.Chtimes(filepath.Join(dir, id+resume.ParentSnapshotExtension), old, old))
	require.NoError(t, os.Chmod(dir, 0o500)) // its entries can't be removed
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	raw := captureStderr(t, func() { sweepOrphanedSnapshots(logger) })
	assert.Contains(t, logs.String(), "level=WARN", "logged at warn:\n%s", logs.String())
	assert.Contains(t, logs.String(), "failed to delete orphaned parent snapshot "+id)
	assert.NotContains(t, raw, id, "nothing raw on the process's stderr")
}
