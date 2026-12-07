//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_ACompletedUploadsLeftStateCanBeCleaned pins #1756. An upload
// stores its final manifest, then removes its local resume state. One killed
// in between (kill -9, the OOM killer, a crash, a closed SSH session) left a
// state not marked completed. Each resume of it was refused as already
// completed, and kept the state, and `cargoship resume clean --completed`, which
// the refusal's recovery entry says to run, removed nothing: it removes only
// states marked completed. So every run of the source offered the resume
// again. The refusal marks the state completed now.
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
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("completed-state-1756-%d", i)
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "")
			state, err := resume.LoadState(id)
			require.NoError(t, err)
			out, err := runResumeCmd(t, id)
			require.NoError(t, err, "the resume completes the upload: %s", out)
			require.False(t, resume.StateExists(id), "and removes its state")

			// 1. As a run killed once its manifest was stored, before it
			// removed its state, leaves it.
			require.NoError(t, resume.SaveState(state))

			// 3. The resume is refused, as the upload is complete.
			out, err = c.run(t, e, src, prefix, id)
			require.Error(t, err, out)
			t.Log(err)
			assert.ErrorContains(t, err, "already completed")
			assert.ErrorContains(t, err, "`cargoship resume clean --completed` removes it")
			kept, lerr := resume.LoadState(id)
			require.NoError(t, lerr, "the refusal keeps the state")
			assert.True(t, kept.IsComplete(), "and marks it completed")

			// 4. `resume clean --completed` removes it.
			out, err = runOut(t, NewResumeCmd(), "clean", "--completed")
			require.NoError(t, err, out)
			// The package's tests share a HOME, so others' states may be among them.
			assert.Regexp(t, `Removed [1-9][0-9]* completed upload state\(s\)`, out)
			assert.False(t, resume.StateExists(id), "the state is gone")
		})
	}
}
