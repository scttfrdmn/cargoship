//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The temporary files a stopped restore left, by the form createAtomic
// names them, and a near miss, which is backed up.
const (
	temp2660    = ".cargoship-restore-0123456789abcdef01234567.tmp"
	subTemp2660 = ".cargoship-restore-89abcdef0123456789abcdef.tmp"
	near2660    = ".cargoship-restore-0123456789abcdef0123456.tmp" // 23 hex digits
)

// source2660 writes a tree of two files to back up and two of a stopped
// restore's temporary files.
func source2660(t *testing.T) string {
	t.Helper()
	return writeSourceTree(t, map[string]string{
		"keep.txt":            "cargoship-test 2660 keep\n",
		near2660:              "cargoship-test 2660 near miss\n",
		temp2660:              "cargoship-test 2660 a stopped restore's temporary file\n",
		"sub/" + subTemp2660:  "cargoship-test 2660 another\n",
		"sub/also-backed-up":  "cargoship-test 2660 sub\n",
		"sub/" + near2660[1:]: "cargoship-test 2660 no leading dot\n",
	})
}

// jsonRun2660 runs c with args and --json in-process, and returns what it
// printed on stdout, as one JSON object, and on stderr, both the command's
// and the process's.
func jsonRun2660(t *testing.T, c *cobra.Command, args ...string) (map[string]any, string) {
	t.Helper()
	var out, errb bytes.Buffer
	c.SetArgs(append(args, "--region", testRegion, "--json", "--ignore-budget"))
	c.SetOut(&out)
	c.SetErr(&errb)
	c.SilenceUsage = true
	var err error
	stderr := captureStderr(t, func() { err = c.Execute() })
	stderr += errb.String()
	require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", out.String(), stderr)
	var r map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &r), "stdout is not one JSON object:\n%s\nstderr:\n%s", out.String(), stderr)
	return r, stderr
}

// assertNamedAndCounted2660 checks that a run named each of the restore's
// temporary files on stderr once, and counted them in its JSON result.
func assertNamedAndCounted2660(t *testing.T, r map[string]any, stderr string) {
	t.Helper()
	for _, name := range []string{temp2660, subTemp2660} {
		assert.Equal(t, 1, strings.Count(stderr, name), "stderr names %s once:\n%s", name, stderr)
	}
	assert.NotContains(t, stderr, near2660+`"`, "the near miss is backed up, not named:\n%s", stderr)
	skipped, ok := r["skipped"].(map[string]any)
	require.True(t, ok, "the result has no skipped object: %v", r)
	assert.Equal(t, float64(2), skipped["restore_temp_files"], "skipped: %v", skipped)
}

// TestUploadAndSync_LeaveOutAStoppedRestoresTemporaryFiles pins #2660 end to
// end: upload, upload --incremental and sync, each version of a sync, back up
// the files of a tree a stopped restore wrote to, but not the temporary files
// it left there, which they name on stderr and count in --json.
func TestUploadAndSync_LeaveOutAStoppedRestoresTemporaryFiles(t *testing.T) {
	e := newUploadEmulator(t)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "direct", args: []string{"--force-direct-upload"}},
		{name: "chunked", args: []string{"--direct-upload=false"}},
	} {
		t.Run("upload "+tc.name, func(t *testing.T) {
			src := source2660(t)
			prefix := "rt2660-" + tc.name
			r, stderr := jsonRun2660(t, NewUploadCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix}, tc.args...)...)
			assert.Equal(t, float64(4), r["files"], "the four files to back up, and nothing else")
			assertNamedAndCounted2660(t, r, stderr)

			// upload --incremental, on that upload.
			v1, _ := r["upload_id"].(string)
			require.NotEmpty(t, v1)
			require.NoError(t, os.WriteFile(filepath.Join(src, "new.txt"), []byte("cargoship-test 2660 new\n"), 0o600))
			r, stderr = jsonRun2660(t, NewUploadCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix,
				"--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1)}, tc.args...)...)
			assert.Equal(t, float64(1), r["files"], "the new file")
			assertNamedAndCounted2660(t, r, stderr)
		})
	}

	t.Run("sync", func(t *testing.T) {
		src := source2660(t)
		dest := "s3://" + e.bucket + "/rt2660-sync"
		r, stderr := jsonRun2660(t, NewSyncCmd(), src, dest)
		assert.Equal(t, float64(4), r["files"])
		assertNamedAndCounted2660(t, r, stderr)

		require.NoError(t, os.WriteFile(filepath.Join(src, "new.txt"), []byte("cargoship-test 2660 new\n"), 0o600))
		r, stderr = jsonRun2660(t, NewSyncCmd(), src, dest)
		assert.Equal(t, float64(2), r["version"])
		assert.Equal(t, float64(1), r["files"], "the new file")
		assertNamedAndCounted2660(t, r, stderr)

		// And a sync with nothing else to back up says so, the
		// temporary files named.
		r, stderr = jsonRun2660(t, NewSyncCmd(), src, dest)
		assert.Equal(t, true, r["unchanged"])
		assertNamedAndCounted2660(t, r, stderr)
	})

	// A ghostship cycle names them in its heartbeat's warning, which its
	// log carries too, each cycle: the agent names no other skipped entry.
	t.Run("ghostship cycle", func(t *testing.T) {
		ctx := context.Background()
		p := fleetCycleParams(t, e, source2660(t), e.s3)
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.NotNil(t, res.Result)
		assert.Equal(t, int64(4), res.Result.TotalFiles)
		for _, name := range []string{temp2660, subTemp2660} {
			assert.Equal(t, 1, strings.Count(res.ParentWarning, name), "the warning names %s once: %s", name, res.ParentWarning)
		}

		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		assert.Nil(t, res.Result, "nothing changed")
		for _, name := range []string{temp2660, subTemp2660} {
			assert.Equal(t, 1, strings.Count(res.ParentWarning, name), "the warning names %s once: %s", name, res.ParentWarning)
		}
	})
}

