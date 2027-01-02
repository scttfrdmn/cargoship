package resume

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeleteState_RemovesADamagedSnapshotWithItsState pins #3170 review,
// round 4, finding 4: a parent snapshot is a cache's record, kept for the
// state beside it, and DeleteState kept the state whenever a read refused
// the snapshot, so `resume clean --completed` and a ghostship agent's
// retire failed on a completed or failed state beside a damaged snapshot
// until the snapshot was removed by hand. The state's removal removes one
// that is this release's own older form, or damaged, with it now, and
// RemoveStates says so, naming the snapshot, why, and that its state is
// removed. A later release's snapshot, one it can't read, and one a release
// before v0.58.0 saved keep both, as before.
func TestDeleteState_RemovesADamagedSnapshotWithItsState(t *testing.T) {
	snapDamages := []damage{
		{"incomplete", func(t *testing.T, path string) { rewriteJSON(t, path, func(m map[string]any) { delete(m, "objects") }) }},
	}
	for _, d := range damages() {
		if d.name != "incomplete" {
			snapDamages = append(snapDamages, d)
		}
	}
	removes := map[string]string{"incomplete": "this release's own older form", "not JSON": "damaged"}
	for _, d := range snapDamages {
		for name, op := range map[string]func(id string) (string, error){
			"DeleteState": func(id string) (string, error) { return "", DeleteStateNoting(id, NotesTo(io.Discard)) },
			"RemoveStates": func(id string) (string, error) {
				var warn bytes.Buffer
				_, err := RemoveStates([]string{id}, time.Hour, &warn)
				return warn.String(), err
			},
		} {
			t.Run(d.name+", "+name, func(t *testing.T) {
				id, statePath, snapPath := keptState(t)
				t.Cleanup(func() { _ = os.Chmod(snapPath, 0o600); _ = os.Remove(snapPath); _ = RemoveStateAsAsked(id, io.Discard) })
				state := snapshotOf(t, statePath)
				d.do(t, snapPath)
				snap := snapshotOf(t, snapPath)

				said, err := op(id)
				class, removed := removes[d.name]
				if !removed {
					require.Error(t, err, "the snapshot keeps the state, and its refusal is the error")
					assert.Contains(t, err.Error()+said, "kept the parent snapshot of upload "+id+", "+snapPath+
						", as it is, not removed")
					unchanged(t, statePath, state, "the state")
					unchanged(t, snapPath, snap, "the snapshot beside it")
					return
				}
				require.NoError(t, err, "the state is removed, and the snapshot with it:\n%s", said)
				assert.NoFileExists(t, statePath)
				assert.NoFileExists(t, snapPath, "the snapshot's state, its owner, is removed")
				if name == "RemoveStates" {
					assert.Contains(t, said, "⚠️  removed the parent snapshot of upload "+id+", "+snapPath+", which was "+
						class+": ")
					assert.Contains(t, said, "with the resume state of upload "+id+" it was saved beside, which is removed")
				}
			})
		}
	}
}

// TestCleanupOrphanedParentSnapshots_RemovesADamagedOrphan pins #3170
// review, round 4, for a parent snapshot no state is left for: the removal
// of orphans (CleanupOrphanedParentSnapshots, which RemoveStates and each
// form of `resume clean` run) kept one a read refused, whatever the reason,
// and failed on it until the file was removed by hand. A snapshot is a
// cache's record, and an orphan's owner, its state, is gone: one that is
// this release's own older form, or damaged, is removed now, with a note
// that names it, why, and that no state is left for it. A later release's
// snapshot, one it can't read, and one a release before v0.58.0 saved are
// kept, as before.
func TestCleanupOrphanedParentSnapshots_RemovesADamagedOrphan(t *testing.T) {
	snapDamages := []damage{
		{"incomplete", func(t *testing.T, path string) { rewriteJSON(t, path, func(m map[string]any) { delete(m, "objects") }) }},
	}
	for _, d := range damages() {
		if d.name != "incomplete" {
			snapDamages = append(snapDamages, d)
		}
	}
	removes := map[string]string{"incomplete": "this release's own older form", "not JSON": "damaged"}
	for _, d := range snapDamages {
		t.Run(d.name, func(t *testing.T) {
			id, statePath, snapPath := keptState(t)
			t.Cleanup(func() { _ = os.Chmod(snapPath, 0o600); _ = os.Remove(snapPath); _ = RemoveStateAsAsked(id, io.Discard) })
			require.NoError(t, os.Remove(statePath)) // an orphan
			d.do(t, snapPath)
			snap := snapshotOf(t, snapPath)

			var warn bytes.Buffer
			_, err := RemoveStates(nil, -time.Hour, &warn)
			said := warn.String()
			class, removed := removes[d.name]
			if !removed {
				require.Error(t, err, "the orphan is kept, and its refusal is the error:\n%s", said)
				assert.Contains(t, err.Error()+said, "kept the parent snapshot of upload "+id+", "+snapPath+
					", as it is, not removed")
				unchanged(t, snapPath, snap, "the orphan")
				return
			}
			require.NoError(t, err, "the orphan is removed:\n%s", said)
			assert.NoFileExists(t, snapPath, "its owner, the state, is gone")
			assert.Contains(t, said, "⚠️  removed the parent snapshot of upload "+id+", "+snapPath+", which was "+
				class+": ")
			assert.Contains(t, said, ", which no resume state is left for\n")
		})
	}
}
