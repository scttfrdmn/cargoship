package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCleanedCopyKey pins where #2126 looks for the copy of a direct file
// that a resume kept: the file's path in the upload's files/ root under the
// prefix as path.Join cleaned it, for a key in the upload's files/ root as
// typed with plain segments only, under a prefix with another cleaned form
// that isn't the bucket root. A copy in an upload root below the upload's own
// there is nested (#2125 review B1′).
func TestCleanedCopyKey(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, key string
		want              string // "" = no copy
		nested            bool
	}{
		{name: "an inner //", prefix: "x//j", key: "x//j/uploads/U/files/a.txt", want: "x/j/uploads/U/files/a.txt"},
		{name: "a . segment", prefix: "x/./j", key: "x/./j/uploads/U/files/d/a.txt", want: "x/j/uploads/U/files/d/a.txt"},
		{name: "a .. segment", prefix: "x/../j", key: "x/../j/uploads/U/files/a.txt", want: "j/uploads/U/files/a.txt"},
		{name: "a trailing slash typed", prefix: "x//j/", key: "x//j/uploads/U/files/a.txt", want: "x/j/uploads/U/files/a.txt"},
		{name: "under a source directory named uploads", prefix: "x//j", key: "x//j/uploads/U/files/wp/uploads/2024/c.txt",
			want: "x/j/uploads/U/files/wp/uploads/2024/c.txt", nested: true},
		{name: "a prefix path.Join keeps", prefix: "x/j", key: "x/j/uploads/U/files/a.txt"},
		{name: "a prefix that cleans to the bucket root", prefix: "x/..", key: "x/../uploads/U/files/a.txt"},
		{name: "a chunk", prefix: "x//j", key: "x//j/uploads/U/shard-0/chunk-0.tar.zst"},
		{name: "a manifest", prefix: "x//j", key: "x//j/uploads/U/manifest.json.gz"},
		{name: "a file before v0.44.0, with no files/", prefix: "x//j", key: "x//j/uploads/U/a.txt"},
		{name: "a key under the prefix cleaned", prefix: "x//j", key: "x/j/uploads/U/files/a.txt"},
		{name: "a .. below the root", prefix: "x//j", key: "x//j/uploads/U/files/../../V/files/a.txt"},
		{name: "an empty segment below the root", prefix: "x//j", key: "x//j/uploads/U/files//a.txt"},
		{name: "a . below the root", prefix: "x//j", key: "x//j/uploads/U/files/./a.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, nested, ok := CleanedCopyKey(tc.prefix, tc.key)
			assert.Equal(t, tc.want != "", ok)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.nested, nested)
		})
	}
}
