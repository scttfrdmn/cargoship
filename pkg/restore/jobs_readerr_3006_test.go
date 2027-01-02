package restore

import (
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestList_AJobItMayNotReadIsntCalledTorn pins #3006 review, item 2: a job
// file List or Load can't read for a reason of the OS's, as a job saved
// mode 0600 by `sudo cargoship restore` is to its user, was said to be torn
// by an older release, with advice to remove it. That deleted a pending
// job, whose retrieval the user then paid for again. The error is the OS's,
// with neutral advice: check the file's owner and permissions, and keep it.
func TestList_AJobItMayNotReadIsntCalledTorn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a mode doesn't keep a file's owner from reading it on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	s := newTestStore(t)
	job, err := s.NewJob("s3://b/p/uploads/u", "/out", "us-east-1", "Standard", 7, "b", nil, SelectionCriteria{}, 0,
		func(j *Job) { j.UploadID = "u" })
	require.NoError(t, err)
	path := s.jobPath(job.ID)
	require.NoError(t, os.Chmod(path, 0o200))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if _, rerr := os.ReadFile(path); rerr == nil { //nolint:gosec // the test's own temp file
		t.Skip("this filesystem lets its owner read a 0200 file")
	}

	_, listErr := s.List()
	_, loadErr := s.Load(job.ID)
	for what, err := range map[string]error{"List": listErr, "Load": loadErr} {
		var bad *UnreadableJobsError
		require.ErrorAs(t, err, &bad, what)
		require.Len(t, bad.Files, 1, what)
		assert.False(t, bad.Files[0].Torn, "%s: a file it may not read isn't torn", what)
		msg := err.Error()
		assert.Contains(t, msg, path, what)
		assert.Contains(t, msg, "permission denied", "%s: the OS's error", what)
		assert.Contains(t, msg, "owner and permissions", what)
		assert.Contains(t, msg, "Don't remove it", what)
		for _, torn := range []string{"tear", "torn", "remove the file", "restore again"} {
			assert.NotContains(t, msg, torn, "%s: a file it may not read is a valid job's, as far as it knows", what)
		}
	}
}

// TestList_ATornJobSaysHowToTellWhichItWas: a job file that is read but
// isn't a whole job's JSON is the torn write #3006 is about. Before it says
// to remove the file, its error says how to tell which restore the job
// was: the job ID the restore printed, and the file's size and the time it
// was last written.
func TestList_ATornJobSaysHowToTellWhichItWas(t *testing.T) {
	s := newTestStore(t)
	torn := tornJob3006(t, s, "s3://b/p/uploads/torn", 40)
	fi, err := os.Stat(s.jobPath(torn.ID))
	require.NoError(t, err)

	_, listErr := s.List()
	_, loadErr := s.Load(torn.ID)
	for what, err := range map[string]error{"List": listErr, "Load": loadErr} {
		var bad *UnreadableJobsError
		require.ErrorAs(t, err, &bad, what)
		require.Len(t, bad.Files, 1, what)
		assert.True(t, bad.Files[0].Torn, what)
		msg := err.Error()
		assert.Contains(t, msg, "isn't a whole job", what)
		assert.Contains(t, msg, "40 bytes", "%s: its size", what)
		assert.Contains(t, msg, fi.ModTime().UTC().Format("2006-01-02 15:04:05 UTC"), "%s: when it was last written", what)
		assert.Contains(t, msg, "Restore job saved: "+torn.ID, "%s: the line the restore printed", what)
		assert.Contains(t, msg, "restore again", what)
		assert.Contains(t, msg, "remove the file", what)
	}
}
