//go:build windows

package restore

import (
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSave_AJobFileHeldOpenIsSavedOnceItIsClosed pins #3006 review, item
// 1: Save renames its temp file over the job file, and Windows refuses a
// rename over a file another handle holds without FILE_SHARE_DELETE, as
// Go's os.Open and every other cargoship process reading the job hold it.
// The in-place write before #3006 succeeded then. A save waits out such a
// hold, as the budget store does (#1031), and saves the job.
func TestSave_AJobFileHeldOpenIsSavedOnceItIsClosed(t *testing.T) {
	s := newTestStore(t)
	job := &Job{ID: "0123456789abcdef", Status: JobStatusPendingGlacier, S3URL: "s3://b/p/uploads/u", UploadID: "u",
		OutputDir: t.TempDir(), CreatedAt: time.Now()}
	require.NoError(t, s.Save(job))

	held, err := os.Open(s.jobPath(job.ID))
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	// The hold is in effect: a plain rename over the file is refused.
	other := s.jobPath("other")
	require.NoError(t, os.WriteFile(other, []byte("{}"), 0o600))
	require.Error(t, os.Rename(other, s.jobPath(job.ID)), "Windows refuses a rename over a file another handle holds")
	require.NoError(t, os.Remove(other))

	// The reader closes the file 300 ms into the save.
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(300 * time.Millisecond)
		_ = held.Close()
	}()
	defer func() { <-released }()
	job.Status = JobStatusReady
	require.NoError(t, s.Save(job), "a save waits out a reader's hold on the job file")
	got, err := s.Load(job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusReady, got.Status)
	assertNoTemp3006(t, s)
}

// TestIsTransientFileError_Windows: the sharing errors a save, a read and a
// delete wait out, and no other.
func TestIsTransientFileError_Windows(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ERROR_ACCESS_DENIED, errSharingViolation, errLockViolation} {
		assert.True(t, isTransientFileError(fmt.Errorf("op: %w", &os.LinkError{Op: "rename", Err: errno})), "errno %d", errno)
	}
	assert.False(t, isTransientFileError(syscall.ERROR_FILE_NOT_FOUND))
}
