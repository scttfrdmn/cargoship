//go:build integration

package cmd

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// pendingJob2128 uploads a.txt (archived) and b.txt (other) to the emulator,
// archives them, and makes a restore of the upload into dest with policy and
// without --wait, which requests their retrieval and saves a job, returned
// pending. The proxy answers RestoreObject without passing it on, so each
// check finds the chunks archived, as when a restored copy has expired,
// until thaw.
func pendingJob2128(t *testing.T, prefix, archived, other, dest string, policy ...string) (*restore.Job, *glacierProxy, func()) {
	t.Helper()
	return pendingJobOf2128(t, prefix, map[string]string{"a.txt": archived, "b.txt": other}, dest, policy...)
}

// pendingJobOf2128 is pendingJob2128 for an upload of files, each path's
// content.
func pendingJobOf2128(t *testing.T, prefix string, files map[string]string, dest string, policy ...string) (*restore.Job, *glacierProxy, func()) {
	t.Helper()
	e := newUploadEmulator(t)
	src := writeSourceTree(t, files)
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	var objects []string
	for _, k := range e.keys(t, prefix) {
		if strings.HasPrefix(k, prefix+"/uploads/"+id+"/") && !strings.Contains(path.Base(k), "manifest") {
			objects = append(objects, k)
		}
	}
	require.NotEmpty(t, objects)
	thaw := e.freeze(t, objects...)
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	out, err = runOut(t, NewRestoreCmd(), append([]string{url, dest, "--region", testRegion, "--all"}, policy...)...)
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	require.NotZero(t, proxy.restores.Load(), "the restore requests the retrievals")
	_, job := onlyJob(t)
	require.Equal(t, restore.JobStatusPendingGlacier, job.Status)
	return job, proxy, thaw
}

// TestRestoreJobsCheck_TakesTheFlagItsRefusalNames pins #2128's review, Low
// 2. `restore jobs check` doesn't request a job's expired retrievals again
// when the job's download would be refused, with the job's saved settings.
// A refusal the download's own --overwrite, --skip-existing,
// --newest-name-wins or --keep-copy lifts couldn't be lifted: the check took
// none of them, a pending job's download doesn't run, and `restore jobs
// clean` removes only finished jobs. A job v0.51.1 saved into a directory
// that held a file of it, whose restored copies expired, was stuck there for
// good. The check takes those flags now, records them with the job, and
// checks with them, and its refusal names them.
func TestRestoreJobsCheck_TakesTheFlagItsRefusalNames(t *testing.T) {
	const there, archived, other = "cargoship-test 2128 the file there\n",
		"cargoship-test 2128 a, as uploaded\n", "cargoship-test 2128 b\n"
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	dest := t.TempDir()
	job, proxy, thaw := pendingJob2128(t, "check-flags-2128", archived, other, dest)
	asSavedBefore052(t, job) // as v0.51.1 saved it: with no policy
	require.NoError(t, os.WriteFile(filepath.Join(dest, "a.txt"), []byte(there), 0o600))
	requested := proxy.restores.Load()

	out, err := runOut(t, newRestoreJobsCheckCmd(), job.ID)
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err), "%v\n%s", err, out)
	assert.Contains(t, out, "1 file(s) already exist at the destination and would be replaced (a.txt)")
	assert.Contains(t, out, "pass the flag it names to `cargoship restore jobs check "+job.ID+"`", "the refusal names the check's flag")
	assert.Equal(t, requested, proxy.restores.Load(), "RestoreObject requests sent again (each one is a billed retrieval)")

	out, err = runOut(t, newRestoreJobsCheckCmd(), job.ID, "--overwrite")
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitPending, ExitCode(err), "the job waits on the retrievals requested again: %v\n%s", err, out)
	assert.Greater(t, proxy.restores.Load(), requested, "the retrievals are requested again")
	_, job = onlyJob(t)
	assert.True(t, job.Overwrite, "the check records --overwrite with the job")
	assert.Equal(t, restore.JobStatusPendingGlacier, job.Status, job.Error)
	assert.Equal(t, there, readOr(t, dest, "a.txt"), "the check writes nothing")

	thaw()
	out, err = runOut(t, newRestoreJobsCheckCmd(), job.ID)
	require.NoError(t, err, "the job is ready:\n%s", out)
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.NoError(t, err, "the download applies the check's --overwrite:\n%s", out)
	assert.Contains(t, out, "was saved with --overwrite")
	assert.Equal(t, archived, readOr(t, dest, "a.txt"))
	assert.Equal(t, other, readOr(t, dest, "b.txt"))
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusComplete, job.Status, job.Error)
}

