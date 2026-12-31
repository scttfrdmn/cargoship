//go:build integration

package cmd

import (
	"errors"
	"fmt"
	"io/fs"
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

// TestDelete_DryRunOnAFreshHomeCreatesNoStateDirectory pins #3155 review,
// round 4, item 1: the dry run of a delete took the lock of the upload's
// runs, which created the state directory, ~/.cargoship/state, on a machine
// that had none. It only looks for a lock file now.
func TestDelete_DryRunOnAFreshHomeCreatesNoStateDirectory(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3155 dry run\n"), 0o600))
	prefix := fmt.Sprintf("delete-dry-3155-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, prefix)
	home := emptyHome(t)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Will delete upload: "+id)
	_, err = os.Stat(filepath.Join(home, ".cargoship", "state"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "a dry run must create no state directory:\n%s", out)
}

// TestDelete_WithNestedUploadsIsRefusedWhileARunOfOneHoldsItsLock pins #3155
// review, round 4, item 3: a delete with --allow-nested-uploads took only
// the lock of its own upload's runs, and deleted the objects of an upload
// stored inside its root too, while a run of that one on this machine held
// its lock. It takes the lock of each upload whose objects it deletes now,
// and is refused, naming it, while a run holds one; its dry run says so.
func TestDelete_WithNestedUploadsIsRefusedWhileARunOfOneHoldsItsLock(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, fmt.Sprintf("nest-lock-3155-%d", time.Now().UnixNano()), false)
	before := e.keys(t, n.prefix)
	run, err := resume.LockUpload(n.b) // as a run of the nested upload on this machine holds it
	require.NoError(t, err)
	pid := fmt.Sprintf("pid %d", os.Getpid())
	flag := "--" + allowNestedUploadsFlag

	out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--dry-run", flag)
	require.Error(t, err, "the dry run of a delete that would be refused exits 1: %s", out)
	assert.Contains(t, out, "⛔ This delete would be REFUSED")
	assert.Contains(t, out, "upload "+n.b, "it names the nested upload whose run holds its lock")
	assert.Contains(t, out, pid)

	out, err = runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes", flag)
	require.Error(t, err, "a delete of what a run of a nested upload stores must be refused: %s", out)
	t.Log(err)
	assert.ErrorContains(t, err, "upload "+n.b, "it names the nested upload")
	assert.ErrorContains(t, err, pid, "and its run's process")
	assert.ErrorContains(t, err, "nothing was deleted")
	assert.ElementsMatch(t, before, e.keys(t, n.prefix), "nothing may be deleted while a run of a nested upload holds its lock")

	require.NoError(t, run.Release())
	deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot())
	assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()))
}
