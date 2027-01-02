package pipeline

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestDeleteLocalState_SaysWhatItDidInTheRunsStateNotes pins #3170 review,
// round 6: a completed run's removal of its local resume state removes a
// damaged parent snapshot beside it (round 4, finding 4), and said so on
// stderr, raw, in a ghostship or sync cycle too, whose heartbeat didn't
// carry it. It says so in the config's StateNotes now, the cycle's notes.
func TestDeleteLocalState_SaysWhatItDidInTheRunsStateNotes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const id = "20261231-u3170n"
	var notes bytes.Buffer
	cfg := &PipelineConfig{UploadID: id, EnableLocalState: true, StateNotes: &notes}
	state := NewUploadState(cfg)
	require.NoError(t, resume.SaveState(state))
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	snap := filepath.Join(dir, id+resume.ParentSnapshotExtension)
	require.NoError(t, os.WriteFile(snap, []byte("{"), 0o600)) // damaged

	p := &Pipeline{config: cfg, uploadState: state, progress: &ProgressTracker{}}
	stdout, stderr := captureStdio(t, "", func(<-chan struct{}) { p.deleteLocalState() })
	assert.False(t, resume.StateExists(id), "the state is removed")
	assert.NoFileExists(t, snap, "with the damaged snapshot beside it")
	assert.Contains(t, notes.String(), "removed the parent snapshot of upload "+id+", "+snap+", which was damaged",
		"in the run's state notes")
	assert.NotContains(t, stderr, "parent snapshot", "not on stderr")
	assert.NotContains(t, stdout, "parent snapshot")
}
