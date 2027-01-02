package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
				assert.Contains(t, out, "⚠️  removed the parent snapshot of upload "+id+", "+snap+", which was "+d.class+
					": ")
				assert.Contains(t, out, "with the resume state of upload "+id+" it was saved beside, which is removed")
			})
		}
	}
}

// orphanedSnapshot3170 saves a parent snapshot of upload id, with no state
// beside it, damages it with do, dates it two days back, past the age the
// clean and an agent's sweep remove an orphan at, and returns its file.
func orphanedSnapshot3170(t *testing.T, id string, do func(t *testing.T, path string)) string {
	t.Helper()
	snap := damagedSnapshot3170(t, id, do)
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(snap, old, old))
	return snap
}

// TestResumeClean_RemovesADamagedOrphanedSnapshot pins #3170 review, round
// 4, for a parent snapshot no state is left for: `resume clean` and
// `resume clean --completed` kept a day-old orphan a read refused, whatever
// the reason, and failed, exit 1, until the file was removed by hand; an
// agent's sweep warned of it every time. A snapshot is a cache's record,
// and an orphan's owner is gone: each removes one that is this release's
// own older form, or damaged, says so, and the clean exits 0.
func TestResumeClean_RemovesADamagedOrphanedSnapshot(t *testing.T) {
	for i, args := range [][]string{nil, {"--completed"}} {
		for j, d := range snapshotDamages3170 {
			t.Run(fmt.Sprintf("resume clean %v, %s", args, d.name), func(t *testing.T) {
				id := fmt.Sprintf("20261231-3170da0a0000%d%d", i, j)
				snap := orphanedSnapshot3170(t, id, d.do)

				out, err := runResumeClean(t, args...)
				require.NoError(t, err, "the orphan is removed:\n%s", out)
				assert.NoFileExists(t, snap)
				assert.Contains(t, out, "⚠️  removed the parent snapshot of upload "+id+", "+snap+", which was "+
					d.class+": ")
				assert.Contains(t, out, ", which no resume state is left for")
			})
		}
	}
	for j, d := range snapshotDamages3170 {
		t.Run("an agent's sweep, "+d.name, func(t *testing.T) {
			id := fmt.Sprintf("20261231-3170da0b0000%d", j)
			snap := orphanedSnapshot3170(t, id, d.do)

			var log bytes.Buffer
			sweepOrphanedSnapshots(slog.New(slog.NewJSONHandler(&log, nil)))
			assert.NoFileExists(t, snap, "the orphan is removed:\n%s", log.String())
			assert.NotContains(t, log.String(), "couldn't remove")
			assert.NotContains(t, log.String(), "is kept")
			// A record's fields as logged, not as a text handler quotes them:
			// on Windows it escapes each backslash of the path.
			var rec map[string]any
			for l := range strings.Lines(log.String()) {
				var r map[string]any
				require.NoError(t, json.Unmarshal([]byte(l), &r), l)
				if r["msg"] == "removed a parent snapshot no resume state is left for" {
					rec = r
				}
			}
			require.NotNil(t, rec, "the sweep logs the note:\n%s", log.String())
			assert.Equal(t, "WARN", rec["level"])
			assert.Contains(t, fmt.Sprint(rec["note"]), "removed the parent snapshot of upload "+id+", "+snap+
				", which was "+d.class)
		})
	}
}
