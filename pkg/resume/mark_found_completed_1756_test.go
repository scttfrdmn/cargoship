package resume

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMarkFoundCompleted pins #1756: a resume that finds the upload's final
// manifest stored marks the state the killed run left completed, so `resume
// clean --completed` removes it, and says so. With no state on this machine it
// says nothing, and one it can't mark is an error that names it and its parent
// snapshot (#1786 review round 2), to delete by hand.
func TestMarkFoundCompleted(t *testing.T) {
	dir, err := GetStateDir()
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		id      string
		setup   func(t *testing.T, id string)
		want    []string
		marked  bool
		noState bool
		failed  bool
	}{
		{
			name: "a kept state",
			id:   "mark-found-0",
			setup: func(t *testing.T, id string) {
				require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), TotalFiles: 2,
					Settings: &UploadSettings{}}))
			},
			want:   []string{"marked completed now", "`cargoship resume clean --completed` removes it"},
			marked: true,
		},
		{
			name:    "no state",
			id:      "mark-found-1",
			setup:   func(*testing.T, string) {},
			noState: true,
		},
		{
			name: "an unreadable state",
			id:   "mark-found-2",
			setup: func(t *testing.T, id string) {
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, id+StateFileExtension), []byte("{not json"), 0o600))
			},
			want: []string{"couldn't be marked completed", "may be corrupted",
				"doesn't remove it: delete " + filepath.Join(dir, "mark-found-2"+StateFileExtension) + ", and " +
					filepath.Join(dir, "mark-found-2"+ParentSnapshotExtension) + " if it is there"},
			failed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.id
			t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
			tc.setup(t, id)

			note, err := MarkFoundCompleted(id)
			said := note
			if tc.failed {
				require.Error(t, err, "a state that can't be marked is an error, for a warning")
				assert.Empty(t, note)
				said = err.Error()
			} else {
				require.NoError(t, err)
			}
			if len(tc.want) == 0 {
				assert.Empty(t, said)
			}
			for _, w := range tc.want {
				assert.Contains(t, said, w)
			}
			if tc.noState {
				assert.False(t, StateExists(id), "no state is made")
				return
			}
			st, err := LoadState(id)
			if !tc.marked {
				require.Error(t, err, "the unreadable state is left as it was")
				return
			}
			require.NoError(t, err)
			assert.True(t, st.IsComplete(), "the state is marked completed")
		})
	}
}
