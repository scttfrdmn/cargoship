package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCleanedFilesRoot: the root a direct upload before #2052 stored its
// files in under the prefix path.Join cleaned (#2095), and none for a prefix
// path.Join keeps, or cleans to the bucket root, or an upload ID that isn't
// one key segment.
func TestCleanedFilesRoot(t *testing.T) {
	for _, tc := range []struct{ prefix, id, want string }{
		{"x//y", "u", "x/y/uploads/u/files/"},
		{"x///y/", "u", "x/y/uploads/u/files/"},
		{"x/./y", "u", "x/y/uploads/u/files/"},
		{"x/../y", "u", "y/uploads/u/files/"},
		{"/x//y", "u", "x/y/uploads/u/files/"},
		{"x/y", "u", ""},
		{"x/y/", "u", ""},
		{"", "u", ""},
		{".", "u", ""},
		{"x/..", "u", ""},
		{"x//y", "", ""},
		{"x//y", "..", ""},
		{"x//y", "a/b", ""},
	} {
		assert.Equal(t, tc.want, CleanedFilesRoot(tc.prefix, tc.id), "prefix %q, upload %q", tc.prefix, tc.id)
	}
}
