// Package floortest holds the test helpers of the format floor (#3166).
package floortest

import (
	"strings"
	"testing"
)

// AssertEachWayOnOnce fails t unless out states each of ways exactly once
// (#3166 review round 8, rule F): each message states each distinct way on
// from a format floor refusal once, however many of its items give it.
func AssertEachWayOnOnce(t testing.TB, out string, ways ...string) {
	t.Helper()
	for _, way := range ways {
		if n := strings.Count(out, way); n != 1 {
			t.Errorf("the way on %q is stated %d times, not once, in:\n%s", way, n, out)
		}
	}
}
