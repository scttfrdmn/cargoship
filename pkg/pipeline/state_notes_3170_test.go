package pipeline

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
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
	var notes, warnings bytes.Buffer
	cfg := &PipelineConfig{UploadID: id, EnableLocalState: true,
		StateNotes: resume.Notes{Replaced: &notes, Warnings: &warnings}}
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
	assert.Empty(t, warnings.String(), "a note, not a warning")
	assert.NotContains(t, stderr, "parent snapshot", "not on stderr")
	assert.NotContains(t, stdout, "parent snapshot")
}

// TestDeleteLocalState_SaysAStateItCouldntRemoveAsAWarning pins #3170
// review, round 7: a completed run's removal of its local resume state
// that fails, and its mark of the state completed that fails after it,
// said so in the same sink as a parent snapshot's note, as "Warning:
// Failed to delete local state…", so a cycle logged it as a cache
// replacement. Each is a warning now, in the CLI's warning form, in the
// run's StateNotes.Warnings, and no note.
func TestDeleteLocalState_SaysAStateItCouldntRemoveAsAWarning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const id = "20261231-u3170w"
	var notes, warnings bytes.Buffer
	cfg := &PipelineConfig{UploadID: id, EnableLocalState: true,
		StateNotes: resume.Notes{Replaced: &notes, Warnings: &warnings}}
	state := NewUploadState(cfg)
	require.NoError(t, resume.SaveState(state))
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	path := filepath.Join(dir, id+resume.StateFileExtension)
	require.NoError(t, os.WriteFile(path, []byte(`{"format_floor":"v0.99"}`), 0o600)) // a later release's: kept

	p := &Pipeline{config: cfg, uploadState: state, progress: &ProgressTracker{}}
	_, stderr := captureStdio(t, "", func(<-chan struct{}) { p.deleteLocalState() })
	assert.FileExists(t, path, "the later release's state is kept")
	lines := strings.Split(strings.TrimSuffix(warnings.String(), "\n"), "\n")
	require.Len(t, lines, 2, "the removal, and the mark:\n%s", warnings.String())
	assert.True(t, strings.HasPrefix(lines[0], "⚠️  Warning: the local resume state of upload "+id+
		" couldn't be removed: "), lines[0])
	assert.True(t, strings.HasPrefix(lines[1], "⚠️  Warning: the local resume state of upload "+id+
		" couldn't be marked completed either: "), lines[1])
	assert.Empty(t, notes.String(), "a warning, not a note")
	assert.NotContains(t, stderr, "local resume state", "not on stderr")
}
