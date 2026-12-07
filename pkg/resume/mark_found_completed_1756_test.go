package resume

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMarkFoundCompleted pins #1756: a resume refused because the upload's
// final manifest is stored marks the state the killed run left completed, so
// `resume clean --completed` removes it, and says so. With no state on this
// machine it says nothing, and one it can't mark is named, to delete by hand.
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
	}{
		{
			name: "a kept state",
			id:   "mark-found-0",
			setup: func(t *testing.T, id string) {
				require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), TotalFiles: 2}))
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
				"doesn't remove it: delete " + filepath.Join(dir, "mark-found-2"+StateFileExtension)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.id
			t.Cleanup(func() { _ = DeleteState(id) })
			tc.setup(t, id)

			note := MarkFoundCompleted(id)
			if len(tc.want) == 0 {
				assert.Empty(t, note)
			}
			for _, w := range tc.want {
				assert.Contains(t, note, w)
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
