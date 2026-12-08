package resume

import (
	"errors"
	"testing"
	"time"
)

// TestMarkRefused pins #2055's mark: it records the version whose change
// refused the upload, keeps the rest of the state, and wraps
// ErrStateNotFound for an upload with no state, which a cycle that saved
// none leaves.
func TestMarkRefused(t *testing.T) {
	const id = "mark-refused-2055"
	if err := SaveState(&UploadState{UploadID: id, StartTime: time.Now(), Bucket: "b", Prefix: "p", TotalFiles: 3,
		Settings: &UploadSettings{Cycle: CycleGhostship, PreviousUploadID: "parent-2055"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = DeleteState(id) })
	if err := MarkRefused(id, "parent-2055"); err != nil {
		t.Fatalf("MarkRefused: %v", err)
	}
	st, err := LoadState(id)
	if err != nil {
		t.Fatal(err)
	}
	if st.RefusedParent != "parent-2055" {
		t.Errorf("RefusedParent = %q, want parent-2055", st.RefusedParent)
	}
	if st.Bucket != "b" || st.TotalFiles != 3 || st.Settings == nil || st.Settings.Cycle != CycleGhostship || st.IsComplete() {
		t.Errorf("the rest of the state changed: %+v", st)
	}
	if err := MarkRefused("no-such-state-2055", "parent-2055"); !errors.Is(err, ErrStateNotFound) {
		t.Errorf("MarkRefused of a missing state = %v, want ErrStateNotFound", err)
	}
}
