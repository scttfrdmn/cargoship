package cmd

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

// TestSaveParentSnapshot_TheDropRemovesADamagedSnapshot pins #3170 review,
// round 6, finding 5, where an upload, a sync or a cycle removes the
// snapshot of the version it built on, once its run is over and left no
// state to resume (saveParentSnapshot's drop): the removal was a plain one,
// which kept a snapshot damaged since it was saved, with no state left for
// it, and warned of the refusal. The run, its owner, is over, so it is a
// sound removal now: the snapshot is removed, and the drop says so once, in
// the CLI's warning form, as a cycle's heartbeat carries it.
func TestSaveParentSnapshot_TheDropRemovesADamagedSnapshot(t *testing.T) {
	const id = "20270102-0000000000003170"
	parent := &syncParent{uploadID: "20261201-parent", objects: map[string]string{"base/data/a": `"e1"`}}
	var w bytes.Buffer
	drop := saveParentSnapshot(&w, id, parent, "")
	require.Empty(t, w.String(), "a fresh snapshot, over none")
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	snap := filepath.Join(dir, id+resume.ParentSnapshotExtension)
	t.Cleanup(func() { _ = os.Remove(snap) })
	require.FileExists(t, snap)
	require.NoError(t, os.WriteFile(snap, []byte("{"), 0o600)) // damaged since

	drop()
	said := w.String()
	assert.NoFileExists(t, snap, "the run is over, and left no state to resume:\n%s", said)
	assert.True(t, strings.HasPrefix(said, "⚠️  removed the parent snapshot of upload "+id+", "+snap+
		", which was damaged: "), "the note, in the CLI's warning form:\n%s", said)
	assert.True(t, strings.HasSuffix(said, ", which no state to resume is left for\n"), said)
	assert.Equal(t, 1, strings.Count(said, "\n"), "said once:\n%s", said)
}
