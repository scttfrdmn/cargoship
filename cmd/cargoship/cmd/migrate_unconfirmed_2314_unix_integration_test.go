//go:build integration && unix

package cmd

import (
	"context"
	"io"
	"os"
	"path/filepath"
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
// archive again as a second upload. The error says so, and how to finish.
//
// #3136 review, round 1: without --keep-temp, the extracted files were
// removed, and the way on was to verify the upload and, if it wasn't stored,
// `cargoship delete` it. A manifest whose write S3 got and didn't answer can
// be stored after a read found nothing at its key (#3136), and then names
// what the delete removed. The migration keeps its extracted files and
// resume state, with --keep-temp or without, and the way on is
// `cargoship resume`, which deletes nothing: it writes the manifest if it
// isn't stored, and says the upload already completed if it is.
func TestMigrate_UnconfirmedManifestSaysSo(t *testing.T) {
	files := map[string]string{"a.txt": "cargoship-test 2314 a\n", "sub/b.txt": "cargoship-test 2314 b\n"}
	for _, tc := range []struct {
		name     string
		keepTemp bool
		// pending: each write of the manifest is dropped unanswered, and
		// the read finds nothing at the key; else the first is stored, and
		// the read fails.
		pending bool
	}{
		{"stored, the read fails", false, false},
		{"stored, the read fails, --keep-temp", true, false},
		{"unanswered, nothing there yet", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const key = "legacy/archive-unconfirmed-2314.tar.gz"
			prefix := "migrate-unconfirmed-2314"
			if tc.keepTemp {
				prefix += "-keep"
			}
			if tc.pending {
				prefix += "-pending"
			}
			putLegacyArchive(t, e, key, files)
			var manifestKey string
			var stored bool
			var reads int
			var counts func()
			if tc.pending {
				dp := newDroppedManifestProxy(t, e, prefix, 0, false)
				useEndpoint(t, dp.url)
				counts = func() { manifestKey, _, reads = dp.counts() }
			} else {
				lp := newLostManifestProxy(t, e, prefix, true)
				useEndpoint(t, lp.url)
				counts = func() { manifestKey, _, stored, reads = lp.counts() }
			}
			var args []string
			if tc.keepTemp {
				args = append(args, "--keep-temp")
			}
			tempDir := t.TempDir()

			r := e.migrateCmd(key, prefix, tempDir, args...)
			counts()
			require.Equal(t, !tc.pending, stored, "the proxy stores the manifest only when the read fails")
			require.Positive(t, reads, "the upload must have tried to read its manifest back")
			id := newUploadIn(prefix, manifestKey)
			require.NotEmpty(t, id)
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

			require.Error(t, r.err, r.out)
			t.Logf("error: %v", r.err)
			assert.Equal(t, ExitError, ExitCode(r.err))
			assert.ErrorContains(t, r.err, "upload "+id+": the final manifest")
			assert.ErrorContains(t, r.err, "may or may not be stored")
			assert.ErrorContains(t, r.err, "The original archive is kept")
			assert.ErrorContains(t, r.err, "a second upload", "the error warns that a re-run stores the archive again")
			assert.NotContains(t, r.err.Error(), "pipeline completed with errors")
			assert.NotContains(t, r.err.Error(), "`cargoship delete`", "a delete can remove what a late manifest names")
			assert.ErrorContains(t, r.err, "the extracted files are kept in ")
			assert.ErrorContains(t, r.err, "Run `cargoship resume "+id+"`: it writes the manifest from the kept files")
			assert.True(t, resume.StateExists(id), "the resume state of the kept files is kept")
			extracted, err := filepath.Glob(filepath.Join(tempDir, "cargoship-migrate-*"))
			require.NoError(t, err)
			require.Len(t, extracted, 1, "the extracted files are kept, with --keep-temp or without")
			useEndpoint(t, substrateURL)
			_, err = e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			assert.NoError(t, err, "the original archive is kept")

			// On a working network the resume finds the manifest stored, or
			// writes it.
			out, err := runResumeCmd(t, id)
			require.NoError(t, err, out)
			if !tc.pending {
				assert.Contains(t, out, "already completed")
			}
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, dest, "--region", testRegion, "--all")
			require.NoError(t, err, out)
			for rel, body := range files {
				got, rerr := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
				if assert.NoError(t, rerr, "%s must restore:\n%s", rel, out) {
					assert.Equal(t, body, string(got), rel)
				}
			}
		})
	}
}
