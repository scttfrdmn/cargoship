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
// sums them up. #1829 review round 2: the line counts only those, among
// files with every other status, and comes after the results, as JSON too.
func TestDVCStatus_OneLineForTheFilesItDoesntCompare(t *testing.T) {
	e := newUploadEmulator(t)
	files := map[string]string{
		"a.txt": "cargoship-test 1829 a\n", "d/b.txt": "cargoship-test 1829 b\n", // links in the checkout
		"c.txt": "cargoship-test 1829 c\n", // unchanged
		"m.txt": "cargoship-test 1829 m\n", // modified
		"g.txt": "cargoship-test 1829 g\n", // missing
	}
	src := writeSourceTree(t, files)
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/dvc-links-1829", "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	url := "s3://" + e.bucket + "/dvc-links-1829/uploads/" + uploadIDFromKeys(t, "dvc-links-1829", e.keys(t, "dvc-links-1829"))

	// The checkout: a.txt and d/b.txt links into a cache that holds their
	// content.
	cache, checkout := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.txt", "d/b.txt"} {
		cached := filepath.Join(cache, strings.ReplaceAll(name, "/", "_"))
		require.NoError(t, os.WriteFile(cached, []byte(files[name]), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(checkout, filepath.Dir(name)), 0o700))
		require.NoError(t, os.Symlink(cached, filepath.Join(checkout, name)))
	}
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "c.txt"), []byte(files["c.txt"]), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "m.txt"), []byte("cargoship-test 1829 changed\n"), 0o600))

	summary := "warning: dvc status: 2 files aren't regular files, so they weren't compared."
	out, err = runOut(t, NewDVCCmd(), "status", checkout, url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Equal(t, 2, strings.Count(out, statusNotRegular), "each link's status:\n%s", out)
	for _, line := range []string{"  unchanged    c.txt\n", "  modified     m.txt\n", "  missing      g.txt\n"} {
		assert.Contains(t, out, line, "the other statuses")
	}
	assert.Equal(t, 1, strings.Count(out, summary), "one line for both links, not the other statuses:\n%s", out)
	assert.NotContains(t, out, "TOCTOU", "the upload's words")
	assert.NotContains(t, out, "refusing to read")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	assert.True(t, strings.HasPrefix(lines[len(lines)-1], summary), "after the results:\n%s", out)

	out, err = runOut(t, NewDVCCmd(), "status", checkout, url, "--region", testRegion, "--json")
	require.NoError(t, err, out)
	lines = strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 2, out)
	assert.True(t, strings.HasPrefix(lines[len(lines)-1], summary), "after the JSON:\n%s", out)
	assert.True(t, strings.HasPrefix(lines[len(lines)-2], "["), "the JSON, on the line before:\n%s", out)
}
