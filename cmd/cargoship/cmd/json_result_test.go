package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"syscall"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keepDefaultLogger restores slog's default logger after the test, since
// runWithJSONResult points it at stderr.
func keepDefaultLogger(t *testing.T) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
}

// TestRunWithJSONResult_StdoutIsTheResultAlone pins #1279: under --json the
// run's own prints (fmt.Printf to os.Stdout, and the command's out writer) go
// to stderr, and stdout holds the result object alone.
func TestRunWithJSONResult_StdoutIsTheResultAlone(t *testing.T) {
	keepDefaultLogger(t)
	// #1869: the file os.Stdout must be restored to. A check that it isn't
	// os.Stderr fails under go test -json, where the testing package sets
	// os.Stderr to os.Stdout before any test runs.
	realStdout := os.Stdout
	var stdout bytes.Buffer
	c := &cobra.Command{}
	c.SetOut(&stdout)
	res := &uploadResult{Bucket: "b", Prefix: "p"}
	setupLogging(&stdout) // the root's logger before #894: on stdout

	var err error
	stderr := captureStderr(t, func() {
		c.SetErr(os.Stderr)
		err = runWithJSONResult(c, res, func() error {
			fmt.Println("progress via fmt")
			_, _ = fmt.Fprintln(c.OutOrStdout(), "progress via the command")
			slog.Info("a log line")
			res.UploadID = "20261201-0123abcd"
			return nil
		})
	})
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got), "stdout is not one JSON object:\n%s", stdout.String())
	assert.Equal(t, "20261201-0123abcd", got["upload_id"])
	assert.Contains(t, stderr, "progress via fmt")
	assert.Contains(t, stderr, "progress via the command")
	assert.Contains(t, stderr, "a log line", "a log line under --json belongs on stderr")
	assert.Same(t, &stdout, c.OutOrStdout(), "the command's out writer was not restored")
	assert.Same(t, realStdout, os.Stdout, "os.Stdout was not restored")
}

// TestRunWithJSONResult_FailurePrintsAnErrorObject: a failed run prints an
// error object with the exit code the command exits with, and returns the
// run's error unchanged.
func TestRunWithJSONResult_FailurePrintsAnErrorObject(t *testing.T) {
	keepDefaultLogger(t)
	tests := []struct {
		name     string
		err      error
		uploadID string
		wantID   string
		wantCode int
	}{
		{name: "runtime", err: errors.New("bucket b is not accessible"), wantCode: ExitError},
		{name: "usage", err: fmt.Errorf("%w: --shard-count must be 0 or 1-32", ErrUsage), wantCode: ExitUsage},
		{name: "after the pipeline started", err: errors.New("pipeline failed"), uploadID: "20261201-aaaa0000", wantID: "20261201-aaaa0000", wantCode: ExitError},
		{name: "interrupted", err: &InterruptedError{Signal: syscall.SIGINT, UploadID: "20261201-bbbb1111"}, wantID: "20261201-bbbb1111", wantCode: ExitInterrupted},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			c := &cobra.Command{}
			c.SetOut(&stdout)
			c.SetErr(io.Discard)
			res := &uploadResult{UploadID: tc.uploadID}
			err := runWithJSONResult(c, res, func() error { return tc.err })
			require.ErrorIs(t, err, tc.err)

			var got uploadErrorResult
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &got), "stdout is not one JSON object:\n%s", stdout.String())
			assert.Equal(t, tc.err.Error(), got.Error)
			assert.Equal(t, tc.wantCode, got.ExitCode)
			assert.Equal(t, ExitCode(err), got.ExitCode, "the JSON exit code differs from the process's")
			assert.Equal(t, tc.wantID, got.UploadID)
		})
	}
}

// TestFinalManifestKey covers both manifest forms.
func TestFinalManifestKey(t *testing.T) {
	assert.Equal(t, "p/uploads/id/manifest.json.gz", finalManifestKey("p", "id", false))
	assert.Equal(t, "p/uploads/id/manifest.encrypted.json.gz", finalManifestKey("p", "id", true))
	assert.Equal(t, "uploads/id/manifest.json.gz", finalManifestKey("", "id", false))
}
