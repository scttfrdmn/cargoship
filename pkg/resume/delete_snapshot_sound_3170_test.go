package resume

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
)

// snapshotDamages3170 are the damages of a parent snapshot a removal is
// tried on, and the class of each one a sound removal removes.
func snapshotDamages3170() (ds []damage, removes map[string]string) {
	ds = []damage{
		{"incomplete", func(t *testing.T, path string) { rewriteJSON(t, path, func(m map[string]any) { delete(m, "objects") }) }},
	}
	for _, d := range damages() {
		if d.name != "incomplete" {
			ds = append(ds, d)
		}
	}
	return ds, map[string]string{"incomplete": "this release's own older form", "not JSON": "damaged"}
}

// TestDeleteParentSnapshot_RemovesADamagedSnapshotOfARunThatIsOver pins
// #3170 review, round 6, finding 5: an upload's run removes the snapshot of
// the version it built on once it is over and left no state to resume
// (saveParentSnapshot's drop), and it did so with a plain removal, which
// kept a damaged snapshot, or this release's own older form of one, with no
// state left for it. The run, its owner, is over, so the removal is a sound
// one now: it removes either, and says so, naming the snapshot, why, and
// that no state to resume is left for it. A later release's snapshot, one
// it can't read, and one a release before v0.58.0 saved are kept, and that
// is the error.
func TestDeleteParentSnapshot_RemovesADamagedSnapshotOfARunThatIsOver(t *testing.T) {
	ds, removes := snapshotDamages3170()
	for _, d := range ds {
		t.Run(d.name, func(t *testing.T) {
			id, statePath, snapPath := keptState(t)
			t.Cleanup(func() { _ = os.Chmod(snapPath, 0o600); _ = os.Remove(snapPath); _ = RemoveStateAsAsked(id, io.Discard) })
			require.NoError(t, os.Remove(statePath)) // the run is over, and left none
			d.do(t, snapPath)
			snap := snapshotOf(t, snapPath)

			var warn bytes.Buffer
			err := DeleteParentSnapshotNoting(id, &warn)
			said := warn.String()
			class, removed := removes[d.name]
			if !removed {
				require.ErrorIs(t, err, keep.ErrKept, "the snapshot is kept, and that is the error:\n%s", said)
				assert.Contains(t, err.Error(), "kept the parent snapshot of upload "+id+", "+snapPath+
					", as it is, not removed")
				assert.Empty(t, said)
				unchanged(t, snapPath, snap, "the snapshot")
				return
			}
			require.NoError(t, err, "the snapshot is removed:\n%s", said)
			assert.NoFileExists(t, snapPath, "its owner, the run, is over")
			assert.True(t, len(said) > 0 && bytes.HasPrefix(warn.Bytes(), []byte("⚠️  removed the parent snapshot of "+
				"upload "+id+", "+snapPath+", which was "+class+": ")), "the note, in the CLI's warning form:\n%s", said)
			assert.Contains(t, said, ", which no state to resume is left for\n")
		})
	}
}

// TestDeleteState_SaysNoStateWasThereBesideASnapshotWithNone pins #3170
// review, round 6, finding 5, on the note of a parent snapshot a state's
// removal removes: when there was no state file, the note said the snapshot
// went "with the resume state of upload X it was saved beside, which is
// removed", a state that wasn't there. It says no resume state is left for
// it now, as the removal of an orphan does.
func TestDeleteState_SaysNoStateWasThereBesideASnapshotWithNone(t *testing.T) {
	id, statePath, snapPath := keptState(t)
	t.Cleanup(func() { _ = os.Remove(snapPath); _ = RemoveStateAsAsked(id, io.Discard) })
	require.NoError(t, os.Remove(statePath))
	require.NoError(t, os.WriteFile(snapPath, []byte("{"), 0o600))

	var warn, warnings bytes.Buffer
	require.NoError(t, DeleteStateNoting(id, Notes{Replaced: &warn, Warnings: &warnings}))
	said := warn.String()
	assert.Empty(t, warnings.String(), "a removal it made is a note, not a warning")
	assert.NoFileExists(t, snapPath)
	assert.Contains(t, said, "⚠️  removed the parent snapshot of upload "+id+", "+snapPath+", which was damaged: ")
	assert.Contains(t, said, ", which no resume state is left for\n")
	assert.NotContains(t, said, "saved beside", "there was no state to remove:\n%s", said)
}
