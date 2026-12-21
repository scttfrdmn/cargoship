//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDryRun_RefusesWhatTheRunReadsAlone pins the #2634 review's items 1
// and 2: a dry run exits 1 exactly when the run would, so it judges the
// objects the run reads, as the run's reads judge them, and no others.
//
//   - It judged the whole chain (CheckHead), whatever the run read. A read of
//     data outside KMS, which shows nothing of a plaintext manifest, is
//     read through a version refused for its data under KMS, so a restore
//     or download of only such a file exits 0, and its dry run exited 1.
//   - download --dry-run judged every file selected, though --skip-existing
//     keeps those already at the destination, and a download that keeps
//     them all reads nothing and exits 0. restore --dry-run left them out
//     already (glacierPreflight).
func TestDryRun_RefusesWhatTheRunReadsAlone(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	d := e.newDowngraded2148(t, "dry-run-reads-2617", map[string]string{
		"a.txt": "cargoship-test 2617 a, under the key\n",
		"b.txt": "cargoship-test 2617 b, outside KMS\n",
	})
	e.inClass(t, s3types.StorageClassStandard, d.objects["b.txt"]) // rewritten outside KMS
	a, b := d.paths["a.txt"], d.paths["b.txt"]

	restoreRun := func(t *testing.T, dest string, args ...string) (string, error) {
		t.Helper()
		return runOut(t, NewRestoreCmd(), append([]string{d.url, dest, "--region", testRegion}, args...)...)
	}
	downloadRun := func(t *testing.T, dest string, args ...string) (string, error) {
		t.Helper()
		return runOut(t, NewDownloadCmd(), append([]string{d.url, dest, "--region", testRegion}, args...)...)
	}
	readers := []struct {
		name string
		run  func(t *testing.T, dest string, args ...string) (string, error)
		file string // the flag that selects one file
	}{
		{"restore", restoreRun, "--file"},
		{"download", downloadRun, "--files"},
	}

	for _, rd := range readers {
		t.Run(rd.name+" of a file outside KMS", func(t *testing.T) {
			out, err := rd.run(t, t.TempDir(), rd.file, b)
			require.NoError(t, err, "the run reads it: %s", out)

			out, err = rd.run(t, t.TempDir(), rd.file, b, "--dry-run")
			assert.NoError(t, err, "and so its dry run exits 0:\n%s", out)
		})
		t.Run(rd.name+" of a file under the key", func(t *testing.T) {
			out, err := rd.run(t, t.TempDir(), rd.file, a)
			require.Error(t, err, out)
			require.ErrorIs(t, err, manifest.ErrManifestDowngrade, "the run refuses it")

			dest := t.TempDir()
			out, err = rd.run(t, dest, rd.file, a, "--dry-run")
			require.Error(t, err, "and so its dry run exits 1:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
			assert.ErrorContains(t, err, "dry run: "+rd.name+" refused: ")
			assertNoFiles(t, dest)
		})
		t.Run(rd.name+" --skip-existing keeping every file", func(t *testing.T) {
			dest := t.TempDir()
			there := filepath.Join(dest, filepath.Base(a))
			require.NoError(t, os.WriteFile(there, []byte("cargoship-test 2617: already there\n"), 0o600))

			out, err := rd.run(t, dest, rd.file, a, "--skip-existing")
			require.NoError(t, err, "the run reads nothing: %s", out)

			out, err = rd.run(t, dest, rd.file, a, "--skip-existing", "--dry-run")
			assert.NoError(t, err, "and so its dry run exits 0:\n%s", out)
			got, rerr := os.ReadFile(there)
			require.NoError(t, rerr)
			assert.Equal(t, "cargoship-test 2617: already there\n", string(got))
		})
	}
}
