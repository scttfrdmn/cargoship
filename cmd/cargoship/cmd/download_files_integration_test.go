//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDownload_FilesMatchLikeRestoreFile pins #1250: download --files looked
// each path up by exact match on the recorded path, which is the uploading
// host's absolute path, so the documented relative form (--files
// data/report.csv) found nothing while restore --file accepted it. --files
// now resolves as restore --file does: the recorded path, a unique path
// suffix, or a unique file name, with an ambiguous name refused.
func TestDownload_FilesMatchLikeRestoreFile(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{
		"sub/key.pem":   "cargoship-test key\n",
		"data/a.txt":    "cargoship-test data a\n",
		"other/a.txt":   "cargoship-test other a\n",
		"notes/b.md":    "cargoship-test b\n",
		"deep/x/y/c.go": "cargoship-test c\n",
	})
	const prefix = "dl-files"
	_, err := e.upload(t, src, prefix)
	require.NoError(t, err)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + uploadIDFromKeys(t, prefix, e.keys(t, prefix))

	download := func(t *testing.T, files string) (string, string, error) {
		t.Helper()
		dir := t.TempDir()
		c := NewDownloadCmd()
		c.SetArgs([]string{url, dir, "--files", files, "--region", testRegion})
		c.SilenceUsage, c.SilenceErrors = true, true
		var runErr error
		out := captureStdout(t, func() { runErr = c.Execute() })
		return dir, out, runErr
	}
	for _, tc := range []struct {
		name, files string
		want        map[string]string // base name -> content
	}{
		{"relative path", "sub/key.pem", map[string]string{"key.pem": "cargoship-test key\n"}},
		{"file name", "b.md", map[string]string{"b.md": "cargoship-test b\n"}},
		{"suffix that disambiguates", "data/a.txt", map[string]string{"a.txt": "cargoship-test data a\n"}},
		{"deeper suffix", "x/y/c.go", map[string]string{"c.go": "cargoship-test c\n"}},
		{"recorded absolute path", filepath.ToSlash(filepath.Join(src, "notes", "b.md")), map[string]string{"b.md": "cargoship-test b\n"}},
		{"several", "sub/key.pem,b.md", map[string]string{"key.pem": "cargoship-test key\n", "b.md": "cargoship-test b\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, out, err := download(t, tc.files)
			require.NoError(t, err, out)
			for base, body := range tc.want {
				got, rerr := os.ReadFile(fileUnder(t, dir, base))
				require.NoError(t, rerr, "%s not downloaded:\n%s", base, out)
				require.Equal(t, body, string(got))
			}
		})
	}

	t.Run("ambiguous name is refused", func(t *testing.T) {
		dir, out, err := download(t, "a.txt")
		require.Error(t, err, out)
		require.Contains(t, err.Error(), "matches 2 files")
		require.Empty(t, fileUnder(t, dir, "a.txt"), "nothing may be downloaded")
	})
	t.Run("no match", func(t *testing.T) {
		_, out, err := download(t, "nope.txt")
		require.Error(t, err, out)
		require.Contains(t, err.Error(), "none of the requested --files are in the manifest")
	})
}

// fileUnder returns the path of the regular file named base under dir, or "".
func fileUnder(t *testing.T, dir, base string) string {
	t.Helper()
	var found string
	require.NoError(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == base {
			found = p
		}
		return err
	}))
	return found
}
