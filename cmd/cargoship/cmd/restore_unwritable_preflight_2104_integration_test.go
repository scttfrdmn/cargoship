//go:build integration

package cmd

import (
	"encoding/json"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestoreCmd_DryRunJSONSaysWhichFilesWouldFail pins the #2108 review's
// Low 3 through restore's RunE. A --json dry run left out the chunks of the
// files a restore fails before it fetches anything for them (#2104), and so
// reported fewer chunks and bytes, with no field that said which files, or
// why. It now holds would_fail, each such file's path and reason, and [] when
// there is none, as for this file, whose name every destination can create.
// TestPreflight_AddTo pins the entries.
func TestRestoreCmd_DryRunJSONSaysWhichFilesWouldFail(t *testing.T) {
	s3URL, filePath := seedFrozenArchive(t)
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

	cmd := NewRestoreCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{s3URL, t.TempDir(), "--region", testRegion, "--file", filePath, "--dry-run", "--json"})
	var err error
	stdout := captureStderrDiscarded(t, func() {
		err = cmd.Execute()
	})
	require.NoError(t, err)
	var out map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(stdout), &out), "stdout is the JSON alone: %s", stdout)
	require.Contains(t, out, "would_fail", "%s", stdout)
	assert.JSONEq(t, `[]`, string(out["would_fail"]))
	assert.Zero(t, proxy.restores.Load(), "a dry run requests no retrieval")
}

// TestBrowseCmd_GlacierGatesRunBeforeRetrieval pins browse's RunE to the
// pre-flight restore takes (glacierPreflight), where #2104 leaves out the
// chunks only files the destination can't create need (#2108 review, Low 1):
// its cost cap refuses before any retrieval is requested, and without one
// the frozen chunk is requested. TestRestoreCmd_GlacierGatesRunBeforeRetrieval
// pins restore's.
func TestBrowseCmd_GlacierGatesRunBeforeRetrieval(t *testing.T) {
	for _, tt := range []struct {
		name         string
		flags        []string
		wantErr      string
		wantRequests int64
	}{
		{"over the cost cap requests nothing", []string{"--max-restore-cost", "0.000001"}, "exceeds --max-restore-cost", 0},
		{"a real restore requests the frozen chunk", nil, "restore pending", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s3URL, _ := seedFrozenArchive(t)
			proxy := newGlacierProxy(t)
			t.Setenv("AWS_ENDPOINT_URL", proxy.url)
			t.Setenv("AWS_ACCESS_KEY_ID", "test")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

			out, err := runOut(t, newBrowseCmd(selectAllFiles), append([]string{s3URL, t.TempDir(), "--region", testRegion},
				tt.flags...)...)
			require.Error(t, err, out)
			assert.ErrorContains(t, err, tt.wantErr, out)
			assert.Equal(t, tt.wantRequests, proxy.restores.Load(),
				"RestoreObject requests sent (each one is a billed Glacier retrieval)")
		})
	}
}

// captureStderrDiscarded runs fn and returns what it wrote to os.Stdout,
// leaving out what it wrote to os.Stderr, where a --json run's progress goes.
func captureStderrDiscarded(t *testing.T, fn func()) string {
	t.Helper()
	var stdout string
	_ = captureStderr(t, func() { stdout = captureStdout(t, fn) })
	return stdout
}
