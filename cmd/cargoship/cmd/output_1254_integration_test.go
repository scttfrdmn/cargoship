//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runOut runs c with args in-process and returns everything it printed:
// os.Stdout, os.Stderr and the command's writers.
func runOut(t *testing.T, c *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	c.SetArgs(args)
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SilenceUsage = true
	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { err = c.Execute() })
	})
	return stdout + stderr + buf.String(), err
}

// TestOutput_1254 pins the output defects of #1254 against the emulator.
func TestOutput_1254(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1254 a\n", "d/b.txt": "cargoship-test 1254 b\n"})

	// upload without --quiet says "CargoHold" nowhere.
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/loud", "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "CargoHold")
	assert.NotContains(t, out, "Expected S3 capacity", "the S3 capacity claim #882 corrected in the docs")
	id := uploadIDFromKeys(t, "loud", e.keys(t, "loud"))
	url := "s3://" + e.bucket + "/loud/uploads/" + id

	// --quiet keeps one line: "Manifest uploaded", which names the upload and
	// which dvc-cargoship before v0.47.0 reads the upload ID from.
	t.Run("quiet upload prints no progress lines", func(t *testing.T) {
		out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/quiet", "--region", testRegion, "--ignore-budget", "--quiet")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "Using direct upload mode")
		assert.Equal(t, 1, strings.Count(out, "Manifest uploaded"), out)
	})

	t.Run("quiet sync prints no progress lines", func(t *testing.T) {
		out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/quiet-sync", "--region", testRegion, "--ignore-budget", "--quiet")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "Using direct upload mode")
		assert.Equal(t, 1, strings.Count(out, "Manifest uploaded"), out)
	})

	t.Run("info and delete say ago once", func(t *testing.T) {
		out, err := runOut(t, NewInfoCmd(), url, "--region", testRegion)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "ago ago")
		assert.NotContains(t, out, "now ago") // humanize.Time says "now" for under a second
		out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "ago ago")
		assert.NotContains(t, out, "now ago") // humanize.Time says "now" for under a second
	})

	t.Run("dvc status prints the local path", func(t *testing.T) {
		local := t.TempDir()
		out, err := runOut(t, NewDVCCmd(), "status", local, url, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, filepath.Join("d", "b.txt"))
		assert.NotContains(t, out, src, "dvc status printed the uploading host's recorded path")
	})

	t.Run("restore refuses two modes", func(t *testing.T) {
		out, err := runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion,
			"--hash", "d8e8fca2dc0f896fd7cb4cb0031ba249", "--file", "a.txt")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "a mode combination is a usage error: %v", err)
		out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "--all")
	})

	t.Run("dataset list counts the whole dataset", func(t *testing.T) {
		ds := writeSourceTree(t, map[string]string{"x.txt": "cargoship-test ds x\n", "y.txt": "cargoship-test ds y\n", "z.txt": "cargoship-test ds z\n"})
		require.NoError(t, e.sync(t, ds, "ds"))
		require.NoError(t, os.WriteFile(filepath.Join(ds, "w.txt"), []byte("cargoship-test ds w\n"), 0o600))
		require.NoError(t, e.sync(t, ds, "ds"))

		c := NewDatasetCmd()
		var buf bytes.Buffer
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SetArgs([]string{"list", "s3://" + e.bucket + "/ds", "--region", testRegion, "--json"})
		require.NoError(t, c.Execute(), buf.String())
		var rows []datasetSummary
		require.NoError(t, json.Unmarshal(buf.Bytes(), &rows), buf.String())
		require.Len(t, rows, 1)
		assert.Equal(t, 2, rows[0].Versions)
		assert.Equal(t, int64(4), rows[0].Files, "a 3-file v1 plus a 1-file v2 is a 4-file dataset")
		var want int64
		for _, n := range []string{"x.txt", "y.txt", "z.txt", "w.txt"} {
			fi, err := os.Stat(filepath.Join(ds, n))
			require.NoError(t, err)
			want += fi.Size()
		}
		assert.Equal(t, want, rows[0].Bytes)
	})
}
