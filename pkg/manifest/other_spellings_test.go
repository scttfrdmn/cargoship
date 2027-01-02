package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestOtherSpellings pins the other spellings of a prefix (#2381, moved
// from pkg/pipeline by #3168 for the destroyers' look, D2): the prefix as
// path.Join cleans it, that path with a "./" before it or a "/." after it,
// and that path with one "//" or "/./" between two segments, but for the one
// typed (review: only the cleaned one, for a prefix typed unclean; round 2:
// none before or after it, so a prefix of one segment, and the bucket root,
// had none).
func TestOtherSpellings(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{"", []string{"."}},
		{".", []string{""}},
		{"y", []string{"./y", "y/."}},
		{"y/.", []string{"y", "./y"}},
		{"./y", []string{"y", "y/."}},
		{"x/y", []string{"./x/y", "x/y/.", "x//y", "x/./y"}},
		{"/x/y/", []string{"./x/y", "x/y/.", "x//y", "x/./y"}},
		{"a/b/c", []string{"./a/b/c", "a/b/c/.", "a//b/c", "a/./b/c", "a/b//c", "a/b/./c"}},
		{"x//y", []string{"x/y", "./x/y", "x/y/.", "x/./y"}},
		{"x/./y", []string{"x/y", "./x/y", "x/y/.", "x//y"}},
		{"x/y/.", []string{"x/y", "./x/y", "x//y", "x/./y"}},
		{"top//y/", []string{"top/y", "./top/y", "top/y/.", "top/./y"}},
		{"a//b//c", []string{"a/b/c", "./a/b/c", "a/b/c/.", "a//b/c", "a/./b/c", "a/b//c", "a/b/./c"}},
		{"x/..", []string{"", "."}}, // the bucket root, by a detour
		{"x/../..", nil},
	} {
		assert.Equal(t, tc.want, OtherSpellings(tc.prefix), tc.prefix)
	}
}