// TestRestoreTempOnlyTree_NothingToUpload pins #2660 review: a source whose
// every entry is a stopped restore's temporary file is refused as #1239
// refuses a tree of links. upload warned, wrote a manifest of no files and
// exited 0; sync and a fleet cycle read it as an empty source. Each now fails,
// exit 1, naming the files, and writes nothing. upload --incremental, whose
// change set's walk says nothing of the rest of the tree, is "No changes"
// when they are all that changed, as it is for a new link (#1818).
func TestRestoreTempOnlyTree_NothingToUpload(t *testing.T) {
	e := newUploadEmulator(t)
	tempsOnly := func(t *testing.T) string {
		t.Helper()
		return writeSourceTree(t, map[string]string{
			temp2660:             "cargoship-test 2660 a stopped restore's temporary file\n",
			"sub/" + subTemp2660: "cargoship-test 2660 another\n",
		})
	}
	refused := func(t *testing.T, err error, stderr, prefix string) {
		t.Helper()
		require.Error(t, err, "a source of a restore's temporary files only must not be backed up as empty")
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "nothing to upload: 2 temporary files of a stopped restore or download skipped")
		for _, name := range []string{temp2660, subTemp2660} {
			assert.Contains(t, stderr, name, "each is named")
		}
		assert.Empty(t, e.keys(t, prefix), "no manifest or object is written")
	}

	for _, args := range [][]string{{"--force-direct-upload"}, {"--direct-upload=false"}} {
		t.Run("upload "+args[0], func(t *testing.T) {
			prefix := "rt2660-only-" + strings.TrimLeft(strings.SplitN(args[0], "=", 2)[0], "-")
			var out string
			var err error
			stderr := captureStderr(t, func() { out, err = e.upload(t, tempsOnly(t), prefix, args...) })
			refused(t, err, stderr+out, prefix)
		})
	}

	t.Run("sync", func(t *testing.T) {
		var err error
		stderr := captureStderr(t, func() { err = e.sync(t, tempsOnly(t), "rt2660-only-sync") })
		refused(t, err, stderr, "rt2660-only-sync")
	})

	// The source isn't empty, so allowing an empty one doesn't let it by,
	// as it doesn't a tree of links.
	t.Run("sync --allow-empty-source", func(t *testing.T) {
		var err error
		stderr := captureStderr(t, func() { err = e.sync(t, tempsOnly(t), "rt2660-only-sync-empty", "--allow-empty-source") })
		refused(t, err, stderr, "rt2660-only-sync-empty")
	})

	t.Run("ghostship cycle", func(t *testing.T) {
		p := fleetCycleParams(t, e, tempsOnly(t), e.s3)
		p.prefix = "rt2660-only-fleet"
		_, err := runOneSync(context.Background(), p)
		require.Error(t, err)
		assert.ErrorContains(t, err, "scan local files: nothing to upload: 2 temporary files of a stopped restore or download skipped")
		assert.Empty(t, e.keys(t, p.prefix))
	})

	t.Run("upload --incremental, the temporary files the only change", func(t *testing.T) {
		const prefix = "rt2660-only-incremental"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2660 a\n"})
		r, _ := jsonRun2660(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix)
		v1, _ := r["upload_id"].(string)
		require.NotEmpty(t, v1)
		require.NoError(t, os.WriteFile(filepath.Join(src, temp2660), []byte("cargoship-test 2660 temp\n"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(src, "sub"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(src, "sub", subTemp2660), []byte("cargoship-test 2660 temp\n"), 0o600))
		r, stderr := jsonRun2660(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix,
			"--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
		assert.Equal(t, true, r["unchanged"], "no changes: no version is written")
		assertNamedAndCounted2660(t, r, stderr)
		assert.Equal(t, []string{v1}, uploadIDs(e.keys(t, prefix), prefix))
	})
}
