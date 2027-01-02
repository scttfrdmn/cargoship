package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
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

// runResume3166 runs `cargoship resume` with args, and returns what it
// wrote, on stdout and stderr, and its error.
func runResume3166(t *testing.T, args ...string) (string, error) {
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

// stateHome3166 gives the test a HOME of its own, as TestCleanCompletedStates
// does, so the state directory holds only the states it saves, and no
// budget store another test left says to mark a state's reservation.
func stateHome3166(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// saveV057State saves a resume state of upload id as v0.57.0 saved it,
// without the format floor (#3166), and returns its file.
func saveV057State(t *testing.T, id string) string {
	t.Helper()
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p",
		StartTime: time.Now(), Settings: &resume.UploadSettings{}}))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	path := filepath.Join(dir, id+resume.StateFileExtension)
	asV057File(t, path)
	return path
}

// TestResume_AV057StateIsRefused pins #3166 for resume: the local state of
// an upload v0.57.0 started carries no format floor, so `resume <id>` and
// `resume list` refuse it, exit 1, with the floor's one message naming it,
// and the way to remove it, `resume clean <id>`, which does.
func TestResume_AV057StateIsRefused(t *testing.T) {
	const id = "20261231-3166aaaa00000001"
	stateHome3166(t)
	saveV057State(t, id)

	out, err := runResume3166(t, id)
	require.Error(t, err, "resume of a state v0.57.0 saved:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorIs(t, err, floor.ErrBelow)
	assert.Contains(t, err.Error(), "the resume state of upload "+id+": "+floor.Message)

	out, err = runResume3166(t, "list")
	require.Error(t, err, "resume list of a state v0.57.0 saved:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "the resume state of upload "+id+": "+floor.Message, "resume list names the refused state")
	assert.Contains(t, err.Error(), "resume clean "+id, "and the way to remove it")

	out, err = runResume3166(t, "clean", id)
	require.NoError(t, err, out)
	assert.False(t, resume.StateExists(id), "resume clean removes the refused state")
}

// TestResume_ListAndCleanRefuseAV057StateAfterTheRest pins #3166 review
// round 2: `resume list`, and the `resume clean` forms that choose the
// states to remove by what they hold, list or clean the states this build
// saved, then refuse the one v0.57.0 saved, exit 1, naming it with the
// floor's message and `resume clean <id>`, and leave its file as it was.
// They put it with the states they couldn't read, warned of it, and exited
// 0: a list of none said "No resumable uploads found".
func TestResume_ListAndCleanRefuseAV057StateAfterTheRest(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		removes bool // the completed state this build saved
	}{
		{"list", []string{"list"}, false},
		{"clean", []string{"clean"}, true},
		{"clean --older-than", []string{"clean", "--older-than", "1h"}, true},
		{"clean --completed", []string{"clean", "--completed"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const old, ours = "20261231-3166bbbb00000001", "20261231-3166bbbb00000002"
			stateHome3166(t)
			path := saveV057State(t, old)
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: ours, Bucket: "b", Prefix: "p",
				StartTime: time.Now(), Completed: true, Settings: &resume.UploadSettings{}}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(ours, io.Discard) })
			before, err := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, err)

			out, err := runResume3166(t, tc.args...)
			require.Error(t, err, "%v of a state v0.57.0 saved:\n%s", tc.args, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.ErrorIs(t, err, floor.ErrBelow)
			assert.Contains(t, err.Error(), "the resume state of upload "+old+": "+floor.Message)
			assert.Contains(t, err.Error(), "cargoship resume clean "+old)
			assert.NotContains(t, out, "No resumable uploads found")
			after, err := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "the refused state is left as it was")
			if tc.removes {
				assert.False(t, resume.StateExists(ours), "the completed state this build saved is removed:\n%s", out)
				assert.Contains(t, out, "Removed 1 ")
			} else {
				assert.Contains(t, out, ours, "the state this build saved is listed")
			}
		})
	}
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
	ours, err := store.NewJob("s3://b/p/uploads/ours", t.TempDir(), "us-east-1", "Standard", 7, "b", nil,
		restore.SelectionCriteria{}, 0, func(j *restore.Job) { j.UploadID = "ours" })
	require.NoError(t, err)
	old, err := store.NewJob("s3://b/p/uploads/old", t.TempDir(), "us-east-1", "Standard", 7, "b",
		[]string{"p/uploads/old/shard-0/chunk-0.tar.zst"}, restore.SelectionCriteria{}, 0.5, func(j *restore.Job) { j.UploadID = "old" })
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

// TestCacheRecordReaders_FailTheCycleOnTheFloor pins #3166 review round 2 for
// the readers of a manifest cache's records past refusedCacheRecords, which
// refuses them first: each fails the cycle on a record the format floor
// refuses, and keeps its answer for one it can't read otherwise. The
// pending version's was a warning, and the rewrites record's a full version.
func TestCacheRecordReaders_FailTheCycleOnTheFloor(t *testing.T) {
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/data", writerID: "w1", manifestCache: store}
	k := cacheKeyFor(p)
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20261231-3166dddd00000001", Bucket: "b",
		Prefix: "writers/w1"}
	sent := manifest.ObjectStamp{Key: manifest.UploadKey("writers/w1", m.UploadID, manifest.ManifestFileNameGZ), Size: 1}
	require.NoError(t, store.SavePending(k, manifestcache.Pending{Sent: sent}, m))
	asV057File(t, store.PendingPath(k))

	_, settle, err := settlePendingVersion(context.Background(), p, previousManifestResolution{})
	require.Error(t, err, "a pending version v0.57.0 wrote was settled: %+v", settle)
	assert.ErrorIs(t, err, floor.ErrBelow)
	assert.Contains(t, err.Error(), store.PendingPath(k)+": "+floor.Message)
	assert.Equal(t, pendingSettle{}, settle, "no warning in its place")
	require.Error(t, refusedCacheRecords(p), "and the cycle refuses it first")

	cp, err := unusableRewrites(p, floor.Refusal("manifestcache: rewrites "+store.RewritesPath(k)))
	require.Error(t, err)
	assert.ErrorIs(t, err, floor.ErrBelow)
	assert.False(t, cp.gone, "no full version in its place")
	cp, err = unusableRewrites(p, errors.New("cargoship-test 3166: corrupt"))
	require.NoError(t, err)
	assert.True(t, cp.gone, "a record that can't be read otherwise still gets a full version")
}
