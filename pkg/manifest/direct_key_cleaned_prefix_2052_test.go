package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestObjectKeys_ADirectFileStoredBeforeTheFix pins #2052's readers. Before
// #2052 the direct uploader path.Join-ed the prefix into each file's key, so
// under a prefix such as x//y, which the upload's chunks and manifests keep,
// it stored and recorded x/y/uploads/<id>/files/<path>. The readers took the
// key for one relative to the prefix and read x//y/x/y/uploads/…, which was
// never written: such an upload could not be restored, verified, deleted or
// pruned. A key under the prefix as path.Join cleaned it, in its uploads/
// tree, is the object's key now. Anything else is scoped under the prefix as
// before.
func TestObjectKeys_ADirectFileStoredBeforeTheFix(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, key, want string
	}{
		{"x//y", "x//y", "x/y/uploads/u/files/a.txt", "x/y/uploads/u/files/a.txt"},
		{"x///y", "x///y", "x/y/uploads/u/files/a.txt", "x/y/uploads/u/files/a.txt"},
		{"a ./ segment", "x/./y", "x/y/uploads/u/files/a.txt", "x/y/uploads/u/files/a.txt"},
		{"a ../ segment", "x/../y", "y/uploads/u/files/a.txt", "y/uploads/u/files/a.txt"},
		{"v0.31.0 and before, under uploads/<id>/", "x//y", "x/y/uploads/u/a.txt", "x/y/uploads/u/a.txt"},
		{"a legacy state's slashes", "/x//y/", "x/y/uploads/u/files/a.txt", "x/y/uploads/u/files/a.txt"},
		// As before.
		{"since the fix", "x//y", "x//y/uploads/u/files/a.txt", "x//y/uploads/u/files/a.txt"},
		{"a relative chunk key", "x//y", "uploads/u/shard-0/chunk-0.tar.zst", "x//y/uploads/u/shard-0/chunk-0.tar.zst"},
		{"a normalized prefix", "x/y", "x/y/uploads/u/files/a.txt", "x/y/uploads/u/files/a.txt"},
		{"outside the cleaned prefix's uploads/", "x//y", "x/y/a.txt", "x//y/x/y/a.txt"},
		{"a prefix that cleans to the bucket root", "x/..", "uploads/u/files/a.txt", "x/../uploads/u/files/a.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveObjectKey(tc.prefix, "b", tc.key)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, got, ResolveObjectKey(tc.prefix, "b", got), "idempotent")
			for _, version := range []string{"2.1", "2.3"} { // full keys, and since v0.31.0
				m := &Manifest{Version: version, Prefix: tc.prefix, Bucket: "b",
					Files: []FileEntry{{Path: "a.txt", S3Key: tc.key}}}
				assert.Equal(t, tc.want, NewObjectKeys(m, tc.prefix).Key(tc.key), "format %s", version)
			}
		})
	}
}

// TestResolveObjectKeyAt_ADirectFileStoredBeforeTheFix: read from another
// prefix, such a key is re-rooted there, as a key under the prefix as written
// is (#1032).
func TestResolveObjectKeyAt_ADirectFileStoredBeforeTheFix(t *testing.T) {
	assert.Equal(t, "z/uploads/u/files/a.txt", ResolveObjectKeyAt("x//y", "z", "b", "x/y/uploads/u/files/a.txt"))
	assert.Equal(t, "z/uploads/u/files/a.txt", ResolveObjectKeyAt("x//y", "z", "b", "x//y/uploads/u/files/a.txt"))
	assert.Equal(t, "z/uploads/u/files/a.txt", ResolveObjectKeyAt("x/y", "z", "b", "x/y/uploads/u/files/a.txt"))
}
