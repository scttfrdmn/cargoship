package resume

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeleteState_ASnapshotItCouldntRemoveIsAWarning pins #3170 review,
// round 7, finding 5, on the form of the line a removal of a state says
// when the state is gone and the snapshot beside it couldn't be removed,
// which no test asserted: a warning, in the CLI's warning form (#1936), on
// the warnings, and no note.
func TestDeleteState_ASnapshotItCouldntRemoveIsAWarning(t *testing.T) {
	id, statePath, snapPath := keptState(t)
	t.Cleanup(func() { _ = os.Remove(snapPath) })
	var notes, warnings bytes.Buffer

	err := deleteStateNoting(id, Notes{Replaced: &notes, Warnings: &warnings}, func(string) error {
		return errors.New("cargoship-test 3170: planted")
	})
	require.NoError(t, err, "the state is removed; the snapshot left behind is a warning")
	assert.NoFileExists(t, statePath)
	assert.FileExists(t, snapPath)
	assert.Equal(t, "⚠️  Warning: the state of upload "+id+" was deleted, but not its parent snapshot: remove the "+
		"parent snapshot of upload "+id+", "+snapPath+": cargoship-test 3170: planted\n", warnings.String())
	assert.Empty(t, notes.String())
}

// TestRemoveStateAsAsked_ASnapshotItCouldntRemoveIsAWarning pins #3170
// review, round 7, finding 5, for `resume clean <id>`'s removal: a
// snapshot it couldn't remove once the state is gone is a warning on the
// writer the clean gives, in the CLI's warning form. It was on stderr,
// unasked, and no test asserted it.
func TestRemoveStateAsAsked_ASnapshotItCouldntRemoveIsAWarning(t *testing.T) {
	const id = "20270102-snapshot-stuck-3170"
	require.NoError(t, SaveState(&UploadState{UploadID: id, SourceDir: "/src", Bucket: "b", StartTime: time.Now(),
		Settings: &UploadSettings{}}))
	dir, err := GetStateDir()
	require.NoError(t, err)
	path, err := parentSnapshotPath(dir, id)
	require.NoError(t, err)
	// A directory with a file in it is a snapshot a removal can't remove.
	require.NoError(t, os.MkdirAll(filepath.Join(path, "x"), 0o700))
	t.Cleanup(func() { _ = os.RemoveAll(path) })

	var warn bytes.Buffer
	require.NoError(t, RemoveStateAsAsked(id, &warn))
	assert.False(t, StateExists(id))
	said := warn.String()
	assert.True(t, strings.HasPrefix(said, "⚠️  Warning: the state of upload "+id+" was deleted, but not its parent "+
		"snapshot: remove the parent snapshot of upload "+id+", "+path+": "), said)
	assert.Equal(t, 1, strings.Count(said, "\n"), said)
	assert.True(t, strings.HasSuffix(said, "\n"), said)
}
