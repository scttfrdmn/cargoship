//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// lockedDest2459 is a destination under a new directory that is there and
// can't be written to, and that directory.
func lockedDest2459(t *testing.T) (top, dest string) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a directory's mode keeps neither root nor Windows from writing in it")
	}
	top = t.TempDir()
	dest = filepath.Join(top, "out")
	require.NoError(t, os.Mkdir(dest, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dest, 0o700) })
	return top, dest
}

// TestRestoreCmd_RefusesADestinationItCantWriteIn pins #2459. A Glacier
// restore into a directory that is there and can't be written to passed
// every check before its retrieval, which made only a destination that
// isn't there (#2128): the RestoreObject requests were sent, and billed, a
// job saved, and its download, up to 48 hours later from DEEP_ARCHIVE,
// failed every file. The restore now tries to write there before it
// requests anything, and refuses, saying no retrieval was requested. Its
// dry run says so too: one it would refuse where the check it can make
// without writing is the kernel's own (Linux's faccessat2), and one it may
// refuse elsewhere, as an ACL can let the restore write where that check
// says it can't.
func TestRestoreCmd_RefusesADestinationItCantWriteIn(t *testing.T) {
	const reason = "write in destination directory {dest}: permission denied"
	const ifSays = "no ACL or privilege lets the restore write files there"
	s3URL := seedFrozenFilesIn(t, s3types.StorageClassGlacier, "/src/x.txt", "/src/d/y.txt")
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	top, dest := lockedDest2459(t)
	says := strings.ReplaceAll(reason, "{dest}", dest)
	before := listing2146(t, top)

	args := []string{s3URL, dest, "--region", testRegion, "--all"}
	out, err := runOut(t, NewRestoreCmd(), args...)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err), "%v\n%s", err, out)
	assert.ErrorContains(t, err, "restore failed: "+says+" (no retrieval was requested)")
	assert.Zero(t, proxy.restores.Load(), "RestoreObject requests sent (each one is a billed retrieval)")
	assert.Zero(t, jobsIn(t), "nor is a job saved")

	out, err = runOut(t, NewRestoreCmd(), append(args, "--dry-run")...)
	require.NoError(t, err, out)
	if mkdirCheckIsDefinite2146(t, top) {
		assert.Contains(t, out, "⚠️  Would refuse: "+says+"\n")
	} else {
		assert.Contains(t, out, "⚠️  May refuse, if "+ifSays+": "+says+"\n")
	}
	out, err = runOut(t, NewRestoreCmd(), append(args, "--dry-run", "--json")...)
	require.NoError(t, err, out)
	got := dryRunJSON2146(t, out)
	if mkdirCheckIsDefinite2146(t, top) {
		assert.Equal(t, says, got["would_refuse"], out)
	} else if entries, _ := got["may_refuse"].([]any); assert.Len(t, entries, 1, out) {
		entry, _ := entries[0].(map[string]any)
		assert.Equal(t, ifSays, entry["if"], out)
		assert.Equal(t, says, entry["reason"], out)
	}
	assert.Equal(t, before, listing2146(t, top), "it leaves nothing there")
}

// TestRestoreCmd_DryRunOfAnUnarchivedRestoreSaysNothingOfItsDestinationsWrites
// pins the bounds of #2459's refusal: a restore that requests no retrieval
// isn't refused for a destination it can't write in, as it pays for nothing
// before it tries, and fails each file then, so its dry run doesn't say it
// would be.
func TestRestoreCmd_DryRunOfAnUnarchivedRestoreSaysNothingOfItsDestinationsWrites(t *testing.T) {
	s3URL := seedFrozenFilesIn(t, s3types.StorageClassStandard, "/src/x.txt")
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	_, dest := lockedDest2459(t)
	out, err := runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all", "--dry-run")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "write in destination directory")
}

// TestRestoreJobsCheck_RefusesADestinationItCantWriteIn pins #2459 for
// `restore jobs check`, which requests a job's retrievals again when their
// restored copies have expired (#2128 review): a destination made read-only
// since the restore was paid for again, and its download failed every file.
// The check now refuses first, requests nothing, and the job stays pending.
func TestRestoreJobsCheck_RefusesADestinationItCantWriteIn(t *testing.T) {
	s3URL := seedFrozenFilesIn(t, s3types.StorageClassGlacier, "/src/x.txt")
	proxy := newGlacierProxy(t) // answers RestoreObject without passing it on: the chunk stays archived
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	_, dest := lockedDest2459(t)
	require.NoError(t, os.Chmod(dest, 0o700))

	out, err := runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--all")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	requested := proxy.restores.Load()
	require.NotZero(t, requested, "the restore requests the retrieval")

	require.NoError(t, os.Chmod(dest, 0o500))
	_, job := onlyJob(t)
	out, err = runOut(t, newRestoreJobsCheckCmd(), job.ID)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err), "a check that failed: %v\n%s", err, out)
	assert.Contains(t, out, "write in destination directory "+dest+": permission denied")
	assert.Contains(t, out, "no retrieval was requested")
	assert.Equal(t, requested, proxy.restores.Load(), "RestoreObject requests sent again (each one is a billed retrieval)")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusPendingGlacier, job.Status, job.Error)
}
