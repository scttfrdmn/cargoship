package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestDashboard_TheUploadsViewPrintsAnIDFromAFileNameSafely pins #3166
// review round 8, item 5: the Uploads view's line of the resume states a
// release before v0.58.0 saved names their upload IDs, which ListStates
// takes from the states' file names, and printed them as they were, so a
// file name with an escape sequence in it wrote that to the terminal. The
// line goes through termsafe, as the view's other lines do.
func TestDashboard_TheUploadsViewPrintsAnIDFromAFileNameSafely(t *testing.T) {
	d := NewDashboard(context.Background(), nil, fakeInventory{}, fakeAnalyzer{}, fakeFleet{}, "s3://b/p",
		DashboardUploads, time.Second, nil)
	d.Update(dataMsg{unreadable: countSkipped([]resume.SkippedState{
		{UploadID: "u1\x1b]0;owned\x07\x1b[2J", Err: floor.Refusal("the state")},
	})})
	out := d.View()
	if !strings.Contains(out, "written by a release before v0.58.0 (upload u1") {
		t.Fatalf("the Uploads view doesn't name the state:\n%s", out)
	}
	for _, raw := range []string{"\x1b]0;", "\x07", "\x1b[2J"} {
		if strings.Contains(out, raw) {
			t.Errorf("the Uploads view prints %q from a file name as it is:\n%q", raw, out)
		}
	}
}
