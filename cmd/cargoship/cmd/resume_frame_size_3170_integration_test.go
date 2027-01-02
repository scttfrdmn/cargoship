//go:build integration

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumes_RefuseAStateThatRecordsAFrameSizeBelowTheMinimum pins #3170
// for the three resumes. --frame-size is 0 or at least 64 KiB since #1627
// (v0.52.0), and every state this release saves records one of those, so a
// state that records 16 bytes, as v0.51.1 or earlier saved one with
// --frame-size 16, is damaged. #2100 framed the rest of such an upload at
// the default, with a warning. `cargoship resume`, `create upload --resume`
// and `upload --resume` refuse it now, exit 1, naming its file and
// settings.frame_size, and store nothing; the state is kept as it is.
func TestResumes_RefuseAStateThatRecordsAFrameSizeBelowTheMinimum(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-3170-frames-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20270101-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+resume.StateFileExtension)
			before := stateWithFrameSize3170(t, path, 16)
			stored := e.keys(t, prefix)
			require.NotEmpty(t, stored, "the interrupted run stored a chunk")

			out, err := tc.resume(t, e, src, prefix, id)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			said := out + err.Error()
			assert.Contains(t, said, path)
			assert.Contains(t, said, "records a settings.frame_size of 16 bytes, which is neither 0 nor at least 64 KiB")
			assert.ElementsMatch(t, stored, e.keys(t, prefix), "nothing is stored")
			after, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
			require.NoError(t, err, "nothing removes it")
			assert.Equal(t, before, after, "nothing writes over it")
		})
	}
}

// stateWithFrameSize3170 rewrites the state file at path to record a
// settings.frame_size of n, as v0.51.1 or earlier recorded --frame-size 16,
// and returns what it holds then.
func stateWithFrameSize3170(t *testing.T, path string, n int64) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	var settings map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fields["settings"], &settings))
	settings["frame_size"] = json.RawMessage(fmt.Sprint(n))
	fields["settings"], err = json.Marshal(settings)
	require.NoError(t, err)
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return data
}
