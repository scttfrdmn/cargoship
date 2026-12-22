//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRestore_AFileNamedTwiceIsRestoredOnce pins #2702. `restore --file
// a.txt --file a.txt`, or a file named by its suffix and by its full path,
// restored it, then wrote it again, which the restore refused ("something
// is at that name now"), so it reported "restored":1,"failed":1 and exited 1.
// A file named more than once is one file of the restore: written once,
// counted once, and with --skip-existing kept once.
func TestRestore_AFileNamedTwiceIsRestoredOnce(t *testing.T) {
	e := newUploadEmulator(t)
	want := map[string]string{
		"a.txt":   "cargoship-test 2702 a\n",
		"d/x.txt": "cargoship-test 2702 x\n",
		"b.txt":   "cargoship-test 2702 b\n",
	}
	src := writeSourceTree(t, want)
	for mode, upArgs := range map[string][]string{
		"framed chunk": {"--direct-upload=false"},
		"whole chunk":  {"--direct-upload=false", "--frame-size", "0"},
		"direct":       {"--force-direct-upload"},
	} {
		t.Run(mode, func(t *testing.T) {
			prefix := "restore-twice-2702-" + strings.ReplaceAll(mode, " ", "-")
			out, err := e.upload(t, src, prefix, upArgs...)
			require.NoError(t, err, out)
			id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			var full string
			for _, f := range m.Files {
				if strings.HasSuffix(f.Path, "x.txt") {
					full = f.Path
				}
			}
			require.NotEmpty(t, full)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			for name, tc := range map[string]struct {
				files []string
				base  string
			}{
				"X twice":                    {[]string{"a.txt", "a.txt"}, "a.txt"},
				"by suffix and by full path": {[]string{"x.txt", full}, "x.txt"},
				"three times, with another":  {[]string{"a.txt", "b.txt", "a.txt", "a.txt"}, "a.txt"},
			} {
				dest := t.TempDir()
				args := []string{url, dest, "--json", "--region", testRegion}
				for _, f := range tc.files {
					args = append(args, "--file", f)
				}
				out, err := runOut(t, NewRestoreCmd(), args...)
				require.NoError(t, err, "%s: %s", name, out)
				wantRestored := `"restored":1,"failed":0`
				if name == "three times, with another" {
					wantRestored = `"restored":2,"failed":0`
				}
				assert.Contains(t, out, wantRestored, "%s: each file restored once", name)
				rel := tc.base
				if tc.base == "x.txt" {
					rel = "d/x.txt"
				}
				assert.Equal(t, want[rel], string(restoredFile(t, dest, tc.base)), name)

				// --skip-existing keeps the file once, and fetches nothing.
				out, err = runOut(t, NewRestoreCmd(), append(args, "--skip-existing")...)
				require.NoError(t, err, "%s --skip-existing: %s", name, out)
				wantSkipped := `"restored":0,"failed":0,"skipped":1`
				if name == "three times, with another" {
					wantSkipped = `"restored":0,"failed":0,"skipped":2`
				}
				assert.Contains(t, out, wantSkipped, "%s --skip-existing: each file kept once", name)
			}
		})
	}
}
