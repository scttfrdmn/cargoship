package cmd

import (
	"bytes"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestKeepResumedState_RefusesAStateRemovedSince pins #1924 review round 4's
// L2. `upload`'s "Resume?" prompt is open before the resume saves its state,
// so a ghostship agent may retire the state, and its parent snapshot, while
// it waits. A yes then saved the state back without its snapshot. A state
// that is gone by then is refused, and not saved back. One that is there is
// saved, which stamps it.
func TestKeepResumedState_RefusesAStateRemovedSince(t *testing.T) {
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	old := time.Now().Add(-time.Hour)
	st := &resume.UploadState{UploadID: id, StartTime: old, SourceDir: t.TempDir(), Bucket: "b", Prefix: "writers/w1",
		Settings: &resume.UploadSettings{Cycle: resume.CycleGhostship, WriterID: "w1", TrackDeletes: new(true)}}
	require.NoError(t, resume.SaveState(st))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	loaded, err := resume.LoadState(id)
	require.NoError(t, err)
	var warn bytes.Buffer
	require.NoError(t, keepResumedState(&warn, loaded), "a state that is there is saved")
	assert.Empty(t, warn.String())
	assert.WithinDuration(t, time.Now(), loaded.LastSave, time.Minute, "and stamped")

	require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)), "the agent retires it while the prompt is open")
	err = keepResumedState(&warn, loaded)
	require.Error(t, err)
	assert.ErrorContains(t, err, "the local resume state of upload "+id+" was removed after this run read it, as a "+
		"ghostship agent removes a failed cycle's state")
	assert.ErrorContains(t, err, "Stop the agent, and start the upload again")
	assert.False(t, resume.StateExists(id), "it isn't saved back without its snapshot")
}
