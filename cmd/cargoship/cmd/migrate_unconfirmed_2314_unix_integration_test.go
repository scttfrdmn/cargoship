//go:build integration && unix

package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestMigrate_UnconfirmedManifestSaysSo pins the #2314 review's item 5: a
// migration whose final manifest may or may not be stored (#1622: its write
// failed, and reading it back failed too) said only "migration failed:
// upload failed: pipeline completed with errors: 1 errors". It named neither
// the upload nor that its manifest may be stored, so a re-run stored the
// archive again as a second upload. The error says so, and how to finish:
// check the upload, or with --keep-temp, `cargoship resume` it.
func TestMigrate_UnconfirmedManifestSaysSo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keepTemp bool
	}{
		{"the extracted files removed", false},
		{"--keep-temp", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const key = "legacy/archive-unconfirmed-2314.tar.gz"
			prefix := "migrate-unconfirmed-2314"
			if tc.keepTemp {
				prefix += "-keep"
			}
			putLegacyArchive(t, e, key, map[string]string{"a.txt": "cargoship-test 2314 a\n", "sub/b.txt": "cargoship-test 2314 b\n"})
			lp := newLostManifestProxy(t, e, prefix, true)
			useEndpoint(t, lp.url)
			var args []string
			if tc.keepTemp {
				args = append(args, "--keep-temp")
			}

			r := e.migrateCmd(key, prefix, t.TempDir(), args...)
			manifestKey, _, stored, reads := lp.counts()
			require.True(t, stored, "the proxy must have stored the manifest")
			require.Positive(t, reads, "the upload must have tried to read its manifest back")
			id := newUploadIn(prefix, manifestKey)
			require.NotEmpty(t, id)
			t.Cleanup(func() { _ = resume.DeleteState(id) })

			require.Error(t, r.err, r.out)
			t.Logf("error: %v", r.err)
			assert.Equal(t, ExitError, ExitCode(r.err))
			assert.ErrorContains(t, r.err, "upload "+id+": the final manifest")
			assert.ErrorContains(t, r.err, "may or may not be stored")
			assert.ErrorContains(t, r.err, "The original archive is kept")
			assert.ErrorContains(t, r.err, "a second upload", "the error warns that a re-run stores the archive again")
			assert.NotContains(t, r.err.Error(), "pipeline completed with errors")
			useEndpoint(t, substrateURL)
			_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			assert.NoError(t, err, "the original archive is kept")

			if !tc.keepTemp {
				assert.ErrorContains(t, r.err, "check whether upload "+id+" is stored with `cargoship verify s3://"+
					e.bucket+"/"+prefix+"/uploads/"+id+"`")
				assert.ErrorContains(t, r.err, "its local resume state is removed with them")
				assert.False(t, resume.StateExists(id), "the state of the removed files is removed")
				return
			}
			assert.ErrorContains(t, r.err, "the extracted files are kept in ")
			assert.ErrorContains(t, r.err, "Run `cargoship resume "+id+"`: it writes the manifest from the kept files")
			// On a working network the resume finds the manifest stored.
			out, err := runResumeCmd(t, id)
			require.NoError(t, err, out)
			assert.Contains(t, out, "already completed")
		})
	}
}
