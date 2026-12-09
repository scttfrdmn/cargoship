//go:build integration

package cmd

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// asSavedBefore052 rewrites job's file in the job store as a job saved
// before v0.52.0 holds it, which records no existing-file policy.
func asSavedBefore052(t *testing.T, job *restore.Job) {
	t.Helper()
	dir, err := restore.DefaultStoreDir()
	require.NoError(t, err)
	p := filepath.Join(dir, job.ID+".json")
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	delete(raw, "overwrite")
	delete(raw, "skip_existing")
	data, err = json.MarshalIndent(raw, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p, data, 0o600))
}

// TestRestoreJobsDownload_ExistingFilePolicy pins #2128's review. Since
// #2128 a restore from Glacier refuses a file already at the destination
// before it requests a retrieval, so a restore told --overwrite or
// --skip-existing passes, pays for the retrieval and, without --wait, saves
// a job. The job didn't record the policy, so its download, without the flag
// again, refused the file (#915), after the retrieval was paid for: the flag
// was accepted, then ignored. The job records it now, and its download
// applies it, unless the download passes its own, which replaces it. A job
// saved before v0.52.0 records none, so its download refuses as before, and
// stays ready for a run with the flag.
func TestRestoreJobsDownload_ExistingFilePolicy(t *testing.T) {
	const there, archived, other = "cargoship-test 2128 the file there\n",
		"cargoship-test 2128 a, as uploaded\n", "cargoship-test 2128 b\n"
	for _, tc := range []struct {
		name     string
		restore  string   // the restore's policy flag
		download []string // the download's
		before   bool     // the job is saved as before v0.52.0
		want     string   // a.txt after the download
	}{
		{"the restore's --overwrite, saved with its job", "--overwrite", nil, false, archived},
		{"the restore's --skip-existing, saved with its job", "--skip-existing", nil, false, there},
		{"the download's --skip-existing replaces the job's --overwrite", "--overwrite", []string{"--skip-existing"}, false, there},
		{"the download's --overwrite replaces the job's --skip-existing", "--skip-existing", []string{"--overwrite"}, false, archived},
		{"a job saved before v0.52.0 refuses, as before", "--overwrite", nil, true, archived},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
			const prefix = "existing-job-2128"
			src := writeSourceTree(t, map[string]string{"a.txt": archived, "b.txt": other})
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

			dest := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dest, "a.txt"), []byte(there), 0o600))
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all", tc.restore)
			require.Error(t, err, out)
			require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
			require.NotZero(t, proxy.restores.Load(), "the restore requests the retrieval")

			thaw()
			store, job := onlyJob(t)
			job.Status = restore.JobStatusReady
			require.NoError(t, store.Save(job))
			if tc.before {
				asSavedBefore052(t, job)
				out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
				require.Error(t, err, "a job saved before v0.52.0 records no policy:\n%s", out)
				assert.ErrorIs(t, err, manifest.ErrExistingFiles)
				_, job = onlyJob(t)
				assert.Equal(t, restore.JobStatusReady, job.Status, "a refused download leaves the job ready for a run with the flag: %s", job.Error)
				assert.Equal(t, there, readOr(t, dest, "a.txt"), "a refused download writes nothing")
				assert.Empty(t, readOr(t, dest, "b.txt"), "a refused download writes nothing")
				tc.download = []string{tc.restore}
			}
			out, err = runOut(t, newRestoreJobsDownloadCmd(), append([]string{job.ID}, tc.download...)...)
			require.NoError(t, err, "no #915 refusal:\n%s", out)
			_, job = onlyJob(t)
			assert.Equal(t, restore.JobStatusComplete, job.Status, job.Error)
			assert.Equal(t, tc.want, readOr(t, dest, "a.txt"))
			assert.Equal(t, other, readOr(t, dest, "b.txt"))
		})
	}
}

