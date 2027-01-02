package restore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/fsync/fsynctest"
)

// tornJob3006 saves a job, then cuts its file to n bytes, as a crash during
// a save that wrote the file in place left it (#3006).
func tornJob3006(t *testing.T, s *Store, s3URL string, n int64) *Job {
	t.Helper()
	job, err := s.NewJob(s3URL, "/out", "us-east-1", "Standard", 7, "b",
		[]string{"p/uploads/u/shard-0/chunk-0.tar.zst"}, SelectionCriteria{}, 0.5, func(j *Job) { j.UploadID = "u" })
	require.NoError(t, err)
	require.NoError(t, os.Truncate(s.jobPath(job.ID), n))
	return job
}

// TestList_NamesAJobItCantRead pins #3006: List skipped a job file it
// couldn't parse, with no error, so a job a crash tore while it was saved
// vanished from `restore jobs list` and `restore jobs check`, with the
// Glacier retrieval it tracks requested and billed. It returns the jobs it
// reads, with an error naming each file it can't.
func TestList_NamesAJobItCantRead(t *testing.T) {
	s := newTestStore(t)
	kept, err := s.NewJob("s3://b/p/uploads/kept", "/out", "us-east-1", "Standard", 7, "b", nil, SelectionCriteria{},
		0, func(j *Job) { j.UploadID = "kept" })
	require.NoError(t, err)
	half := tornJob3006(t, s, "s3://b/p/uploads/half", 40)
	empty := tornJob3006(t, s, "s3://b/p/uploads/empty", 0)

	jobs, err := s.List()
	require.Len(t, jobs, 1, "the job it reads is still listed")
	assert.Equal(t, kept.ID, jobs[0].ID)

	var bad *UnreadableJobsError
	require.ErrorAs(t, err, &bad, "a job file it can't read must not be dropped without a word")
	got := map[string]string{}
	for _, f := range bad.Files {
		got[f.ID] = f.Path
		assert.Error(t, f.Err)
	}
	assert.Equal(t, map[string]string{half.ID: s.jobPath(half.ID), empty.ID: s.jobPath(empty.ID)}, got)
	for _, id := range []string{half.ID, empty.ID} {
		assert.Contains(t, err.Error(), s.jobPath(id), "the message names the file")
	}
	assert.Contains(t, err.Error(), "restore again", "the message says what to do")
}

// TestCleanCompleted_LeavesAJobItCantRead: clean removes the old finished
// jobs it reads, and neither removes nor hides one it can't (#3006), which
// may be a pending one.
func TestCleanCompleted_LeavesAJobItCantRead(t *testing.T) {
	s := newTestStore(t)
	old, err := s.NewJob("s3://b/p/uploads/old", "/out", "us-east-1", "Standard", 7, "b", nil, SelectionCriteria{}, 0,
		func(j *Job) { j.UploadID = "old" })
	require.NoError(t, err)
	old.Status, old.CreatedAt = JobStatusComplete, time.Now().Add(-48*time.Hour)
	require.NoError(t, s.Save(old))
	torn := tornJob3006(t, s, "s3://b/p/uploads/torn", 10)

	removed, err := s.CleanCompleted(24 * time.Hour)
	assert.Equal(t, 1, removed)
	var bad *UnreadableJobsError
	require.ErrorAs(t, err, &bad)
	require.Len(t, bad.Files, 1)
	assert.Equal(t, torn.ID, bad.Files[0].ID)
	_, err = os.Stat(s.jobPath(torn.ID))
	assert.NoError(t, err, "the file it can't read is left for the user")
}

// TestSave_SyncsBeforeTheRename pins #3006: Save wrote the job file in
// place. It writes a temp file beside it, syncs it, renames it over the job
// file, and syncs the directory, each time it saves.
func TestSave_SyncsBeforeTheRename(t *testing.T) {
	s := newTestStore(t)
	job := &Job{ID: "0123456789abcdef", Status: JobStatusPendingGlacier, S3URL: "s3://b/p/uploads/u", UploadID: "u",
		OutputDir: t.TempDir(), CreatedAt: time.Now()}
	for _, status := range []JobStatus{JobStatusPendingGlacier, JobStatusReady} {
		rec, ops := fsynctest.Watch(t, s.jobPath(job.ID))
		s.fsync = ops
		job.Status = status
		require.NoError(t, s.Save(job))
		rec.Check()
		got, err := s.Load(job.ID)
		require.NoError(t, err)
		assert.Equal(t, status, got.Status)
	}
	assertNoTemp3006(t, s)
}