// TestRestoreJobsCheck_RefusesASelectionNoFlagLifts pins #2128's review. A
// job whose selection names no file of its manifest, here a content hash it
// doesn't hold, fails its download whatever flags it is given. The check
// couldn't tell that from a manifest it couldn't read, and requested the
// job's expired retrievals again, billed for a download that can't run. It
// requests nothing now, and marks the job failed, as its download would, so
// `restore jobs clean` removes it.
func TestRestoreJobsCheck_RefusesASelectionNoFlagLifts(t *testing.T) {
	const archived, other = "cargoship-test 2128 a, as uploaded\n", "cargoship-test 2128 b\n"
	const hash = "cargoship-test-2128-no-such-hash"
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	_, proxy, _ := pendingJob2128(t, "check-selection-2128", archived, other, t.TempDir())
	store, job := onlyJob(t)
	job.Selection = restore.SelectionCriteria{Hash: hash}
	require.NoError(t, store.Save(job))
	requested := proxy.restores.Load()

	out, err := runOut(t, newRestoreJobsCheckCmd(), job.ID)
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err), "%v\n%s", err, out)
	assert.Contains(t, out, `no file with content hash "`+hash+`" in manifest`)
	assert.Equal(t, requested, proxy.restores.Load(), "RestoreObject requests sent again (each one is a billed retrieval)")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusFailed, job.Status, "the job is failed, as its download would fail it")
	assert.Contains(t, job.Error, `no file with content hash "`+hash+`" in manifest`)
}

// TestRestoreJobsCheck_FailsACollisionNoFlagLifts pins #2128's review, the
// Low of 31c7fe79's delta. A job v0.51.1 saved with --flatten, whose files
// x/config.txt and y/config.txt restore to one path (#908), is refused by its
// download whatever flags it is given, and marked failed: --flatten is the
// job's own setting, and the check takes no --output. v0.52.0's restore
// refuses it before saving a job, so only an older job gets here. The check
// refused it, requested nothing, and left it pending: every check exited 1 for
// it, and `restore jobs clean` removes no pending job, so nothing could finish
// or remove it. The check marks it failed now, as its download would, and the
// clean removes it.
func TestRestoreJobsCheck_FailsACollisionNoFlagLifts(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	_, proxy, _ := pendingJobOf2128(t, "check-collision-2128", map[string]string{
		"x/config.txt": "cargoship-test 2128 x's config\n", "y/config.txt": "cargoship-test 2128 y's config\n"}, t.TempDir())
	store, job := onlyJob(t)
	job.Flatten = true // as v0.51.1 saved a `restore --flatten`, with no pre-flight
	require.NoError(t, store.Save(job))
	asSavedBefore052(t, job)
	requested := proxy.restores.Load()

	out, err := runOut(t, newRestoreJobsCheckCmd(), job.ID)
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err), "%v\n%s", err, out)
	assert.Contains(t, out, "1 output path collision(s)")
	assert.NotContains(t, out, "pass the flag it names", "no flag of the check's lifts it")
	assert.Equal(t, requested, proxy.restores.Load(), "RestoreObject requests sent again (each one is a billed retrieval)")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusFailed, job.Status, "the job is failed, as its download would fail it")
	assert.Contains(t, job.Error, "1 output path collision(s)")

	out, err = runOut(t, newRestoreJobsCleanCmd(), "--older-than", "0s")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Removed 1 job(s).")
}
