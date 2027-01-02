package resume

import (
	"errors"
	"io"
	"testing"
	"time"
)

// TestMarkRefused pins #2055's mark: it records the version whose check
// refused the upload, and, since #2060 review round 1, what the check found
// of it and why it couldn't run, when it couldn't. It keeps the rest of the
// state, and wraps ErrStateNotFound for an upload with no state, which a
// cycle that saved none leaves.
func TestMarkRefused(t *testing.T) {
	for _, tc := range []struct{ name, what, checkErr string }{
		{"a change", "was rewritten (as a dataset prune compacts a version)", ""},
		{"a check that couldn't run", "couldn't be checked", "StatusCode: 503, SlowDown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "mark-refused-2055"
			if err := SaveState(&UploadState{UploadID: id, StartTime: time.Now(), Bucket: "b", Prefix: "p", TotalFiles: 3,
				Settings: &UploadSettings{Cycle: CycleGhostship, PreviousUploadID: "parent-2055",
					TrackDeletes: new(true)}}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
			if err := MarkRefused(id, "parent-2055", tc.what, tc.checkErr); err != nil {
				t.Fatalf("MarkRefused: %v", err)
			}
			st, err := LoadState(id)
			if err != nil {
				t.Fatal(err)
			}
			if st.RefusedParent != "parent-2055" || st.RefusedWhat != tc.what || st.RefusedErr != tc.checkErr {
				t.Errorf("refused = %q, %q, %q; want parent-2055, %q, %q", st.RefusedParent, st.RefusedWhat,
					st.RefusedErr, tc.what, tc.checkErr)
			}
			if st.Bucket != "b" || st.TotalFiles != 3 || st.Settings == nil || st.Settings.Cycle != CycleGhostship ||
				st.IsComplete() {
				t.Errorf("the rest of the state changed: %+v", st)
			}
		})
	}
	if err := MarkRefused("no-such-state-2055", "parent-2055", "was deleted", ""); !errors.Is(err, ErrStateNotFound) {
		t.Errorf("MarkRefused of a missing state = %v, want ErrStateNotFound", err)
	}
}

// TestShouldPromptForResume_NotForARefusedState pins #2060 review round 2. A
// state marked refused is refused by every resume before it writes anything,
// so `upload`'s prompt offered one only to resume it into the refusal, on
// Enter. It isn't offered, as recent and as far along as it is.
func TestShouldPromptForResume_NotForARefusedState(t *testing.T) {
	st := &UploadState{UploadID: "prompt-2060", StartTime: time.Now().Add(-time.Hour), TotalFiles: 100,
		CompletedFiles: 50, TotalBytes: 1 << 20, CompletedBytes: 1 << 19, Settings: &UploadSettings{}}
	if !ShouldPromptForResume(st) {
		t.Fatal("the unmarked state isn't offered; the pin would prove nothing")
	}
	st.RefusedParent, st.RefusedWhat = "parent-2060", "was rewritten (as a dataset prune compacts a version)"
	if ShouldPromptForResume(st) {
		t.Error("a state marked refused is offered for resume")
	}
}
