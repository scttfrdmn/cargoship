//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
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

// TestRestore_ADryRunCountsAFileNamedTwiceOnce pins the #2714 review's
// round 2. The restore fails a file named twice once (#2702), but its dry
// run and its pre-flight were given each name: a --json dry run listed a
// file the destination can't create twice in would_fail, and its plan
// disagreed with the restore's count. The restore names each file once
// before its pre-flight, so the two say the same.
func TestRestore_ADryRunCountsAFileNamedTwiceOnce(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt":   "cargoship-test 2714 a\n",
		"d/x.txt": "cargoship-test 2714 x\n",
	})
	const prefix = "restore-twice-dry-run-2714"
	out, err := e.upload(t, src, prefix, "--force-direct-upload")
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

	// A file at d: the destination can't create d/x.txt, so the restore
	// fails it before it fetches anything for it (#2193).
	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "d"), []byte("a file, not a directory"), 0o600))
	args := []string{url, dest, "--json", "--region", testRegion,
		"--file", "x.txt", "--file", full, "--file", "a.txt", "--file", "a.txt"}

	c := NewRestoreCmd()
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	c.SetArgs(append(slices.Clone(args), "--dry-run"))
	stdout := captureStderrDiscarded(t, func() { err = c.Execute() })
	require.NoError(t, err, stdout)
	var plan struct {
		WouldFail []wouldFail `json:"would_fail"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &plan), "stdout is the JSON alone: %s", stdout)
	require.Len(t, plan.WouldFail, 1, "the file named twice would fail once: %s", stdout)
	assert.Equal(t, full, plan.WouldFail[0].Path)

	out, err = runOut(t, NewRestoreCmd(), args...)
	require.Error(t, err, out)
	assert.Contains(t, out, `"restored":1,"failed":1`, "the restore fails it once too")
}
