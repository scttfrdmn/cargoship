package floortest

import (
	"fmt"
	"testing"
)

// recorder is a testing.TB that records what AssertEachWayOnOnce reports.
type recorder struct {
	testing.TB
	errs []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// TestAssertEachWayOnOnce pins the helper: each way is to be stated once,
// not left out, and not stated twice.
func TestAssertEachWayOnOnce(t *testing.T) {
	for _, tc := range []struct {
		out  string
		ways []string
		errs int
	}{
		{"a; upgrade; b; move", []string{"upgrade", "move"}, 0},
		{"a; b", []string{"upgrade"}, 1},
		{"upgrade; upgrade; move; move", []string{"upgrade", "move"}, 2},
		{"anything", nil, 0},
	} {
		r := &recorder{}
		AssertEachWayOnOnce(r, tc.out, tc.ways...)
		if len(r.errs) != tc.errs {
			t.Errorf("AssertEachWayOnOnce(%q, %q) reported %q, want %d errors", tc.out, tc.ways, r.errs, tc.errs)
		}
	}
}