// TestSave_AFailedSaveLeavesTheJobAsItWas: a save whose write fails leaves
// the job file as the last save wrote it, and no temp file (#3006).
func TestSave_AFailedSaveLeavesTheJobAsItWas(t *testing.T) {
	s := newTestStore(t)
	job := &Job{ID: "0123456789abcdef", Status: JobStatusPendingGlacier, S3URL: "s3://b/p/uploads/u", UploadID: "u",
		OutputDir: t.TempDir(), CreatedAt: time.Now()}
	require.NoError(t, s.Save(job))

	full := errors.New("no space left on device")
	s.fsync = fsync.Ops{File: func(*os.File) error { return full }}
	job.Status = JobStatusReady
	require.ErrorIs(t, s.Save(job), full)

	got, err := s.Load(job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusPendingGlacier, got.Status, "the job file is as the last save wrote it")
	assertNoTemp3006(t, s)
	jobs, err := s.List()
	require.NoError(t, err)
	assert.Len(t, jobs, 1)
}

// TestLoad_NamesAJobItCantRead: `restore jobs check ID` and `restore jobs
// download ID` read one job with Load, whose error for a torn file names it
// and says what to do, as List's does (#3006). A job that isn't there is
// still "no restore job".
func TestLoad_NamesAJobItCantRead(t *testing.T) {
	s := newTestStore(t)
	torn := tornJob3006(t, s, "s3://b/p/uploads/torn", 12)

	_, err := s.Load(torn.ID)
	var bad *UnreadableJobsError
	require.ErrorAs(t, err, &bad)
	require.Len(t, bad.Files, 1)
	assert.Equal(t, s.jobPath(torn.ID), bad.Files[0].Path)
	assert.Contains(t, err.Error(), "restore job "+torn.ID+" can't be read from "+s.jobPath(torn.ID))
	assert.Contains(t, err.Error(), "restore again")

	_, err = s.Load("0123456789abcdef")
	require.Error(t, err)
	assert.False(t, errors.As(err, &bad), "a job that isn't there isn't a file it can't read: %v", err)
	assert.Contains(t, err.Error(), "no restore job with ID")
}

// TestSave_AStoreItCantWriteInIsAnError: a save whose temp file can't be
// made fails, and names the job (#3006).
func TestSave_AStoreItCantWriteInIsAnError(t *testing.T) {
	s := newTestStore(t)
	require.NoError(t, os.RemoveAll(s.dir))
	err := s.Save(&Job{ID: "0123456789abcdef", S3URL: "s3://b/p/uploads/u", CreatedAt: time.Now()})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write job 0123456789abcdef")
}

// TestNewJob_SavesTheJobFilledIn: restore.go saved a job with NewJob, then
// filled in the upload it resolved and its policies, and saved it again, so
// a second save that failed left a job listed that would download another
// version, under none of the restore's policies (#3006). NewJob fills it in
// before its one save, and a save that fails leaves no job.
func TestNewJob_SavesTheJobFilledIn(t *testing.T) {
	s := newTestStore(t)
	saves := 0
	s.fsync = fsync.Ops{File: func(f *os.File) error { saves++; return f.Sync() }}
	job, err := s.NewJob("s3://b/p/uploads/u", "/out", "us-east-1", "Standard", 7, "b", nil, SelectionCriteria{}, 0,
		func(j *Job) { j.Prefix, j.UploadID, j.MaxRestoreCost = "p/v2", "u2", 5 })
	require.NoError(t, err)
	assert.Equal(t, 1, saves, "one save")
	got, err := s.Load(job.ID)
	require.NoError(t, err)
	assert.Equal(t, []any{"p/v2", "u2", 5.0}, []any{got.Prefix, got.UploadID, got.MaxRestoreCost})

	s.fsync = fsync.Ops{File: func(*os.File) error { return errors.New("disk full") }}
	_, err = s.NewJob("s3://b/p/uploads/u", "/out", "us-east-1", "Standard", 7, "b", nil, SelectionCriteria{}, 0,
		func(j *Job) { j.UploadID = "u3" })
	require.Error(t, err)
	jobs, err := s.List()
	require.NoError(t, err)
	assert.Len(t, jobs, 1, "a NewJob whose save fails leaves no job")
}

// assertNoTemp3006 fails if a temp file of a save is left in the store.
func assertNoTemp3006(t *testing.T, s *Store) {
	t.Helper()
	entries, err := os.ReadDir(s.dir)
	require.NoError(t, err)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("a temp file is left in the store: %s", filepath.Join(s.dir, e.Name()))
		}
	}
}
