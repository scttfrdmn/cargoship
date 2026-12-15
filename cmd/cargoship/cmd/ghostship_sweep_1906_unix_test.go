//go:build unix

package cmd

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// orphansYouCantRemove gives the test its own state directory, holding the
// parent snapshots ids, orphanSnapshotAge old and with no state, in a
// directory whose entries can't be removed. It returns the directory, which
// the test makes writable again to let them be removed.
func orphansYouCantRemove(t *testing.T, ids ...string) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root removes a file from a read-only directory")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	old := time.Now().Add(-2 * orphanSnapshotAge)
	for _, id := range ids {
		require.NoError(t, resume.SaveParentSnapshot(id, &resume.ParentSnapshot{UploadID: "parent-1906"}))
		require.NoError(t, os.Chtimes(filepath.Join(dir, id+resume.ParentSnapshotExtension), old, old))
	}
	require.NoError(t, os.Chmod(dir, 0o500)) // its entries can't be removed
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return dir
}

// TestSweepOrphanedSnapshots_LogsASnapshotItCantRemove pins #1906: an
// agent's daily sweep printed a parent snapshot it couldn't remove as a raw
// "Warning: failed to delete orphaned parent snapshot …" line on stderr,
// outside its log, and logged nothing. It is logged at warn now, naming the
// snapshot. #1936 review, N4: and the ones it removes are logged at info.
func TestSweepOrphanedSnapshots_LogsASnapshotItCantRemove(t *testing.T) {
	const id = "orphan-1906"
	dir := orphansYouCantRemove(t, id)

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	raw := captureStderr(t, func() { sweepOrphanedSnapshots(logger) })
	assert.Contains(t, logs.String(), "level=WARN", "logged at warn:\n%s", logs.String())
	assert.Contains(t, logs.String(), "failed to delete orphaned parent snapshot "+id)
	assert.NotContains(t, logs.String(), "level=INFO", "it removed none")
	assert.NotContains(t, raw, id, "nothing raw on the process's stderr")

	require.NoError(t, os.Chmod(dir, 0o700))
	logs.Reset()
	sweepOrphanedSnapshots(logger)
	assert.Contains(t, logs.String(), `level=INFO msg="removed the parent snapshots no resume state is left for" removed=1`,
		"%s", logs.String())
	assert.NotContains(t, logs.String(), "level=WARN")
}

// TestResumeClean_WarnsOfEachSnapshotItCantRemove pins #1936's review, N3:
// the snapshots that couldn't be removed are one error, joined, and `resume
// clean` printed it with one "⚠️  Warning:" before its first line only. Each
// is its own warning line now. #2319: and the clean fails, exit 1, since it
// didn't remove them.
func TestResumeClean_WarnsOfEachSnapshotItCantRemove(t *testing.T) {
	for _, args := range [][]string{{"clean"}, {"clean", "--completed"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			ids := []string{"orphan-1906-a", "orphan-1906-b"}
			orphansYouCantRemove(t, ids...)
			var errOut bytes.Buffer
			var err error
			_ = captureStdout(t, func() {
				c := NewResumeCmd()
				c.SetArgs(args)
				c.SetErr(&errOut)
				c.SilenceErrors, c.SilenceUsage = true, true
				err = c.Execute()
			})
			require.ErrorIs(t, err, resume.ErrNotRemoved)
			assert.Equal(t, ExitError, ExitCode(err))
			lines := strings.Split(strings.TrimSpace(errOut.String()), "\n")
			require.Len(t, lines, len(ids), "a line for each:\n%s", errOut.String())
			for i, id := range ids {
				assert.Contains(t, lines[i], "Warning: failed to delete orphaned parent snapshot "+id, "%q", lines[i])
			}
		})
	}
}
