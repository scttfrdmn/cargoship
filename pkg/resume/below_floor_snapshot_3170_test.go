package resume

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
)

// TestReplaceParentSnapshot_KeepsASnapshotBelowTheFloor pins #3170's
// review, round 4, decision 1, for the parent snapshot: one a release
// before v0.58.0 saved is Older by class (floor.ErrBelow), but the format
// floor refuses it (#3166, CS-13(b)), and a pre-floor record is refused,
// never written over on that account. A fresh snapshot, the snapshot's
// sound replacement, took it for this release's own older form, wrote over
// it, and noted that. It keeps it as it is, with the floor's refusal and
// its way on once, and notes nothing.
func TestReplaceParentSnapshot_KeepsASnapshotBelowTheFloor(t *testing.T) {
	id, _, snapPath := keptState(t)
	t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	asV057(t, snapPath)
	before := snapshotOf(t, snapPath)
	_, rerr := LoadParentSnapshot(id)
	require.ErrorIs(t, rerr, floor.ErrBelow)
	assert.Equal(t, keep.Older, keep.ClassOf(rerr), "Older by class")

	note, err := ReplaceParentSnapshot(id, &ParentSnapshot{UploadID: "parent", Objects: map[string]string{"k": "f"}})
	require.ErrorIs(t, err, keep.ErrKept, "a fresh snapshot kept a snapshot below the floor")
	require.ErrorIs(t, err, floor.ErrBelow)
	assert.Empty(t, note, "nothing is noted replaced")
	assert.Contains(t, err.Error(), ", "+snapPath+", as it is, not written over: ")
	way := floor.WayOn(err)
	require.NotEmpty(t, way)
	assert.Equal(t, 1, strings.Count(err.Error(), way), "the way on once: %s", err)
	unchanged(t, snapPath, before, "a fresh snapshot")
}
