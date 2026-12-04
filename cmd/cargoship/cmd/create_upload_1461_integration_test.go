//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateUpload_ProgressFormatJSONKeepsStdoutJSON pins #1461: `create
// upload --progress-format json` printed its emoji lines ("Using explicit
// worker configuration", "Upload complete") on stdout ahead of the JSON, so a
// script's parse of stdout failed. stdout now carries one JSON line per
// directory and nothing else; the rest goes to stderr.
func TestCreateUpload_ProgressFormatJSONKeepsStdoutJSON(t *testing.T) {
	e := newUploadEmulator(t)
	dirs := []string{
		writeSourceTree(t, map[string]string{"a.txt": "cargoship-test create json a\n"}),
		writeSourceTree(t, map[string]string{"b.txt": "cargoship-test create json b\n"}),
	}
	var stdout, stderr bytes.Buffer
	var err error
	process := captureStdout(t, func() { // what the pipeline prints to os.Stdout
		c := NewCreatePipelineCmd()
		c.SetArgs(append(dirs, "--bucket", e.bucket, "--region", testRegion, "--prefix", "create-json",
			"--progress-format", "json", "--workers", "2"))
		c.SetOut(&stdout)
		c.SetErr(&stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	require.NoError(t, err, "stdout: %s\nstderr: %s", stdout.String(), stderr.String())

	all := process + stdout.String()
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(all), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	require.Len(t, lines, len(dirs), "stdout must be one JSON line per directory; got:\n%s", all)
	for _, l := range lines {
		var res createUploadJSON
		require.NoError(t, json.Unmarshal([]byte(l), &res), "a stdout line isn't JSON: %q", l)
		assert.Equal(t, "success", res.Status)
		assert.NotEmpty(t, res.UploadID)
	}
	assert.Contains(t, stderr.String(), "Upload complete", "the run's own output goes to stderr")
}
