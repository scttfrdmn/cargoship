package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// TestRestoreJobs_AJobFileItCantReadIsNamed pins #3006: a job file a crash
// tore while it was saved vanished from `restore jobs list`, `check` and
// `clean`, with exit 0, though the Glacier retrieval it tracks was requested
// and billed. Each names the file, does what it does for the other jobs, and
// exits 1. Clean leaves the file.
func TestRestoreJobs_AJobFileItCantReadIsNamed(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	done, err := store.NewJob("s3://b/p/uploads/done", t.TempDir(), "us-east-1", "Standard", 7, "b", nil,
		restore.SelectionCriteria{}, 0, func(j *restore.Job) { j.UploadID = "done" })
	require.NoError(t, err)
	done.Status, done.CreatedAt = restore.JobStatusComplete, time.Now().Add(-48*time.Hour)
	require.NoError(t, store.Save(done))
	torn, err := store.NewJob("s3://b/p/uploads/torn", t.TempDir(), "us-east-1", "Standard", 7, "b",
		[]string{"p/uploads/torn/shard-0/chunk-0.tar.zst"}, restore.SelectionCriteria{}, 0.5, func(j *restore.Job) { j.UploadID = "torn" })
	require.NoError(t, err)
	tornPath := filepath.Join(os.Getenv("XDG_DATA_HOME"), "cargoship", "restore-jobs", torn.ID+".json")
	require.NoError(t, os.Truncate(tornPath, 30))

	t.Run("list", func(t *testing.T) {
		cmd := newRestoreJobsListCmd()
		var runErr error
		out := captureStdout(t, func() { runErr = cmd.RunE(cmd, nil) })
		require.Error(t, runErr, "a job file it can't read is an error")
		assert.Equal(t, ExitError, ExitCode(runErr))
		assert.Contains(t, runErr.Error(), tornPath)
		assert.Contains(t, out, done.ID, "the jobs it reads are listed")
		assert.Contains(t, out, torn.ID, "the one it can't is listed too")
		assert.Contains(t, out, "unreadable")
	})
	t.Run("check", func(t *testing.T) {
		cmd := newRestoreJobsCheckCmd()
		var runErr error
		out := captureStdout(t, func() { runErr = cmd.RunE(cmd, nil) })
		require.Error(t, runErr, "a job it can't check is a check that failed")
		assert.Equal(t, ExitError, ExitCode(runErr))
		assert.Contains(t, runErr.Error(), tornPath)
		assert.Contains(t, out, torn.ID)
		assert.NotContains(t, out, "No pending Glacier restore jobs")
	})
	t.Run("check and download of its ID", func(t *testing.T) {
		for _, cmd := range []*cobra.Command{newRestoreJobsCheckCmd(), newRestoreJobsDownloadCmd()} {
			var runErr error
			captureStdout(t, func() { runErr = cmd.RunE(cmd, []string{torn.ID}) })
			require.Error(t, runErr, cmd.Name())
			assert.Equal(t, ExitError, ExitCode(runErr), cmd.Name())
			assert.Contains(t, runErr.Error(), tornPath, cmd.Name())
			assert.Contains(t, runErr.Error(), "restore again", cmd.Name())
		}
	})
	t.Run("clean", func(t *testing.T) {
		cmd := newRestoreJobsCleanCmd()
		var runErr error
		out := captureStdout(t, func() { runErr = cmd.RunE(cmd, nil) })
		require.Error(t, runErr)
		assert.Equal(t, ExitError, ExitCode(runErr))
		assert.Contains(t, runErr.Error(), tornPath)
		assert.Contains(t, out, "Removed 1 job(s).", "the finished job it reads is removed")
		_, err := os.Stat(tornPath)
		assert.NoError(t, err, "the file it can't read is left for the user")
	})
}
