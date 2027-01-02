package restore

import (
	"encoding/json"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rewriteJob rewrites the job file at path, a JSON object, with edit.
func rewriteJob(t *testing.T, path string, edit func(map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	edit(m)
	data, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// TestStore_AWriteOrRemovalKeepsAJobAReadRefuses pins #3170's review, round
// 3, for restore jobs: Save wrote over any job file, and Delete, with the
// clean of finished jobs through it, removed any. Each re-reads the job just
// before, and keeps it on any error of that read but one that confirms there
// is none: a job the format floor refuses, of a release before this one or
// after it, one that lacks what every job records, one that isn't a job's
// JSON, and one the file system won't read.
func TestStore_AWriteOrRemovalKeepsAJobAReadRefuses(t *testing.T) {
	for _, d := range []struct {
		name string
		do   func(t *testing.T, path string)
	}{
		{"incomplete", func(t *testing.T, path string) {
			rewriteJob(t, path, func(m map[string]any) { delete(m, "upload_id") })
		}},
		{"not JSON", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("{"), 0o600)) }},
		{"a release before v0.58.0's", func(t *testing.T, path string) {
			rewriteJob(t, path, func(m map[string]any) { delete(m, "format_floor") })
		}},
		{"a later release's", func(t *testing.T, path string) {
			rewriteJob(t, path, func(m map[string]any) { m["format_floor"] = "v0.99" })
		}},
		{"unreadable", func(t *testing.T, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a mode that refuses its owner a read")
			}
			require.NoError(t, os.Chmod(path, 0o000))
		}},
	} {
		for name, op := range map[string]func(s *Store, j *Job) error{
			"Save":   func(s *Store, j *Job) error { j.Status = JobStatusFailed; return s.Save(j) },
			"Delete": func(s *Store, j *Job) error { return s.Delete(j.ID) },
		} {
			t.Run(d.name+", "+name, func(t *testing.T) {
				s := newTestStore(t)
				job, err := s.NewJob("s3://b/p/uploads/u", t.TempDir(), "us-west-2", "bulk", 3, "b", []string{"k"},
					SelectionCriteria{}, 0, func(j *Job) { j.Prefix, j.UploadID = "p", "u" })
				require.NoError(t, err)
				job.CreatedAt = time.Now().Add(-48 * time.Hour)
				path := s.jobPath(job.ID)
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
				d.do(t, path)
				fi, err := os.Stat(path)
				require.NoError(t, err)
				require.NoError(t, os.Chmod(path, 0o600))
				before, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
				require.NoError(t, err)
				require.NoError(t, os.Chmod(path, fi.Mode().Perm()))

				require.Error(t, op(s, job), "the job is kept, and its refusal is the error")
				require.NoError(t, os.Chmod(path, 0o600))
				after, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
				require.NoError(t, err, "nothing removes it")
				assert.Equal(t, before, after, "nothing writes over it")
			})
		}
	}
}

// TestCleanCompleted_NamesAJobItDidntRemove pins #3170's review, round 3,
// item 3: the clean of finished jobs counted the ones whose Delete
// succeeded and dropped the error of each other, so a job its Delete kept,
// or couldn't remove, was left unsaid. It names each now, with why, in a
// *NotRemovedJobsError, beside the count of the jobs it removed.
func TestCleanCompleted_NamesAJobItDidntRemove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only directory doesn't stop a remove on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root removes from a read-only directory")
	}
	s := newTestStore(t)
	var ids []string
	for _, key := range []string{"a", "b"} {
		j, err := s.NewJob("s3://b/p/uploads/"+key, "/out", "us-east-1", "Standard", 7, "b", nil, SelectionCriteria{}, 0,
			func(j *Job) { j.UploadID = key })
		require.NoError(t, err)
		j.Status, j.CreatedAt = JobStatusComplete, time.Now().Add(-48*time.Hour)
		require.NoError(t, s.Save(j))
		ids = append(ids, j.ID)
	}
	require.NoError(t, os.Chmod(s.dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(s.dir, 0o700) })

	removed, err := s.CleanCompleted(24 * time.Hour)
	assert.Equal(t, 0, removed)
	var left *NotRemovedJobsError
	require.ErrorAs(t, err, &left, "the clean says what it didn't remove")
	require.Len(t, left.Errs, 2)
	assert.ErrorIs(t, err, os.ErrPermission)
	for _, id := range ids {
		assert.Contains(t, err.Error(), id, "it names each job")
		_, serr := os.Stat(s.jobPath(id))
		assert.NoError(t, serr, "the job is left")
	}
	assert.Contains(t, err.Error(), "2 finished restore jobs weren't removed")
}
