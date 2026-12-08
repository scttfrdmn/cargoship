//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// The DVC stage and git commit twoCopiesTagged1972 records.
const (
	stage1972  = "prune-1972"
	commit1972 = "1972197219721972197219721972197219721972"
)

// twoCopiesTagged1972 is twoCopies1972 with every file of the version
// recorded under DVC stage stage1972 and git commit commit1972, so a restore
// selects them with --dvc-stage or --git-commit.
func twoCopiesTagged1972(t *testing.T, e *uploadEmulator, prefix, older, newer string) (url, id string) {
	t.Helper()
	ctx := context.Background()
	url, id = twoCopies1972(t, e, prefix, older, newer)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	m.GitMetadata = &manifest.GitMetadata{Commit: commit1972}
	for i := range m.Files {
		m.Files[i].DVCMetadata = &manifest.DVCMetadata{Stage: stage1972}
	}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	return url, id
}

// jobsIn returns how many jobs the test's job store holds.
func jobsIn(t *testing.T) int {
	t.Helper()
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	jobs, err := store.List()
	require.NoError(t, err)
	return len(jobs)
}

// TestKeepCopy_ABadValueIsAUsageError pins #2017 review round 2's M1: a
// --keep-copy that names no copy of a file the restore holds under two
// spellings of its root was refused with exit 1, as a failed restore is. It
// is a mistake in the invocation, so restore, download and browse refuse it
// as a usage error, exit 2, and write nothing.
func TestKeepCopy_ABadValueIsAUsageError(t *testing.T) {
	e := newUploadEmulator(t)
	const older, newer = "cargoship-test 1972 A0, the older copy\n", "cargoship-test 1972 A, the newer\n"
	url, _ := twoCopies1972(t, e, "keep-copy-usage-1972", older, newer)

	for name, run := range map[string]func(dest string) (string, error){
		"restore": func(dest string) (string, error) {
			return runOut(t, NewRestoreCmd(), url, dest, "--all", "--keep-copy", "c:/data/nope.txt", "--region", testRegion)
		},
		"download": func(dest string) (string, error) {
			return runOut(t, NewDownloadCmd(), url, dest, "--keep-copy", "c:/data/nope.txt", "--region", testRegion)
		},
		"browse": func(dest string) (string, error) {
			return runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--keep-copy", "c:/data/nope.txt", "--region", testRegion)
		},
		"two copies of one file": func(dest string) (string, error) {
			return runOut(t, NewRestoreCmd(), url, dest, "--all", "--keep-copy", "c:/data/x.txt", "--keep-copy", "C:/Data/x.txt",
				"--region", testRegion)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := run(dest)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "a bad --keep-copy is a usage error: %v", err)
			if name == "two copies of one file" {
				assert.ErrorContains(t, err, `--keep-copy names two copies of one file, "`)
			} else {
				assert.ErrorContains(t, err, `--keep-copy "c:/data/nope.txt" names no copy`)
			}
			nothingIn1972(t, dest, "a refused restore writes nothing")
		})
	}
}

// TestRestoreJobsDownload_ABadKeepCopyIsAUsageError pins M1 for a job's
// download: a --keep-copy that names no copy exits 2, and leaves the job
// ready for a run with one that does.
func TestRestoreJobsDownload_ABadKeepCopyIsAUsageError(t *testing.T) {
	const older, newer = "cargoship-test 1972 A0, the older copy\n", "cargoship-test 1972 A, the newer\n"
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	const prefix = "keep-copy-job-usage-1972"
	url, id := twoCopies1972(t, e, prefix, older, newer)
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

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all", "--keep-copy", "c:/data/x.txt")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	thaw()
	store, job := onlyJob(t)
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))

	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--keep-copy", "c:/data/nope.txt")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v\n%s", err, out)
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "the job stays ready: %s", job.Error)
	nothingIn1972(t, dest, "a refused download writes nothing")
}

