//go:build integration

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDVCStatus_LocalPathIsADirectory pins #1829 review round 2: a LOCAL_PATH
// that is a regular file, or that doesn't exist, had every file of the
// manifest reported "missing", without a word about LOCAL_PATH. It is a usage
// error, before the manifest is read.
func TestDVCStatus_LocalPathIsADirectory(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1829 local path\n"})
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/dvc-local-1829", "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	url := "s3://" + e.bucket + "/dvc-local-1829/uploads/" + uploadIDFromKeys(t, "dvc-local-1829", e.keys(t, "dvc-local-1829"))

	file := filepath.Join(t.TempDir(), "a.txt")
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test 1829 local path\n"), 0o600))
	for _, tc := range []struct{ name, path, saying string }{
		{"a regular file", file, "isn't a directory"},
		{"a path that doesn't exist", filepath.Join(t.TempDir(), "absent"), "doesn't exist"},
		{"a path below a regular file", filepath.Join(file, "sub"), "doesn't exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runOut(t, NewDVCCmd(), "status", tc.path, url, "--region", testRegion)
			require.Error(t, err, out)
			assert.True(t, errors.Is(err, ErrUsage), "a usage error: %v", err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.Contains(t, err.Error(), "LOCAL_PATH "+tc.path+" "+tc.saying)
			assert.NotContains(t, out, "missing", "no file's status")
		})
	}

	// The control: the directory, and a link to it.
	out, err = runOut(t, NewDVCCmd(), "status", src, url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "  unchanged    a.txt\n")
	link := filepath.Join(t.TempDir(), "src")
	if err := os.Symlink(src, link); err != nil {
		t.Logf("no link to the source (%v); its row is skipped", err)
		return
	}
	out, err = runOut(t, NewDVCCmd(), "status", link, url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "  unchanged    a.txt\n", "a link to the directory is one")
}
