package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// fixedNow1766 is when #1766's heartbeat tests record a cycle.
var fixedNow1766 = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

// leftOut1766 is a result of a run that left files out (#1766).
func leftOut1766(paths ...string) *pipeline.Result {
	r := &pipeline.Result{Success: true, UploadID: "u1766"}
	for _, p := range paths {
		r.SkippedFiles = append(r.SkippedFiles, pipeline.SkippedFile{Path: p, Reason: pipeline.SkipChanged,
			Detail: p + " changed while it was being archived"})
	}
	return r
}

// TestLeftOutError pins what a command says and exits with for a run that
// left files out (#1766): it lists them on stderr, and returns the
// *pipeline.SkippedFilesError, which exits 1, even when a path reads like one
// of cobra's usage errors. A run that left none out, or failed, returns nil.
func TestLeftOutError(t *testing.T) {
	var w bytes.Buffer
	assert.NoError(t, leftOutError(&w, leftOut1766()), "none left out")
	assert.NoError(t, leftOutError(&w, &pipeline.Result{SkippedFiles: leftOut1766("/a").SkippedFiles}), "a failed run's error is its own")
	assert.Empty(t, w.String())

	err := leftOutError(&w, leftOut1766("/src/who accepts 2 args.txt", "/src/b.db"))
	var left *pipeline.SkippedFilesError
	require.ErrorAs(t, err, &left)
	assert.Equal(t, "u1766", left.UploadID)
	assert.Equal(t, ExitError, ExitCode(err), "a path that reads as a usage error doesn't make it one")
	assert.Equal(t, ExitError, ExitCode(errors.Join(err, err)), "create upload joins them")
	assert.Contains(t, w.String(), "Upload u1766 left out 2 files")
	assert.Contains(t, w.String(), `"/src/b.db", changed: /src/b.db changed while it was being archived`)

	many := make([]string, leftOutListed+3)
	for i := range many {
		many[i] = fmt.Sprintf("/src/f%03d", i)
	}
	w.Reset()
	require.Error(t, leftOutError(&w, leftOut1766(many...)))
	assert.Equal(t, leftOutListed, strings.Count(w.String(), "   • "), "it lists so many")
	assert.Contains(t, w.String(), "… and 3 more (--json lists every one)")
}

// TestRunWithJSONResult_ALeftOutRunPrintsItsResult pins #1766 for --json: a
// run that left files out wrote its manifest, so stdout is its result, with
// skipped_files, error and exit_code, and the command exits 1. Any other
// failure is the error object, as before.
func TestRunWithJSONResult_ALeftOutRunPrintsItsResult(t *testing.T) {
	run := func(res *uploadResult, err error) (map[string]any, error) {
		t.Helper()
		c := &cobra.Command{}
		var out, errOut bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&errOut)
		rerr := runWithJSONResult(c, res, func() error { return err })
		var got map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &got), out.String())
		return got, rerr
	}
	left := leftOut1766("/src/a.db").SkippedError()
	got, err := run(&uploadResult{UploadID: "u1766", ManifestKey: "p/uploads/u1766/manifest.json.gz", Files: 4}, left)
	assert.Same(t, left, err)
	assert.Equal(t, "u1766", got["upload_id"])
	assert.Equal(t, "p/uploads/u1766/manifest.json.gz", got["manifest_key"])
	assert.EqualValues(t, 4, got["files"])
	assert.EqualValues(t, 1, got["exit_code"])
	assert.Equal(t, left.Error(), got["error"])
	files, ok := got["skipped_files"].([]any)
	require.True(t, ok, "%v", got)
	require.Len(t, files, 1)
	assert.Equal(t, map[string]any{"path": "/src/a.db", "reason": "changed",
		"detail": "/src/a.db changed while it was being archived"}, files[0])

	got, err = run(&uploadResult{UploadID: "u1766"}, errors.New("cargoship-test 1766 failed"))
	require.Error(t, err)
	assert.Equal(t, map[string]any{"error": "cargoship-test 1766 failed", "exit_code": float64(1), "upload_id": "u1766"}, got)

	got, err = run(&uploadResult{UploadID: "u1766"}, nil)
	require.NoError(t, err)
	assert.NotContains(t, got, "skipped_files")
	assert.NotContains(t, got, "error")
}

