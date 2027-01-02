package restore

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestJob_RefusesWhatAReleaseBeforeTheFloorSaved pins #3166 for restore
// jobs: a job v0.57.0 saved, which carries no format floor, is refused by
// Load and named by List with the one message alone, and not as a torn
// file to remove. What this build saves reads back; a later floor's job is
// refused as that.
func TestJob_RefusesWhatAReleaseBeforeTheFloorSaved(t *testing.T) {
	s := newTestStore(t)
	job, err := s.NewJob("s3://b/p", "/out", "us-west-2", "bulk", 3, "b", []string{"k"}, SelectionCriteria{}, 0,
		func(j *Job) { j.UploadID = "u" })
	require.NoError(t, err)
	loaded, err := s.Load(job.ID)
	require.NoError(t, err, "this build's job reads back")
	assert.Equal(t, floor.Mark, loaded.Floor)

	rewrite := func(edit func(map[string]json.RawMessage)) {
		t.Helper()
		data, err := os.ReadFile(s.jobPath(job.ID))
		require.NoError(t, err)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &fields))
		edit(fields)
		data, err = json.Marshal(fields)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(s.jobPath(job.ID), data, 0o600))
	}
	rewrite(func(f map[string]json.RawMessage) { delete(f, floor.Key) })
	// #3166 review round 6: with a job's way on, once, and not a manifest's,
	// to upload it again.
	want := "restore job " + job.ID + " at " + s.jobPath(job.ID) + ": " + floor.Message + "; finish its restore " +
		"with that release's signed binary (still downloadable), or remove the file"

	_, err = s.Load(job.ID)
	var u *UnreadableJobsError
	require.True(t, errors.As(err, &u), "%v", err)
	require.Len(t, u.Files, 1)
	assert.ErrorIs(t, u.Files[0].Err, floor.ErrBelow)
	assert.False(t, u.Files[0].Torn, "it isn't a torn file")
	assert.Equal(t, want, err.Error())
	assert.NotContains(t, err.Error(), "upload it again")

	jobs, err := s.List()
	assert.Empty(t, jobs)
	require.True(t, errors.As(err, &u), "%v", err)
	assert.Equal(t, want, err.Error())

	// A job whose other fields a later format changed is still refused for
	// its floor, not as torn.
	rewrite(func(f map[string]json.RawMessage) { f["status"] = json.RawMessage(`{"a":1}`) })
	_, err = s.Load(job.ID)
	require.True(t, errors.As(err, &u), "%v", err)
	assert.ErrorIs(t, u.Files[0].Err, floor.ErrBelow)

	rewrite(func(f map[string]json.RawMessage) {
		f["status"] = json.RawMessage(`"ready"`)
		f[floor.Key] = json.RawMessage(`"v0.59"`)
	})
	_, err = s.Load(job.ID)
	require.True(t, errors.As(err, &u), "%v", err)
	assert.ErrorIs(t, u.Files[0].Err, floor.ErrNewer)
	assert.NotContains(t, err.Error(), "remove the file", "nothing says to remove a later release's job")
}
