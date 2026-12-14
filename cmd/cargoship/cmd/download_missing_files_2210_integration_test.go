//go:build integration

package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDownload_MissingFilesFailTheDownload pins #2210: download --files
// a.txt,missing.txt warned that missing.txt isn't in the manifest, then said
// "Download complete!" and exited 0, though a file it was asked for wasn't
// downloaded. restore --file a.txt --file missing.txt says "restore
// incomplete: 1 of 2 file(s) failed" and exits 1, and download now does too,
// with a.txt still downloaded.
func TestDownload_MissingFilesFailTheDownload(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2210 a\n",
		"b.txt": "cargoship-test 2210 b\n",
	})
	const prefix = "dl-missing-2210"
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + uploadIDFromKeys(t, prefix, e.keys(t, prefix))

	download := func(t *testing.T, args ...string) (string, string, error) {
		t.Helper()
		dir := t.TempDir()
		c := NewDownloadCmd()
		c.SetArgs(append([]string{url, dir, "--region", testRegion}, args...))
		c.SilenceUsage, c.SilenceErrors = true, true
		var runErr error
		out := captureStdout(t, func() { runErr = c.Execute() })
		return dir, out, runErr
	}

	t.Run("one of two missing", func(t *testing.T) {
		dir, out, err := download(t, "--files", "a.txt,missing.txt")
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "download incomplete: 1 of 2 file(s) failed")
		assert.Contains(t, err.Error(), "missing.txt: not found in manifest")
		assert.NotContains(t, out, "Download complete!")
		assert.Contains(t, out, "Download incomplete: 1 of 2 file(s) failed")
		got, rerr := os.ReadFile(fileUnder(t, dir, "a.txt"))
		require.NoError(t, rerr, "the file that is there is still downloaded:\n%s", out)
		assert.Equal(t, "cargoship-test 2210 a\n", string(got))
	})
	t.Run("two of three missing", func(t *testing.T) {
		_, out, err := download(t, "--files", "nope1.txt,b.txt,nope2.txt")
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "download incomplete: 2 of 3 file(s) failed")
		assert.Contains(t, err.Error(), "nope1.txt: not found in manifest")
		assert.Contains(t, err.Error(), "nope2.txt: not found in manifest")
	})
	t.Run("all there", func(t *testing.T) {
		_, out, err := download(t, "--files", "a.txt,b.txt")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Download complete!")
	})
}
