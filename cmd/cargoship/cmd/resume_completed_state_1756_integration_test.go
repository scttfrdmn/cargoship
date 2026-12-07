//go:build integration

package cmd

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// completedWithLeftState is an upload under prefix that completed, with the
// local resume state a run killed once its manifest was stored, before it
// removed the state (kill -9, the OOM killer, a crash, a closed SSH session),
// leaves: not marked completed. It returns the source and the upload's ID.
func completedWithLeftState(t *testing.T, e *uploadEmulator, prefix string) (string, string) {
	t.Helper()
	return completedWithLeftStateWith(t, e, prefix, nil)
}

// completedWithLeftStateWith is completedWithLeftState of an upload with set
// applied to its pipeline config (nil: none), for one with other settings,
// such as --auto-tier's (#1786 review round 5).
func completedWithLeftStateWith(t *testing.T, e *uploadEmulator, prefix string, set func(*pipeline.PipelineConfig)) (string, string) {
	t.Helper()
	src := interruptedSource(t)
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		if set != nil {
			set(cfg)
		}
	})
	state, err := resume.LoadState(id)
	require.NoError(t, err)
	out, err := runResumeCmd(t, id)
	require.NoError(t, err, "the resume completes the upload: %s", out)
	require.False(t, resume.StateExists(id), "and removes its state")
	require.NoError(t, resume.SaveState(state))
	return src, id
}

// TestResume_ACompletedUploadsLeftStateCanBeCleaned pins #1756. An upload
// stores its final manifest, then removes its local resume state. One killed
// in between left a state not marked completed. Each resume of it was refused
// as already completed, and kept the state, and `cargoship resume clean
// --completed`, which the refusal's recovery entry says to run, removed
// nothing: it removes only states marked completed. So every run of the
// source offered the resume again. The resume marks the state completed now.
//
// Review round 2: and it succeeds, as `cargoship resume ID` does for a state
// marked completed. There is nothing to resume, so it isn't an error.
func TestResume_ACompletedUploadsLeftStateCanBeCleaned(t *testing.T) {
	for i, c := range []struct {
		name string
		run  func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--direct-upload=false")
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-state-1756-%d", i)
			src, id := completedWithLeftState(t, e, prefix)
			before := e.keys(t, prefix)

			out, err := c.run(t, e, src, prefix, id)
			require.NoError(t, err, "a completed upload has nothing to resume:\n%s", out)
			assert.Contains(t, out, "already completed — nothing to resume")
			assert.Contains(t, out, "`cargoship resume clean --completed` removes it")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded or deleted")
			kept, lerr := resume.LoadState(id)
			require.NoError(t, lerr, "the resume keeps the state")
			assert.True(t, kept.IsComplete(), "and marks it completed")

			out, err = runOut(t, NewResumeCmd(), "clean", "--completed")
			require.NoError(t, err, out)
			// The package's tests share a HOME, so others' states may be among them.
			assert.Regexp(t, `Removed [1-9][0-9]* completed upload state\(s\)`, out)
			assert.False(t, resume.StateExists(id), "the state is gone")
		})
	}
}

// TestUpload_ResumingACompletedUploadTwice pins #1786 review round 2: a
// resume that finds its upload already completed succeeds, so a retry loop
// around `upload --resume` ends, and a second run doesn't start a new upload
// of the source: the state the first marked completed says the upload is
// done. The first used to fail with "refusing to resume it", once it had
// marked the state, and the second, which then found no interrupted upload,
// started a new one.
func TestUpload_ResumingACompletedUploadTwice(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "completed-state-1756-twice"
	src, id := completedWithLeftState(t, e, prefix)

	out, err := e.upload(t, src, prefix, "--resume", "--direct-upload=false")
	assert.NoError(t, err, "the first run finds the upload complete:\n%s", out)
	assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")

	out, err = e.upload(t, src, prefix, "--resume", "--direct-upload=false", "--json")
	require.NoError(t, err, "the second run finds the state marked completed:\n%s", out)
	assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")
	assert.NotContains(t, out, "starting a new upload")
	var res struct {
		UploadID         string `json:"upload_id"`
		ManifestKey      string `json:"manifest_key"`
		AlreadyCompleted bool   `json:"already_completed"`
	}
	start := strings.LastIndex(out, "{\n  \"upload_id\"")
	require.GreaterOrEqual(t, start, 0, "the JSON result is printed:\n%s", out)
	require.NoError(t, json.Unmarshal([]byte(out[start:]), &res), out)
	assert.Equal(t, id, res.UploadID)
	assert.True(t, res.AlreadyCompleted)
	assert.Equal(t, prefix+"/uploads/"+id+"/manifest.json.gz", res.ManifestKey)

	assert.Equal(t, []string{id}, uploadIDs(e.keys(t, prefix), prefix), "the prefix holds the one upload")
	kept, lerr := resume.LoadState(id)
	require.NoError(t, lerr)
	assert.True(t, kept.IsComplete())
}
