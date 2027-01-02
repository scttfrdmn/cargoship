package resume

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// asV057 rewrites the JSON file at path as v0.57.0 wrote it: without the
// format floor.
func asV057(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Contains(t, fields, floor.Key, "what this build saves carries the floor")
	delete(fields, floor.Key)
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// TestState_RefusesWhatAReleaseBeforeTheFloorSaved pins #3166 for local
// resume state: a state and a parent snapshot v0.57.0 saved, which carry no
// format floor, are refused by every read with the one message, and a list
// of the states skips the state, saying so and how to remove it. What this
// build saves reads back.
func TestState_RefusesWhatAReleaseBeforeTheFloorSaved(t *testing.T) {
	id := fmt.Sprintf("floor-3166-%x", time.Now().UnixNano())
	t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data", Bucket: "b",
		Prefix: "p", Settings: &UploadSettings{}}))
	require.NoError(t, SaveParentSnapshot(id, &ParentSnapshot{UploadID: "parent", Objects: map[string]string{"k": "e"}}))
	dir, err := GetStateDir()
	require.NoError(t, err)
	statePath := filepath.Join(dir, id+StateFileExtension)
	snapPath := filepath.Join(dir, id+ParentSnapshotExtension)

	st, err := LoadState(id)
	require.NoError(t, err, "this build's state reads back")
	assert.Equal(t, floor.Mark, st.Floor)
	_, err = LoadStateSummary(id)
	require.NoError(t, err)
	_, err = LoadParentSnapshot(id)
	require.NoError(t, err)

	asV057(t, statePath)
	asV057(t, snapPath)
	// #3166 review round 6: each read gives the way on from a state, once,
	// and not a manifest's, to upload it again.
	wantState := "the resume state of upload " + id + ": " + floor.Message + "; its file is " + statePath +
		", which `cargoship resume clean " + id + "` removes"
	for name, read := range map[string]func() error{
		"LoadState":        func() error { _, err := LoadState(id); return err },
		"LoadStateSummary": func() error { _, err := LoadStateSummary(id); return err },
		"MarkCompleted":    func() error { return MarkCompleted(id) },
		"FloorRefusal of LoadState": func() error {
			_, err := LoadState(id)
			return FloorRefusal(id, err)
		},
	} {
		err := read()
		require.ErrorIs(t, err, floor.ErrBelow, name)
		assert.Equal(t, wantState, err.Error(), name)
		assert.NotContains(t, err.Error(), "upload it again", name)
	}
	_, err = LoadParentSnapshot(id)
	require.ErrorIs(t, err, floor.ErrBelow)
	assert.Equal(t, "the parent snapshot of upload "+id+": "+floor.Message+"; its file is "+snapPath+
		", which `cargoship resume clean "+id+"` removes, with the upload's state", err.Error())
	assert.Equal(t, err.Error(), ParentSnapshotFloorRefusal(id, err).Error(), "the way on, once")

	for name, list := range map[string]func() ([]SkippedState, error){
		"ListStates":         func() ([]SkippedState, error) { _, s, err := ListStates(); return s, err },
		"ListStateSummaries": func() ([]SkippedState, error) { _, s, err := ListStateSummaries(); return s, err },
	} {
		skipped, err := list()
		require.NoError(t, err, name)
		var mine *SkippedState
		for i := range skipped {
			if skipped[i].UploadID == id {
				mine = &skipped[i]
			}
		}
		require.NotNil(t, mine, "%s: the refused state is skipped, and said to be", name)
		assert.True(t, errors.Is(mine.Err, floor.ErrBelow), "%s: %v", name, mine.Err)
		assert.Contains(t, mine.String(), floor.Message, name)
		assert.Contains(t, mine.String(), "its file is "+statePath+", which `cargoship resume clean "+id+"` removes",
			name)
		assert.Equal(t, 1, strings.Count(mine.String(), "resume clean"), "%s: the way on, once: %s", name, mine)
		assert.NotContains(t, mine.String(), "upload it again", name)
	}

	// A state a later release saved is refused as that.
	data, err := os.ReadFile(statePath) // #nosec G304 -- the test's own state file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	fields[floor.Key] = json.RawMessage(`"v0.59"`)
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))
	_, err = LoadState(id)
	require.ErrorIs(t, err, floor.ErrNewer)

	// #3166 review round 3: and a list names it with its file, and the way on
	// from it, to upgrade: nothing removes it.
	_, skipped, err := ListStates()
	require.NoError(t, err)
	var newer *SkippedState
	for i := range skipped {
		if skipped[i].UploadID == id {
			newer = &skipped[i]
		}
	}
	require.NotNil(t, newer)
	assert.Contains(t, newer.String(), "upgrade cargoship to read it; its file, "+statePath+", is kept as it is")
	assert.NotContains(t, newer.String(), "resume clean", "nothing says to remove a later release's state")
	assert.Equal(t, 1, strings.Count(newer.String(), "is kept as it is"), "once: %s", newer)
}
