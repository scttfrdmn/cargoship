//go:build integration

package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// runReader runs a reader command in-process with an empty stdin and returns
// its stdout.
func runReader(t *testing.T, c *cobra.Command, args ...string) (string, error) {
	t.Helper()
	in, err := os.Open(os.DevNull)
	require.NoError(t, err)
	orig := os.Stdin
	os.Stdin = in // shell reads its commands from stdin; EOF ends it
	defer func() { os.Stdin = orig; _ = in.Close() }()
	c.SetArgs(append(args, "--region", testRegion))
	c.SilenceUsage = true
	var runErr error
	out := captureStdout(t, func() { runErr = c.Execute() })
	return out, runErr
}

// findByBase returns the path of the regular file named base under dir, or "".
func findByBase(t *testing.T, dir, base string) string {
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

// TestReaders_BucketRootAndPrefixedUploadURLs pins #1238 against the emulator:
// the URL upload prints, s3://bucket/uploads/<id> for an upload to a bucket
// root, used to 404 in restore, download, shell and the dvc commands, which
// took the whole "uploads/<id>" for the upload ID. The prefixed form must keep
// working.
func TestReaders_BucketRootAndPrefixedUploadURLs(t *testing.T) {
	e := newUploadEmulator(t)
	const body = "cargoship-test bucket-root reader\n"
	src := writeSourceTree(t, map[string]string{"a.txt": body, "sub/b.txt": "cargoship-test b\n"})

	for _, tc := range []struct{ name, prefix string }{
		{"bucket root", ""},
		{"prefixed", "team/data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.upload(t, src, tc.prefix)
			require.NoError(t, err)
			uploads := "uploads"
			if tc.prefix != "" {
				uploads = tc.prefix + "/uploads"
			}
			id := onlyUploadID(t, uploads+"/", e.keys(t, uploads))
			url := "s3://" + e.bucket + "/" + uploads + "/" + id
			require.Equal(t, uploadURL(e.bucket, tc.prefix, id), url, "the URL upload prints")

			t.Run("restore", func(t *testing.T) {
				dir := t.TempDir()
				out, err := runReader(t, NewRestoreCmd(), url, dir, "--file", "a.txt")
				require.NoError(t, err, out)
				got, err := os.ReadFile(findByBase(t, dir, "a.txt"))
				require.NoError(t, err)
				require.Equal(t, body, string(got))
			})
			t.Run("download", func(t *testing.T) {
				dir := t.TempDir()
				out, err := runReader(t, NewDownloadCmd(), url, dir)
				require.NoError(t, err, out)
				require.NotEmpty(t, findByBase(t, dir, "a.txt"), out)
				require.NotEmpty(t, findByBase(t, dir, "b.txt"), out)
			})
			t.Run("shell", func(t *testing.T) {
				out, err := runReader(t, NewShellCmd(), url)
				require.NoError(t, err, out)
				require.Contains(t, out, "CargoShip Archive Shell")
			})
			t.Run("dvc stages", func(t *testing.T) {
				out, err := runReader(t, NewDVCCmd(), "stages", url, "--json")
				require.NoError(t, err, out)
			})
			t.Run("dvc status", func(t *testing.T) {
				out, err := runReader(t, NewDVCCmd(), "status", src, url, "--json")
				require.NoError(t, err, out)
				var rows []struct{ Path, Status string }
				require.NoError(t, json.Unmarshal([]byte(out), &rows), out)
				require.Len(t, rows, 2, out)
				for _, r := range rows {
					require.Equal(t, "unchanged", r.Status, r.Path)
				}
			})
			t.Run("dvc export", func(t *testing.T) {
				dir := t.TempDir()
				out, err := runReader(t, NewDVCCmd(), "export", url, dir)
				require.NoError(t, err, out)
				require.Contains(t, out, "2 .dvc file(s)")
			})
		})
	}
}

// onlyUploadID returns the one upload ID in keys under uploads ("uploads/" at
// a bucket root, "<prefix>/uploads/" otherwise).
func onlyUploadID(t *testing.T, uploads string, keys []string) string {
	t.Helper()
	ids := map[string]bool{}
	for _, k := range keys {
		if rest, ok := strings.CutPrefix(k, uploads); ok {
			if id, _, ok := strings.Cut(rest, "/"); ok {
				ids[id] = true
			}
		}
	}
	require.Len(t, ids, 1, "want one upload under %s: %v", uploads, keys)
	for id := range ids {
		return id
	}
	return ""
}