// TestUploadOutcome_ALeftOutRunWhoseDVCStepFailed pins how upload ends once
// its manifest is stored, when it left files out (#1766), when a DVC step
// failed (#2213), and when both happened: the files are listed whenever any
// were left out, either exits 1, and with both the error names both, so
// --json still carries skipped_files beside the DVC failure.
func TestUploadOutcome_ALeftOutRunWhoseDVCStepFailed(t *testing.T) {
	dvcErr := errors.New("--generate-dvc-files failed: cargoship-test 2213")
	for _, tc := range []struct {
		name     string
		result   *pipeline.Result
		dvc      error
		wantErr  bool
		wantLeft bool
		wantDVC  bool
	}{
		{"neither", leftOut1766(), nil, false, false, false},
		{"files left out", leftOut1766("/src/a.db"), nil, true, true, false},
		{"a DVC step failed", leftOut1766(), dvcErr, true, false, true},
		{"both", leftOut1766("/src/a.db"), dvcErr, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w bytes.Buffer
			err := uploadOutcome(&w, tc.result, "b1766", "p", tc.dvc)
			if !tc.wantErr {
				assert.NoError(t, err)
				assert.Empty(t, w.String())
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitError, ExitCode(err))

			var left *pipeline.SkippedFilesError
			assert.Equal(t, tc.wantLeft, errors.As(err, &left), "the files left out are in its error: %v", err)
			assert.Equal(t, tc.wantLeft, strings.Contains(w.String(), "Upload u1766 left out 1 file"), "and on stderr: %q", w.String())
			assert.Equal(t, tc.wantDVC, errors.Is(err, dvcErr), "the DVC failure is in its error: %v", err)
			if tc.wantDVC {
				assert.Contains(t, err.Error(), "upload u1766 is stored (s3://b1766/p), but --generate-dvc-files failed")
			}

			c := &cobra.Command{}
			var out, errOut bytes.Buffer
			c.SetOut(&out)
			c.SetErr(&errOut)
			jerr := runWithJSONResult(c, &uploadResult{UploadID: "u1766"}, func() error { return err })
			assert.Equal(t, ExitError, ExitCode(jerr), "--json exits 1 too")
			var got map[string]any
			require.NoError(t, json.Unmarshal(out.Bytes(), &got), out.String())
			assert.EqualValues(t, 1, got["exit_code"])
			assert.Equal(t, err.Error(), got["error"], "--json's error names all of it")
			assert.Equal(t, tc.wantLeft, got["skipped_files"] != nil, "--json lists the files left out: %v", got)
		})
	}
}

// TestRecordCycleResult_LeftOutFilesAreAWarning pins #1766 in the
// heartbeat: a cycle that left files out stored the rest, so its source is
// OK, with the warning beside any other (amber), and the writer is healthy.
func TestRecordCycleResult_LeftOutFilesAreAWarning(t *testing.T) {
	var ss fleet.SourceStatus
	recordCycleResult(&ss, &syncRunResult{Result: leftOut1766("/src/a.db"), ParentWarning: "cargoship-test parent"}, fixedNow1766)
	assert.True(t, ss.OK)
	assert.Empty(t, ss.LastError)
	assert.Contains(t, ss.Warning, "cargoship-test parent; this cycle left out 1 file")
	assert.Contains(t, ss.Warning, "/src/a.db: changed")
	assert.Contains(t, ss.Warning, "the next cycle stores it as it is then")
	assert.True(t, fleet.WriterStatus{Sources: []fleet.SourceStatus{ss}}.Healthy(), "amber is healthy")

	recordCycleResult(&ss, &syncRunResult{Result: leftOut1766()}, fixedNow1766)
	assert.Empty(t, ss.Warning, "the warning is the latest cycle's")
}
