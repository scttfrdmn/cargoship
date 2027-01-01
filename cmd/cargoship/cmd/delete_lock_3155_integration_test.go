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
// under this state directory, so it deleted what a run of the upload here was storing,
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

	run, err := resume.LockUpload(id) // as a run of the upload under this state directory holds it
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
	// #3210: and the state directory whose runs the lock keeps out, which
	// isn't this machine's: a run under another home directory holds no lock
	// in it.
	assert.ErrorContains(t, err, "a run of it under this state directory ("+filepath.Dir(holder.Path)+") is going")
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

// TestDelete_DryRunOnAFreshHomeCreatesNothing pins #3155 review, round 8:
// the dry run of a delete took the lock of the upload's runs as the delete
// does, which made the state directory, ~/.cargoship/state: under sudo,
// with HOME kept, root's, so every later run of the user was refused. The
// dry run makes nothing now. With no state directory, it says no lock file
// was found, and that the delete would make the directory and take the
// lock there, and exits 0; the delete makes it, takes the lock, and deletes
// the upload. Round 9, item 2: it no longer says no run holds the lock,
// which a missing state directory can't back.
func TestDelete_DryRunOnAFreshHomeCreatesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3155 dry run\n"), 0o600))
	prefix := fmt.Sprintf("delete-dry-3155-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, prefix)
	home := emptyHome(t)
	state := filepath.Join(home, ".cargoship", "state")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Will delete upload: "+id)
	assert.Contains(t, out, "No lock file of upload "+id+"'s runs was found under this state directory ("+state+
		"): it doesn't exist")
	assert.Contains(t, out, "A run of the upload whose state directory was moved or removed while it runs isn't detected")
	assert.NotContains(t, out, "No run holds the lock")
	_, err = os.Lstat(filepath.Join(home, ".cargoship"))
	assert.True(t, errors.Is(err, fs.ErrNotExist), "a dry run must create nothing:\n%s", out)

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, "the delete makes the state directory, and takes the lock there: %s", out)
	assert.Empty(t, e.keys(t, prefix))
	assert.DirExists(t, state)
	left, err := filepath.Glob(filepath.Join(state, "*"+resume.LockExtension))
	require.NoError(t, err)
	assert.Empty(t, left, "and releases the lock once it is done")
}

// TestDelete_ADanglingStateDirectoryLinkRefusesTheDryRunToo pins #3155
// review, round 7, finding (c): with the state directory a symbolic link
// to nothing, `cargoship delete` was refused, as it couldn't take the lock,
// while its dry run said it would go on. Both are refused now, and delete
// nothing.
func TestDelete_ADanglingStateDirectoryLinkRefusesTheDryRunToo(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3155 dangling\n"), 0o600))
	prefix := fmt.Sprintf("delete-dangling-3155-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, prefix)
	before := e.keys(t, prefix)
	home := emptyHome(t)
	state := filepath.Join(home, ".cargoship", "state")
	require.NoError(t, os.MkdirAll(filepath.Dir(state), 0o700))
	if err := os.Symlink(filepath.Join(home, "gone"), state); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.Error(t, err, "the dry run of a delete that would be refused exits 1: %s", out)
	assert.Contains(t, out, "⛔ This delete would be REFUSED")
	assert.Contains(t, out, "isn't a directory")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, "the delete is refused too: %s", out)
	assert.ErrorContains(t, err, "nothing was deleted")
	assert.ErrorContains(t, err, "isn't a directory")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing may be deleted")
}

// TestDelete_WithNestedUploadsIsRefusedWhileARunOfOneHoldsItsLock pins #3155
// review, round 4, item 3: a delete with --allow-nested-uploads took only
// the lock of its own upload's runs, and deleted the objects of an upload
// stored inside its root too, while a run of that one under this state directory held
// its lock. It takes the lock of each upload whose objects it deletes now,
// and is refused, naming it, while a run holds one; its dry run says so.
func TestDelete_WithNestedUploadsIsRefusedWhileARunOfOneHoldsItsLock(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, fmt.Sprintf("nest-lock-3155-%d", time.Now().UnixNano()), false)
	before := e.keys(t, n.prefix)
	run, err := resume.LockUpload(n.b) // as a run of the nested upload under this state directory holds it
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

// TestDelete_IsRefusedWhenItCantTellWhetherARunHoldsTheLock pins #3155
// review, round 6, item 1: with a state directory this user can't search,
// as one a run under sudo made root's, 0700, `cargoship delete` went on
// without the lock of the upload's runs, and deleted the upload, though a
// run of it as root may have held the lock. It is refused now, in a dry run
// too, and deletes nothing, naming the directory and its fix; once the
// directory is this user's again, the delete goes on.
func TestDelete_IsRefusedWhenItCantTellWhetherARunHoldsTheLock(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3155 can't tell\n"), 0o600))
	prefix := fmt.Sprintf("delete-untold-3155-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, prefix)
	before := e.keys(t, prefix)
	require.NotEmpty(t, before)
	dir := stateDirOfMode(t, 0)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.Error(t, err, "the dry run of a delete that would be refused exits 1: %s", out)
	assert.Contains(t, out, "⛔ This delete would be REFUSED")
	assert.Contains(t, out, "can't be told")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, "a delete that can't tell whether a run holds the lock must be refused: %s", out)
	t.Log(err)
	assert.ErrorContains(t, err, "nothing was deleted")
	assert.ErrorContains(t, err, dir, "it names the directory")
	assert.ErrorContains(t, err, "no cargoship process of upload "+id+" is running")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing may be deleted")

	require.NoError(t, os.Chmod(dir, 0o700))
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, "with the directory this user's again, the delete goes on: %s", out)
	assert.Empty(t, e.keys(t, prefix))
}
