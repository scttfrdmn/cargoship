package restore

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
)

// TestJobs_AListOfRefusalsGivesTheWayOnOnce pins #3166 review round 8,
// rule F, for restore jobs' list of the jobs it can't read: each job a
// release before v0.58.0 saved gave the way on from it, so two gave it
// twice. It is stated once, after them, and each job is named with its
// file.
func TestJobs_AListOfRefusalsGivesTheWayOnOnce(t *testing.T) {
	s := newTestStore(t)
	var ids []string
	for range 2 {
		job, err := s.NewJob("s3://b/p", "/out", "us-west-2", "bulk", 3, "b", []string{"k"}, SelectionCriteria{}, 0,
			func(j *Job) { j.UploadID = "u" })
		require.NoError(t, err)
		data, err := os.ReadFile(s.jobPath(job.ID))
		require.NoError(t, err)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &fields))
		delete(fields, floor.Key)
		data, err = json.Marshal(fields)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(s.jobPath(job.ID), data, 0o600))
		ids = append(ids, job.ID)
	}
	_, err := s.List()
	var u *UnreadableJobsError
	require.True(t, errors.As(err, &u), "%v", err)
	require.Len(t, u.Files, 2)
	msg := err.Error()
	t.Log(msg)
	floortest.AssertEachWayOnOnce(t, msg, jobWayOn)
	assert.Contains(t, msg, "For each one a release before v0.58.0 wrote: "+jobWayOn)
	for _, id := range ids {
		assert.Contains(t, msg, "restore job "+id+" at "+s.jobPath(id)+": "+floor.Message)
	}
}
