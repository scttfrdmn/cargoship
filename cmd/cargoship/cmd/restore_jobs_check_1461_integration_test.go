//go:build integration

package cmd

import (
	"bytes"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// savePendingJob saves a restore job waiting on Glacier for chunkKeys in
// bucket, in a job store of the test's own, of the file seedFrozenArchive
// seeds. #3170: every job records its upload and an absolute destination,
// so the check makes its download's checks first (#2128).
func savePendingJob(t *testing.T, id, bucket string, chunkKeys ...string) {
	t.Helper()
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	require.NoError(t, store.Save(&restore.Job{
		ID: id, Status: restore.JobStatusPendingGlacier, S3URL: "s3://" + bucket + "/archive/uploads/u-frozen",
		Prefix: "archive", UploadID: "u-frozen", OutputDir: t.TempDir(),
		Region: testRegion, Tier: "Standard", RestoreDays: 1, ChunkKeys: chunkKeys, Bucket: bucket,
		Selection: restore.SelectionCriteria{FilePaths: []string{"/src/frozen.txt"}}, CreatedAt: time.Now(),
	}))
}

// TestRestoreJobsCheck_ExitStatus pins #1461: `restore jobs check` exited 0
// when every check failed and while chunks were still pending, so a script
// couldn't tell a ready job from a failed or waiting one. A failed check is
// now exit 1 and a job still waiting is ExitPending (75), as restore exits.
func TestRestoreJobsCheck_ExitStatus(t *testing.T) {
	if substrateURL == "" {
		t.Skip("needs the emulator")
	}
	tests := []struct {
		name     string
		frozen   bool // the job's chunk is a GLACIER object, else the bucket doesn't exist
		wantCode int
	}{
		{"a chunk still pending is 75", true, ExitPending},
		{"a failed check is 1", false, ExitError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
			s3URL, _ := seedFrozenArchive(t)
			u, err := url.Parse(s3URL)
			require.NoError(t, err)
			bucket := u.Host
			if !tt.frozen {
				bucket = "cargoship-test-no-such-bucket-1461"
			}
			savePendingJob(t, "a3f2c1d4e5b6a7f8", bucket, "archive/uploads/u-frozen/shard-0/chunk-0.tar.zst")

			proxy := newGlacierProxy(t) // answers RestoreObject, which the emulator doesn't model
			t.Setenv("AWS_ENDPOINT_URL", proxy.url)
			t.Setenv("AWS_ACCESS_KEY_ID", "test")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

			var out bytes.Buffer
			var runErr error
			printed := captureStdout(t, func() {
				c := newRestoreJobsCheckCmd()
				c.SetArgs(nil)
				c.SetOut(&out)
				c.SetErr(&out)
				c.SilenceUsage, c.SilenceErrors = true, true
				runErr = c.Execute()
			})
			require.Error(t, runErr, "output:\n%s%s", printed, out.String())
			assert.Equal(t, tt.wantCode, ExitCode(runErr), "%v\n%s", runErr, printed)
			if tt.frozen {
				assert.Contains(t, printed, "still pending")
				assert.Equal(t, int64(1), proxy.restores.Load(), "the frozen chunk is re-requested")
			} else {
				assert.True(t, strings.Contains(runErr.Error(), "1 of 1 restore job check(s) failed"), "%v", runErr)
			}
		})
	}
}
