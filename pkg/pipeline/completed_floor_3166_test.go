package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRefuseCompletedResume_RefusesAStateTheFloorRefuses pins #3166 review
// round 4: a resume that found its upload complete, whose local resume state
// the format floor refused as it marked it completed, returned the upload
// found complete, which every caller takes for success, with the floor's
// refusal, and a way on of deleting the files, as a warning beside it: the
// run exited 0, and said to delete a state a later release saved. It is a
// refusal now, which no caller takes for a completed upload, named by the
// floor, and the state is as it was.
func TestRefuseCompletedResume_RefusesAStateTheFloorRefuses(t *testing.T) {
	for _, mark := range []string{"", "v0.59"} {
		t.Run(fmt.Sprintf("floor %q", mark), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			id := fmt.Sprintf("completed-floor-%x", time.Now().UnixNano())
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(), Bucket: "b",
				Prefix: "p"}))
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+resume.StateFileExtension)
			data, err := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &fields))
			delete(fields, floor.Key)
			if mark != "" {
				fields[floor.Key] = json.RawMessage(`"` + mark + `"`)
			}
			data, err = json.Marshal(fields)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))

			err = refuseCompletedResume(context.Background(), &fakeHead{}, "b", "p", id)
			require.Error(t, err)
			var done *CompletedUploadError
			assert.False(t, errors.As(err, &done), "a refusal, not the upload found complete: %v", err)
			assert.NotErrorIs(t, err, ErrUploadCompleted)
			assert.Contains(t, err.Error(), "upload "+id+" is stored (s3://b/p/uploads/"+id+"/")
			assert.Contains(t, err.Error(), "the local resume state of upload "+id+" couldn't be marked completed: ")
			assert.NotContains(t, err.Error(), "delete ")
			if mark == "" {
				assert.ErrorIs(t, err, floor.ErrBelow)
			} else {
				assert.ErrorIs(t, err, floor.ErrNewer)
				assert.Contains(t, err.Error(), "upgrade cargoship to read it; its file, "+path+", is kept as it is")
			}
			after, err := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			assert.Equal(t, string(data), string(after), "the state is as it was")
		})
	}
}

// TestDeleteLocalState_RemovesTheParentSnapshotWithTheState pins #3166
// review round 5: a state and the parent snapshot beside it are one, judged
// by the state file's floor. A completed upload removes its state with the
// snapshot beside it, one a later release saved included, as before the
// floor, and says nothing of it: round 4 kept the two, warned that the
// state couldn't be deleted, and marked it completed.
func TestDeleteLocalState_RemovesTheParentSnapshotWithTheState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	id := fmt.Sprintf("completed-snapshot-%x", time.Now().UnixNano())
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(), Bucket: "b",
		Prefix: "p"}))
	require.NoError(t, resume.SaveParentSnapshot(id, &resume.ParentSnapshot{UploadID: "parent",
		Objects: map[string]string{"k": "e"}}))
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	state := filepath.Join(dir, id+resume.StateFileExtension)
	snap := filepath.Join(dir, id+resume.ParentSnapshotExtension)
	data, err := os.ReadFile(snap) // #nosec G304 -- the test's own file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	fields[floor.Key] = json.RawMessage(`"v0.59"`)
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(snap, data, 0o600))

	p := &Pipeline{config: &PipelineConfig{UploadID: id, ResumeUploadID: id}}
	warned := captureStderr(t, p.deleteLocalState)
	assert.Empty(t, warned, "nothing is warned of")
	assert.NoFileExists(t, state, "the completed upload's state is removed")
	assert.NoFileExists(t, snap, "with the snapshot beside it")
}
