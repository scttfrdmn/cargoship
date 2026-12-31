package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/restore"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// asV057File rewrites the JSON file at path as v0.57.0 wrote it: without
// the format floor (#3166).
func asV057File(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Contains(t, fields, floor.Key, "what this build saves carries the floor")
	delete(fields, floor.Key)
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// TestResume_AV057StateIsRefused pins #3166 for resume: the local state of
// an upload v0.57.0 started carries no format floor, so `resume <id>` refuses
// it, exit 1, with the floor's one message naming it, and `resume list`
// names it with the way to remove it, `resume clean <id>`, which does.
func TestResume_AV057StateIsRefused(t *testing.T) {
	const id = "20261231-3166aaaa00000001"
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p", StartTime: time.Now()}))
	t.Cleanup(func() { _ = resume.DeleteState(id) })
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	asV057File(t, filepath.Join(dir, id+resume.StateFileExtension))

	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		root := &cobra.Command{Use: "cargoship", SilenceUsage: true}
		root.AddCommand(NewResumeCmd())
		root.SetArgs(append([]string{"resume"}, args...))
		root.SetOut(&out)
		root.SetErr(&out)
		var err error
		stdout := captureStdout(t, func() { err = root.Execute() })
		return stdout + out.String(), err
	}

	out, err := run(id)
	require.Error(t, err, "resume of a state v0.57.0 saved:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorIs(t, err, floor.ErrBelow)
	assert.Contains(t, err.Error(), "the resume state of upload "+id+": "+floor.Message)

	out, _ = run("list")
	assert.Contains(t, out, floor.Message, "resume list names the refused state")
	assert.Contains(t, out, "resume clean "+id, "and the way to remove it")

	out, err = run("clean", id)
	require.NoError(t, err, out)
	assert.False(t, resume.StateExists(id), "resume clean removes the refused state")
}

// TestRestoreJobs_AV057JobIsRefused pins #3166 for restore jobs: a job
// v0.57.0 saved carries no format floor, so `restore jobs list` and `check`
// of it refuse it, exit 1, with the floor's one message naming the file, as
// they refuse a job file they can't read (#3006), and list the jobs this
// build saved.
func TestRestoreJobs_AV057JobIsRefused(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	ours, err := store.NewJob("s3://b/p/uploads/ours", t.TempDir(), "us-east-1", "Standard", 7, "b", nil, restore.SelectionCriteria{}, 0)
	require.NoError(t, err)
	old, err := store.NewJob("s3://b/p/uploads/old", t.TempDir(), "us-east-1", "Standard", 7, "b",
		[]string{"p/uploads/old/shard-0/chunk-0.tar.zst"}, restore.SelectionCriteria{}, 0.5)
	require.NoError(t, err)
	path := filepath.Join(os.Getenv("XDG_DATA_HOME"), "cargoship", "restore-jobs", old.ID+".json")
	asV057File(t, path)
	want := "restore job " + old.ID + " at " + path + ": " + floor.Message

	cmd := newRestoreJobsListCmd()
	var runErr error
	out := captureStdout(t, func() { runErr = cmd.RunE(cmd, nil) })
	require.Error(t, runErr, "list of a job v0.57.0 saved:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(runErr), "%v", runErr)
	assert.Contains(t, runErr.Error(), want)
	assert.Contains(t, out, ours.ID, "the job this build saved is listed")

	cmd = newRestoreJobsCheckCmd()
	captureStdout(t, func() { runErr = cmd.RunE(cmd, []string{old.ID}) })
	require.Error(t, runErr)
	assert.Equal(t, ExitError, ExitCode(runErr), "%v", runErr)
	assert.Contains(t, runErr.Error(), want)
}
