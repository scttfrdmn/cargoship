//go:build integration && unix

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDVCStatus_OneLineForTheFilesItDoesntCompare pins #1829's dvc status
// wording on a checkout of links, as a DVC symlink cache checks one out.
// Each link printed the upload's `refusing to read "…": path is now a
// symlink (source-file TOCTOU)`, a line per file about a scan dvc status
// doesn't do. Each one's status says it isn't a regular file, and one line
// sums them up.
func TestDVCStatus_OneLineForTheFilesItDoesntCompare(t *testing.T) {
	e := newUploadEmulator(t)
	files := map[string]string{"a.txt": "cargoship-test 1829 a\n", "d/b.txt": "cargoship-test 1829 b\n"}
	src := writeSourceTree(t, files)
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/dvc-links-1829", "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	url := "s3://" + e.bucket + "/dvc-links-1829/uploads/" + uploadIDFromKeys(t, "dvc-links-1829", e.keys(t, "dvc-links-1829"))

	// The checkout: each file a link into a cache that holds its content.
	cache, checkout := t.TempDir(), t.TempDir()
	for name, content := range files {
		cached := filepath.Join(cache, strings.ReplaceAll(name, "/", "_"))
		require.NoError(t, os.WriteFile(cached, []byte(content), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(checkout, filepath.Dir(name)), 0o700))
		require.NoError(t, os.Symlink(cached, filepath.Join(checkout, name)))
	}

	out, err = runOut(t, NewDVCCmd(), "status", checkout, url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Equal(t, 2, strings.Count(out, statusNotRegular), "each link's status:\n%s", out)
	assert.Equal(t, 1, strings.Count(out, "warning: dvc status: 2 file(s) aren't regular files, so they weren't compared."),
		"one line for both:\n%s", out)
	assert.NotContains(t, out, "TOCTOU", "the upload's words")
	assert.NotContains(t, out, "refusing to read")
}
