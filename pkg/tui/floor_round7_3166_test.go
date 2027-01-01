package tui

import (
	"fmt"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSkippedStates_TheFloorsLineGivesTheWayOn pins #3166 review round 7,
// rule E, for the Uploads view: its line of the resume states a release
// before v0.58.0 saved said only to see `cargoship resume list`, another
// command, for the way on. It gives it now, `cargoship resume clean <id>`,
// with the states' upload IDs, the first three of them, and counts the
// rest, which `resume list` names.
func TestSkippedStates_TheFloorsLineGivesTheWayOn(t *testing.T) {
	below := func(n int) []resume.SkippedState {
		var s []resume.SkippedState
		for i := range n {
			s = append(s, resume.SkippedState{UploadID: fmt.Sprintf("u%d", i+1), Err: floor.Refusal("the state")})
		}
		return s
	}
	for _, tc := range []struct {
		n    int
		want string
	}{
		{1, "1 resume state written by a release before v0.58.0 (upload u1); `cargoship resume clean <id>` removes it"},
		{3, "3 resume states written by a release before v0.58.0 (uploads u1, u2, u3); `cargoship resume clean <id>` " +
			"removes each"},
		{5, "5 resume states written by a release before v0.58.0 (uploads u1, u2, u3 and 2 more, which `cargoship " +
			"resume list` names); `cargoship resume clean <id>` removes each"},
	} {
		lines := countSkipped(below(tc.n)).lines()
		if len(lines) != 1 || lines[0] != tc.want {
			t.Errorf("%d states: lines = %q, want %q", tc.n, lines, tc.want)
		}
	}
}
