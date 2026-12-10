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

// TestRestoreJobsCheck_RefusesBeforeRequestingAgain pins #2128's review.
// `restore jobs check` requests a job's retrievals again when it finds a
// chunk archived again, its restored copy expired. That is a retrieval paid
// for again, and it was requested without the checks the restore makes
// first, so a download that would be refused as a whole, here for a file
// put at the destination since, paid again, and was refused only when it
// ran. The check now makes them first, with the job's recorded settings, and
// requests nothing when the download would be refused. The job stays
// pending, for a check once the destination allows it. A job whose restore
// was told --overwrite, recorded with it, is requested again.
func TestRestoreJobsCheck_RefusesBeforeRequestingAgain(t *testing.T) {
	const there, archived, other = "cargoship-test 2128 the file there\n",
		"cargoship-test 2128 a, as uploaded\n", "cargoship-test 2128 b\n"
	for _, tc := range []struct {
		name    string
		policy  []string // the restore's
		refused bool
	}{
		{"a file there since, which the job's download refuses", nil, true},
		{"one the restore's --overwrite, saved with the job, replaces", []string{"--overwrite"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
			const prefix = "existing-check-2128"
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
			// Never thawed: the proxy answers RestoreObject without passing it
			// on, so each check finds the chunks archived, as when a restored
			// copy has expired.
			_ = e.freeze(t, objects...)
			proxy := newGlacierProxy(t)
			t.Setenv("AWS_ENDPOINT_URL", proxy.url)

			dest := t.TempDir()
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			out, err = runOut(t, NewRestoreCmd(), append([]string{url, dest, "--region", testRegion, "--all"}, tc.policy...)...)
			require.Error(t, err, out)
			require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
			requested := proxy.restores.Load()
			require.NotZero(t, requested, "the restore requests the retrievals")
			require.NoError(t, os.WriteFile(filepath.Join(dest, "a.txt"), []byte(there), 0o600))

			_, job := onlyJob(t)
			out, err = runOut(t, newRestoreJobsCheckCmd(), job.ID)
			require.Error(t, err, out)
			if tc.refused {
				assert.Equal(t, 1, ExitCode(err), "a check that failed: %v\n%s", err, out)
				assert.Contains(t, out, "1 file(s) already exist at the destination and would be replaced (a.txt)")
				assert.Contains(t, out, "no retrieval was requested")
				assert.Equal(t, requested, proxy.restores.Load(), "RestoreObject requests sent again (each one is a billed retrieval)")
			} else {
				assert.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
				assert.Greater(t, proxy.restores.Load(), requested, "the retrievals are requested again")
			}
			_, job = onlyJob(t)
			assert.Equal(t, restore.JobStatusPendingGlacier, job.Status, job.Error)
			assert.Equal(t, there, readOr(t, dest, "a.txt"), "the check writes nothing")
			assert.Empty(t, readOr(t, dest, "b.txt"), "the check writes nothing")
		})
	}
}