// readyJob2128 uploads a.txt (archived) and b.txt (other) to the emulator,
// archives them, and makes a restore of the upload into dest, an empty
// directory, with policy and without --wait, which requests their
// retrieval and saves a job. The job is returned ready, the retrieval
// made.
func readyJob2128(t *testing.T, prefix, archived, other, dest string, policy ...string) *restore.Job {
	t.Helper()
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": archived, "b.txt": other})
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
	thaw()
	store, job := onlyJob(t)
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	return job
}

// TestRestoreJobsDownload_SavedPolicyAppliesToItsOwnDirectory pins #2128's
// review, Low 1. A job records its restore's --overwrite, and its download
// applies it. Under --output, the download writes to a directory the restore
// never named, which its pre-flight never looked at, and it applied the
// restore's --overwrite there too: it replaced an unrelated a.txt. The saved
// policy applies now only to the job's own directory, given again with
// --output or not. Under --output elsewhere only the download's own flags
// count, so a file there is refused (#915) unless it passes one, and the job
// stays ready. A download that applies the saved policy says so.
func TestRestoreJobsDownload_SavedPolicyAppliesToItsOwnDirectory(t *testing.T) {
	const unrelated, archived, other = "cargoship-test 2128 an unrelated a.txt\n",
		"cargoship-test 2128 a, as uploaded\n", "cargoship-test 2128 b\n"
	const said = "was saved with --overwrite"
	for _, tc := range []struct {
		name string
		// to is where the download writes: "" for no --output, "own" for an
		// --output that names the job's own directory, "elsewhere" for one
		// that names another.
		to      string
		flags   []string // the download's own
		refused bool
		said    bool // it says it applies the job's --overwrite
	}{
		{name: "--output elsewhere, with no flag of the download's", to: "elsewhere", refused: true},
		{name: "--output elsewhere, with the download's own --overwrite", to: "elsewhere", flags: []string{"--overwrite"}},
		{name: "no --output", said: true},
		{name: "--output naming the job's own directory", to: "own", said: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
			dest := t.TempDir()
			job := readyJob2128(t, "existing-output-2128", archived, other, dest, "--overwrite")
			require.True(t, job.Overwrite, "the job records the restore's --overwrite")

			at, args := dest, []string{job.ID}
			switch tc.to {
			case "own":
				args = append(args, "--output", dest+string(filepath.Separator))
			case "elsewhere":
				at = t.TempDir()
				args = append(args, "--output", at)
			}
			// Put there since the restore's pre-flight, which found dest empty.
			require.NoError(t, os.WriteFile(filepath.Join(at, "a.txt"), []byte(unrelated), 0o600))

			out, err := runOut(t, newRestoreJobsDownloadCmd(), append(args, tc.flags...)...)
			t.Log(out)
			_, job = onlyJob(t)
			if tc.refused {
				assert.ErrorIs(t, err, manifest.ErrExistingFiles, "the restore's --overwrite doesn't apply to %s", at)
				assert.Equal(t, unrelated, readOr(t, at, "a.txt"), "the unrelated a.txt is kept")
				assert.Empty(t, readOr(t, at, "b.txt"), "a refused download writes nothing")
				assert.Equal(t, restore.JobStatusReady, job.Status, "a refused download leaves the job ready: %s", job.Error)
				// The download saved its --output with the job, so one with no
				// --output writes there next, and the job's --overwrite was
				// never given for that directory either.
				out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
				assert.ErrorIs(t, err, manifest.ErrExistingFiles, "the next download, with no --output:\n%s", out)
				assert.Equal(t, unrelated, readOr(t, at, "a.txt"), "the unrelated a.txt is kept by the next download")
				assert.NotContains(t, out, said)
			} else {
				require.NoError(t, err, out)
				assert.Equal(t, archived, readOr(t, at, "a.txt"))
				assert.Equal(t, other, readOr(t, at, "b.txt"))
				assert.Equal(t, restore.JobStatusComplete, job.Status, job.Error)
			}
			if tc.said {
				assert.Contains(t, out, said, "it says it applies the job's --overwrite")
			} else {
				assert.NotContains(t, out, said)
			}
		})
	}
}