// TestKeepCopy_IsCheckedBeforeAGlacierRequestOrADryRun pins #2017 review
// round 2's M2. The copies were decided only by the restore itself: a
// restore of a version in Glacier sent its RestoreObject requests, which are
// paid, and saved a bad --keep-copy with its job, or none where one was
// needed, to be refused only by the job's download; and a dry run neither
// checked the flag nor said that the restore would be refused. They are now
// decided against the manifest first, for --all, --dvc-stage and
// --git-commit alike: a restore that will be refused is refused before
// anything is requested or saved, a bad --keep-copy as a usage error, and a
// dry run says what the restore will do with the copies.
func TestKeepCopy_IsCheckedBeforeAGlacierRequestOrADryRun(t *testing.T) {
	const older, newer = "cargoship-test 1972 A0, the older copy\n", "cargoship-test 1972 A, the newer\n"
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	const prefix = "keep-copy-preflight-1972"
	url, id := twoCopiesTagged1972(t, e, prefix, older, newer)
	var objects []string
	for _, k := range e.keys(t, prefix) {
		if strings.HasPrefix(k, prefix+"/uploads/"+id+"/") && !strings.Contains(path.Base(k), "manifest") {
			objects = append(objects, k)
		}
	}
	require.NotEmpty(t, objects)
	e.freeze(t, objects...)
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)

	// requestsNothing runs a restore and asserts it sent no RestoreObject
	// and saved no job.
	requestsNothing := func(t *testing.T, run func() (string, error)) (string, error) {
		t.Helper()
		restores, jobs := proxy.restores.Load(), jobsIn(t)
		out, err := run()
		assert.Equal(t, restores, proxy.restores.Load(), "no retrieval is requested:\n%s", out)
		assert.Equal(t, jobs, jobsIn(t), "no job is saved:\n%s", out)
		return out, err
	}

	for name, sel := range map[string][]string{
		"--all":        {"--all"},
		"--dvc-stage":  {"--dvc-stage", stage1972},
		"--git-commit": {"--git-commit", commit1972},
	} {
		restoreWith := func(args ...string) func() (string, error) {
			return func() (string, error) {
				args = append(append([]string{url, t.TempDir(), "--region", testRegion}, sel...), args...)
				return runOut(t, NewRestoreCmd(), args...)
			}
		}
		t.Run(name, func(t *testing.T) {
			t.Run("a bad --keep-copy", func(t *testing.T) {
				out, err := requestsNothing(t, restoreWith("--keep-copy", "c:/data/nope.txt"))
				require.Error(t, err, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v\n%s", err, out)
			})
			t.Run("none, where the restore needs one", func(t *testing.T) {
				out, err := requestsNothing(t, restoreWith())
				require.Error(t, err, out)
				assert.ErrorIs(t, err, manifest.ErrTwoCopies, "%v\n%s", err, out)
				assert.Equal(t, ExitError, ExitCode(err))
			})
			t.Run("a dry run checks it", func(t *testing.T) {
				out, err := requestsNothing(t, restoreWith("--dry-run", "--keep-copy", "c:/data/nope.txt"))
				require.Error(t, err, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v\n%s", err, out)
			})
			t.Run("a dry run says the restore will refuse", func(t *testing.T) {
				out, err := requestsNothing(t, restoreWith("--dry-run"))
				require.NoError(t, err, out)
				assert.Contains(t, out, "Would refuse: 1 file(s) that one version records under two spellings of its source root, "+
					"not recorded as the same bytes")
				assert.Contains(t, out, "--keep-copy PATH")
			})
			t.Run("a dry run says which copy the restore will write", func(t *testing.T) {
				out, err := requestsNothing(t, restoreWith("--dry-run", "--keep-copy", "c:/data/x.txt"))
				require.NoError(t, err, out)
				assert.Contains(t, out, "Would write one copy of each, leaving out 1 copy(ies) of files a version records under "+
					"two spellings of its source root")
				assert.Contains(t, out, `C:\Data\x.txt: left out for c:\data\x.txt, which --keep-copy names`)
			})
			t.Run("a --json dry run says so too", func(t *testing.T) {
				out, err := requestsNothing(t, restoreWith("--dry-run", "--json"))
				require.NoError(t, err, out)
				assert.Contains(t, out, `"would_refuse":"1 file(s) that one version records under two spellings`)
				out, err = requestsNothing(t, restoreWith("--dry-run", "--json", "--keep-copy", "c:/data/x.txt"))
				require.NoError(t, err, out)
				assert.Contains(t, out, `"copies_left_out":1`)
			})
		})
	}

	t.Run("browse", func(t *testing.T) {
		out, err := requestsNothing(t, func() (string, error) {
			return runOut(t, newBrowseCmd(selectAllFiles), url, t.TempDir(), "--keep-copy", "c:/data/nope.txt", "--region", testRegion)
		})
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v\n%s", err, out)

		out, err = requestsNothing(t, func() (string, error) {
			return runOut(t, newBrowseCmd(selectAllFiles), url, t.TempDir(), "--region", testRegion)
		})
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrTwoCopies, "none, where the restore needs one: %v\n%s", err, out)
	})
}

