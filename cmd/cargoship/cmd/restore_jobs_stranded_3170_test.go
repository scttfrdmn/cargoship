package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// TestRestoreJobs_WarnsOfAJobSavedBeforeV047 pins #3170's review, finding 4,
// at the commands: a release before v0.47.0 saved restore jobs in
// $XDG_DATA_HOME/restore-jobs (#1245), and releases up to v0.57.0 moved each
// into the job store. #3170 removed the move, and `restore jobs list`,
// `check`, `download` and `clean` passed over such a job without a word,
// though its Glacier retrieval may have been requested, and billed. Each
// warns of it on stderr, naming it with the floor's refusal and the way on,
// once, does what it does for the job store, and leaves the job where it is.
func TestRestoreJobs_WarnsOfAJobSavedBeforeV047(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	legacy, err := restore.NewStore(filepath.Join(xdg, "restore-jobs"))
	require.NoError(t, err)
	job, err := legacy.NewJob("s3://b/p/uploads/u1", t.TempDir(), "us-east-1", "standard", 7, "b",
		[]string{"p/uploads/u1/shard-0/chunk-0.tar.zst"}, restore.SelectionCriteria{}, 0.01,
		func(j *restore.Job) { j.UploadID = "u1" })
	require.NoError(t, err)
	path := filepath.Join(xdg, "restore-jobs", job.ID+".json")
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	delete(fields, floor.Key) // as a release before v0.58.0 saved it
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	const way = "finish its restore with that release's signed binary (still downloadable), or remove the file"
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
		fail bool // the command fails, for its own reason
	}{
		{cmd: newRestoreJobsListCmd()},
		{cmd: newRestoreJobsCheckCmd()},
		{cmd: newRestoreJobsCleanCmd()},
		{cmd: newRestoreJobsDownloadCmd(), args: []string{job.ID}, fail: true},
	} {
		t.Run(tc.cmd.Name(), func(t *testing.T) {
			var runErr error
			stderr := captureStderr(t, func() {
				captureStdout(t, func() { runErr = tc.cmd.RunE(tc.cmd, tc.args) })
			})
			if tc.fail {
				require.Error(t, runErr)
				assert.Contains(t, runErr.Error(), "no restore job with ID", "the job store holds no such job")
			} else {
				require.NoError(t, runErr, "a job it doesn't read fails nothing")
			}
			assert.Contains(t, stderr, "Warning: "+filepath.Join(xdg, "restore-jobs")+" holds 1 restore job saved "+
				"outside the job store")
			assert.Contains(t, stderr, "restore job "+job.ID+" at "+path+": "+floor.Message+"; "+way)
			assert.Equal(t, 1, strings.Count(stderr, way), "the way on, once:\n%s", stderr)
			after, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
			require.NoError(t, err, "the job is where it was")
			assert.Equal(t, string(data), string(after), "and as it was")
		})
	}
}
