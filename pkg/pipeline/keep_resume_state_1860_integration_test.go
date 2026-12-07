//go:build integration

package pipeline

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestKeepResumeState_SavesTheLocalState pins #1860. keepResumeState, which
// ends a failed run that keeps what it stored (cleanup off), saved only the
// partial manifest. The local state, which `cargoship resume` reads, was the
// savers' to save once the first chunk was stored, and haltSavers stops them
// before that save when the store lands just before it (#1827: none starts
// once halting). Such a run kept no local state, and `cargoship resume <id>`
// said "state file not found". Here the first store is marked and the savers
// halt before either runs, as in that race. A fresh run that cleans up keeps
// nothing: its cleanup deletes the local state with what it stored.
func TestKeepResumeState_SavesTheLocalState(t *testing.T) {
	f := newModeFixture(t)
	for _, tc := range []struct {
		name    string
		cleanup bool
		kept    bool
	}{
		{"cleanup off: the local state is kept", false, true},
		{"cleanup on: nothing is kept for its cleanup to delete", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := saverPipeline(t, f, http.DefaultTransport)
			p.config.CleanupOnFailure = tc.cleanup
			p.haltSavers()
			_, err := resume.LoadState(p.config.UploadID)
			require.ErrorIs(t, err, resume.ErrStateNotFound, "the savers halted before either saved")

			_ = stdoutOf(t, func() { p.keepResumeState(context.Background(), false) })

			state, err := resume.LoadState(p.config.UploadID)
			if !tc.kept {
				assert.ErrorIs(t, err, resume.ErrStateNotFound, "a run that cleans up keeps no local state")
				return
			}
			require.NoError(t, err, "a failed run that keeps what it stored keeps the local state `cargoship resume` reads")
			assert.Equal(t, p.config.UploadID, state.UploadID)
			assert.NotNil(t, state.Settings, "with the settings the resume rebuilds the upload from")
		})
	}
}
