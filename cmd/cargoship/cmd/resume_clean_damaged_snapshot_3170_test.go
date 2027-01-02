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

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// snapshotDamages3170 are the ways a parent snapshot beside a state comes
// to be one the state's removal removes with it (#3170 review, round 4,
// finding 4), each with the class its note names: this release's own
// older form, and a damaged one.
var snapshotDamages3170 = []struct {
	name, class string
	do          func(t *testing.T, path string)
}{
	{"incomplete", "this release's own older form", func(t *testing.T, path string) {
		data, err := os.ReadFile(path) // #nosec G304 -- the test's own snapshot
		require.NoError(t, err)
		var m map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &m))
		delete(m, "objects")
		data, err = json.Marshal(m)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
	}},
	{"not JSON", "damaged", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("{"), 0o600)) }},
}

// damagedSnapshot3170 saves a parent snapshot beside upload id's state,
// damages it with do, and returns its file.
func damagedSnapshot3170(t *testing.T, id string, do func(t *testing.T, path string)) string {
	t.Helper()
	require.NoError(t, resume.SaveParentSnapshot(id, &resume.ParentSnapshot{UploadID: "parent",
		Objects: map[string]string{"k": "e"}}))
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	snap := filepath.Join(dir, id+resume.ParentSnapshotExtension)
	t.Cleanup(func() { _ = os.Remove(snap) })
	do(t, snap)
	return snap
}

// TestResumeClean_RemovesAStateBesideADamagedSnapshot pins #3170 review,
// round 4, finding 4: `resume clean --completed` and `resume clean` kept a
// state whose parent snapshot beside it a read refused, whatever the
// reason, and failed, exit 1, so a completed state beside a damaged
// snapshot was left until the snapshot was removed by hand. A snapshot is
// a cache's record, and its owner, the state, is going: each removes one
// that is this release's own older form, or damaged, with the state, says
// so, and exits 0.
func TestResumeClean_RemovesAStateBesideADamagedSnapshot(t *testing.T) {
	for i, tc := range cleanForms3159[1:] {
		for j, d := range snapshotDamages3170 {
			t.Run(tc.name+", "+d.name, func(t *testing.T) {
				id := fmt.Sprintf("20261231-3170da00000%d%d", i, j)
				saveState3159(t, id, tc.done, time.Now().Add(-tc.started))
				snap := damagedSnapshot3170(t, id, d.do)
				lock := crashedRunsLock(t, id)

				out, err := runResumeClean(t, tc.args(id)...)
				require.NoError(t, err, "the state and its snapshot are removed:\n%s", out)
				assert.False(t, resume.StateExists(id), "the state is removed:\n%s", out)
				assert.NoFileExists(t, snap, "with the snapshot beside it")
				assert.NoFileExists(t, lock, "and its lock file")
				assert.Contains(t, out, "Note: removed the parent snapshot of upload "+id+", "+snap+", which was "+d.class+
					": ")
				assert.Contains(t, out, "with the resume state of upload "+id+" it was saved beside, which is removed")
			})
		}
	}
}
