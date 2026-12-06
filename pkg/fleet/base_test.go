package fleet

import (
	"strings"
	"testing"
)

// TestCleanBase pins #1611. The fleet's prefixes are built with path.Join,
// which resolves "." and "..", so a base such as "." or "a/.." passed every
// check made on the raw string and then named the bucket root: scuttle
// --purge-data deleted the bucket-root writers/<id>/ the #920 guard exists to
// protect. A base with a dot segment is refused, and the rest come back as
// the prefixes built from them use them.
func TestCleanBase(t *testing.T) {
	for _, tc := range []struct {
		base, want string
		refused    bool
	}{
		{base: "", want: ""},
		{base: "nas", want: "nas"},
		{base: "fleets/a", want: "fleets/a"},
		{base: "a//b", want: "a/b"},
		{base: ".", refused: true},
		{base: "..", refused: true},
		{base: "a/..", refused: true},
		{base: "a/../b", refused: true},
		{base: "./a", refused: true},
		{base: "a/./b", refused: true},
		{base: "../a", refused: true},
		{base: "a/b/..", refused: true},
		{base: "a.b/..c/c..", want: "a.b/..c/c.."},
	} {
		got, err := CleanBase(tc.base)
		if tc.refused {
			if err == nil {
				t.Errorf("CleanBase(%q) = %q, want a refusal", tc.base, got)
			} else if !strings.Contains(err.Error(), "#1611") {
				t.Errorf("CleanBase(%q): error does not explain the dot segment: %v", tc.base, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("CleanBase(%q) = %q, %v; want %q", tc.base, got, err, tc.want)
		}
	}
}
