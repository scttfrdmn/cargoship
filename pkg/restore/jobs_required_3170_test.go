package restore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/internal/jsonkeys/jsonkeystest"
)

// TestStore_RefusesAnIncompleteJob pins #3170 for restore jobs: every job
// restore saves records the upload it resolved and an absolute output
// directory. A job that records no upload_id, whose download parsed its S3
// URL, or a relative output_dir, which its download refused unless given
// --output, is refused by Load and named by List, with its file and the
// field, and the way on once. Nothing removes it or writes over it, a
// finished job's clean included.
func TestStore_RefusesAnIncompleteJob(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Job)
		want string
	}{
		{"no upload_id", func(j *Job) { j.UploadID = "" }, "records no upload_id"},
		{"a relative output_dir", func(j *Job) { j.OutputDir = "out" },
			`records the output_dir "out", which isn't absolute`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			good, err := s.NewJob("s3://b/p/uploads/good", t.TempDir(), "us-west-2", "bulk", 3, "b", []string{"k"},
				SelectionCriteria{}, 0, func(j *Job) { j.Prefix, j.UploadID = "p", "good" })
			require.NoError(t, err)
			bad := &Job{ID: "0123456789abcdef", Status: JobStatusComplete, S3URL: "s3://b/p/uploads/u",
				OutputDir: t.TempDir(), Prefix: "p", UploadID: "u", Bucket: "b",
				CreatedAt: time.Now().Add(-48 * time.Hour)}
			tc.edit(bad)
			require.NoError(t, s.Save(bad))
			path := s.jobPath(bad.ID)
			before, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
			require.NoError(t, err)
			fact := "restore job " + bad.ID + " can't be used: its file, " + path + ", " + tc.want
			way := "run its restore of s3://b/p/uploads/u again, which saves a new job and requests the retrieval " +
				"only of the objects S3 has neither restored nor under way, then remove " + path

			_, err = s.Load(bad.ID)
			var u *UnreadableJobsError
			require.True(t, errors.As(err, &u), "%v", err)
			require.Len(t, u.Files, 1)
			assert.ErrorIs(t, u.Files[0].Err, ErrIncompleteJob)
			assert.False(t, u.Files[0].Torn)
			assert.False(t, floor.Refused(u.Files[0].Err), "a damaged job, not one the floor refuses")
			assert.Equal(t, fact+"; "+way, err.Error())
			floortest.AssertEachWayOnOnce(t, err.Error(), way)
			assert.NotContains(t, err.Error(), "Don't remove it", "not a job it can't read")

			jobs, err := s.List()
			require.True(t, errors.As(err, &u), "%v", err)
			require.Len(t, jobs, 1, "the other job is listed")
			assert.Equal(t, good.ID, jobs[0].ID)
			assert.Equal(t, fact+"; "+way, err.Error())

			n, err := s.CleanCompleted(time.Hour)
			require.True(t, errors.As(err, &u), "%v", err)
			assert.Zero(t, n)
			after, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
			require.NoError(t, err, "nothing removes it")
			assert.Equal(t, before, after, "nothing writes over it")
		})
	}
}

// TestStore_NewJobSavesNoJobItWouldRefuse is the writer's side of #3170: a
// NewJob whose fill records no upload saves nothing.
func TestStore_NewJobSavesNoJobItWouldRefuse(t *testing.T) {
	s := newTestStore(t)
	_, err := s.NewJob("s3://b/p/uploads/u", t.TempDir(), "us-west-2", "bulk", 3, "b", nil, SelectionCriteria{}, 0)
	require.ErrorContains(t, err, "records no upload_id")
	entries, err := os.ReadDir(s.dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "no job is saved")

	job, err := s.NewJob("s3://b/p/uploads/u", "rel", "us-west-2", "bulk", 3, "b", nil, SelectionCriteria{}, 0,
		func(j *Job) { j.UploadID = "u" })
	require.NoError(t, err, "a relative directory is made absolute")
	assert.True(t, filepath.IsAbs(job.OutputDir))
	_, err = s.Load(job.ID)
	require.NoError(t, err)
}

// TestNewDefaultStore_LeavesTheOldXDGDirectory pins #3170's removal of
// #1245's move: $XDG_DATA_HOME/restore-jobs, where a release before v0.47.0
// kept restore jobs with XDG_DATA_HOME set, is in the shared XDG data
// directory, and may be another program's. NewDefaultStore moved what it
// took for a restore job out of it; a job a release before v0.58.0 saved
// there is refused by the format floor, so nothing is moved, and the store
// lists none of it.
func TestNewDefaultStore_LeavesTheOldXDGDirectory(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	old, err := NewStore(filepath.Join(xdg, "restore-jobs"))
	require.NoError(t, err)
	job, err := old.NewJob("s3://b/p/uploads/u1", "/out", "us-east-1", "standard", 7, "b", nil,
		SelectionCriteria{FilePaths: []string{"a.txt"}}, 0.01, func(j *Job) { j.UploadID = "u1" })
	require.NoError(t, err)

	store, err := NewDefaultStore()
	require.NoError(t, err)
	jobs, err := store.List()
	require.NoError(t, err)
	assert.Empty(t, jobs)
	_, err = os.Stat(filepath.Join(xdg, "restore-jobs", job.ID+".json"))
	assert.NoError(t, err, "the file is left where it is")
}

// TestStore_RefusesAJobWithoutAnyKeyItAlwaysRecords pins #3170's review,
// finding 1, for restore jobs: every key a job records because its field's
// tag has no omitempty is required, as the type says (jsonkeys.Missing), as
// well as upload_id, which NewJob requires. Load and List refuse a job
// without any one of them, naming it, with the way on (ErrIncompleteJob). A
// field added later without omitempty is checked too, or this fails until
// the job records it.
func TestStore_RefusesAJobWithoutAnyKeyItAlwaysRecords(t *testing.T) {
	s := newTestStore(t)
	job, err := s.NewJob("s3://b/p/uploads/u", t.TempDir(), "us-west-2", "bulk", 3, "b", []string{"k"},
		SelectionCriteria{FilePaths: []string{"a.txt"}}, 0.5, func(j *Job) { j.Prefix, j.UploadID = "p", "u" })
	require.NoError(t, err)
	path := s.jobPath(job.ID)
	doc, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
	require.NoError(t, err)
	fileErr := func(err error) error {
		var u *UnreadableJobsError
		if errors.As(err, &u) && len(u.Files) == 1 {
			return u.Files[0].Err
		}
		return nil
	}
	for name, load := range map[string]func() error{
		"Load": func() error { _, err := s.Load(job.ID); return err },
		"List": func() error { _, err := s.List(); return err },
	} {
		t.Run(name, func(t *testing.T) {
			jsonkeystest.EachRequiredKeyRefused(t, doc, &Job{}, func(data []byte) error {
				if err := os.WriteFile(path, data, 0o600); err != nil {
					return err
				}
				return load()
			}, func(err error) bool { return errors.Is(fileErr(err), ErrIncompleteJob) },
				jsonkeystest.Elsewhere{Key: floor.Key, Refused: func(err error) bool {
					return errors.Is(fileErr(err), floor.ErrBelow)
				}})
		})
	}
}
