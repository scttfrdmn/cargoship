package resume

import (
	"testing"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys/jsonkeystest"
)

// TestRequiredSets_ArePinnedToTheirSchema pins #3170 review, finding 2: the
// keys every state and snapshot records change only with a step of
// StateSchema or SnapshotSchema. LoadState refuses a state without one of
// them, and its way on, resume clean, throws away the upload's progress, so
// a field a later release adds without omitempty would do that to every
// state an earlier release saved.
func TestRequiredSets_ArePinnedToTheirSchema(t *testing.T) {
	t.Run("state", func(t *testing.T) {
		jsonkeystest.RequiredSetPinned(t, &UploadState{}, "resume.StateSchema", StateSchema,
			"testdata/required/upload_state.golden")
	})
	t.Run("snapshot", func(t *testing.T) {
		jsonkeystest.RequiredSetPinned(t, &ParentSnapshot{}, "resume.SnapshotSchema", SnapshotSchema,
			"testdata/required/parent_snapshot.golden")
	})
}
