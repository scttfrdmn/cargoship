//go:build integration

package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestDelete_IsRefusedWhileARunOfTheUploadHoldsItsLock pins #3155 review,
// round 3, item B: `cargoship delete` of an upload took no lock of its runs
// on this machine, so it deleted what a run of the upload here was storing,
// or the objects a manifest that run was about to write names. The delete
// holds the lock now, as every delete under the upload's uploads/<id>/ does,
// and is refused while a run holds it, naming that run's pid and host. Its
// dry run says it would be, and exits 1, as for any refused delete (#1464).
func TestDelete_IsRefusedWhileARunOfTheUploadHoldsItsLock(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3155 delete lock\n"), 0o600))
	prefix := fmt.Sprintf("delete-lock-3155-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, prefix)
	before := e.keys(t, prefix)
	require.NotEmpty(t, before)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	run, err := resume.LockUpload(id) // as a run of the upload on this machine holds it
	require.NoError(t, err, "the upload's own run released the lock as it ended")
	_, err = resume.LockUpload(id)
	var holder *resume.UploadLockedError
	require.True(t, errors.As(err, &holder), "the lock is held: %v", err)
	pid := fmt.Sprintf("pid %d", os.Getpid())

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.Error(t, err, "the dry run of a delete that would be refused exits 1: %s", out)
	assert.Contains(t, out, "⛔ This delete would be REFUSED")
	assert.Contains(t, out, pid, "it names the run's process")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, "a delete while a run of the upload holds its lock must be refused: %s", out)
	assert.ErrorContains(t, err, pid, "it names the run's process")
	if holder.Host != "" {
		assert.ErrorContains(t, err, "on host "+holder.Host, "and its host")
	}
	assert.ErrorContains(t, err, "nothing was deleted")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing may be deleted while a run of the upload holds its lock")

	require.NoError(t, run.Release())
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, "once the run released the lock, the delete goes on: %s", out)
	assert.Empty(t, e.keys(t, prefix))
}