// TestDownload_ADryRunSaysWhatItDoesWithTwoCopies pins M2 for download's
// dry run, which said nothing of the copies a download would refuse or
// leave out, and didn't check --keep-copy; and a download that will be
// refused is refused before it creates its output directory.
func TestDownload_ADryRunSaysWhatItDoesWithTwoCopies(t *testing.T) {
	e := newUploadEmulator(t)
	const older, newer = "cargoship-test 1972 A0, the older copy\n", "cargoship-test 1972 A, the newer\n"
	url, _ := twoCopies1972(t, e, "keep-copy-download-dry-1972", older, newer)

	dest := filepath.Join(t.TempDir(), "new")
	out, err := runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
	require.ErrorIs(t, err, manifest.ErrTwoCopies, out)
	assert.NoDirExists(t, dest, "a download that is refused creates nothing")

	out, err = runOut(t, NewDownloadCmd(), url, "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Would refuse: 1 file(s) that one version records under two spellings of its source root")

	out, err = runOut(t, NewDownloadCmd(), url, "--dry-run", "--keep-copy", "c:/data/x.txt", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, `C:\Data\x.txt: left out for c:\data\x.txt, which --keep-copy names`)

	out, err = runOut(t, NewDownloadCmd(), url, "--dry-run", "--keep-copy", "c:/data/nope.txt", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v\n%s", err, out)
}

// keepCopyExampleRE matches the --keep-copy a note offers for x.txt: one of
// its copies in slash form.
var keepCopyExampleRE = regexp.MustCompile(`such as --keep-copy (C:/Data|c:/data)/x\.txt`)

// TestListAndVerify_SayWhatARestoreDoesWithTwoCopies pins #2017 review round
// 2's M3: list and verify said nothing of a file that a version records under
// two spellings of its root, so the first a user heard of it was a refused
// restore. Each now says on stderr, for each such file, whether a restore
// writes one copy (the same bytes) or refuses it without --keep-copy, and
// `list --json` gains root_spelling_copies. The note changes no exit code.
func TestListAndVerify_SayWhatARestoreDoesWithTwoCopies(t *testing.T) {
	e := newUploadEmulator(t)
	const older, newer = "cargoship-test 1972 A0, the older copy\n", "cargoship-test 1972 A, the newer\n"
	differ, _ := twoCopies1972(t, e, "two-copies-list-1972", older, newer)
	const body = "cargoship-test 1972 one file's bytes\n"
	same, _ := twoCopies1972(t, e, "same-copies-list-1972", body, body)

	for _, cmd := range []string{"list", "verify"} {
		t.Run(cmd, func(t *testing.T) {
			stdout, stderr, err := runRootSplit(t, cmd, differ, "--region", testRegion)
			require.NoError(t, err, "the note changes no exit code:\n%s\n%s", stdout, stderr)
			assert.Contains(t, stderr, "records 1 file under two spellings of its source root")
			assert.Contains(t, stderr, `x.txt: "C:\\Data\\x.txt" (39 bytes, modified `)
			assert.Contains(t, stderr, `or "c:\\data\\x.txt" (33 bytes, modified `)
			assert.Contains(t, stderr, "not recorded as the same bytes: a restore refuses it until --keep-copy names one")
			assert.Regexp(t, keepCopyExampleRE, stderr)
			assert.NotContains(t, stdout, "two spellings", "the note is on stderr")

			stdout, stderr, err = runRootSplit(t, cmd, same, "--region", testRegion)
			require.NoError(t, err, "%s\n%s", stdout, stderr)
			assert.Contains(t, stderr, `the same bytes, so a restore writes "C:\\Data\\x.txt"`)
		})
	}

	stdout, stderr, err := runRootSplit(t, "list", differ, "--json", "--region", testRegion)
	require.NoError(t, err, stderr)
	assert.Contains(t, stderr, "records 1 file under two spellings of its source root")
	var doc struct {
		Copies []struct {
			Path    string   `json:"path"`
			Copies  []string `json:"copies"`
			Written string   `json:"restores_copy"`
			Refused bool     `json:"restore_refused"`
		} `json:"root_spelling_copies"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &doc), stdout)
	require.Len(t, doc.Copies, 1, stdout)
	assert.Equal(t, "x.txt", doc.Copies[0].Path)
	assert.ElementsMatch(t, []string{`C:\Data\x.txt`, `c:\data\x.txt`}, doc.Copies[0].Copies)
	assert.Empty(t, doc.Copies[0].Written)
	assert.True(t, doc.Copies[0].Refused, "a restore refuses it")

	stdout, stderr, err = runRootSplit(t, "list", same, "--json", "--region", testRegion)
	require.NoError(t, err, stderr)
	require.NoError(t, json.Unmarshal([]byte(stdout), &doc), stdout)
	require.Len(t, doc.Copies, 1, stdout)
	assert.Equal(t, `C:\Data\x.txt`, doc.Copies[0].Written)
	assert.False(t, doc.Copies[0].Refused)
}
