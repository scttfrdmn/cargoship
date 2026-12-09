package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestIsRootedPrefix pins which prefixes a release before v0.44.0 recorded
// for s3://b//p and stored under (#2132): "/p", with one slash before it and
// none after. It trimmed one trailing slash, so "s3://b//" left the bucket
// root, and "s3://b//p//" left "/p/", whose keys are "/p//uploads/…".
func TestIsRootedPrefix(t *testing.T) {
	for prefix, want := range map[string]bool{
		"/x": true, "/x/y": true, "/x//y": true,
		"": false, "/": false, "//": false, "x": false, "x/": false, "/x/": false, "//x": false, "x//y": false,
	} {
		assert.Equal(t, want, IsRootedPrefix(prefix), "%q", prefix)
	}
	assert.Equal(t, "/x/uploads/", rootedUploadsPrefix("x"))
	assert.Equal(t, "/x/uploads/", rootedUploadsPrefix("/x"))
	assert.Equal(t, "/x/y/uploads/", rootedUploadsPrefix("x/y/"))
	assert.Equal(t, "", rootedUploadsPrefix(""), "no release stored a bucket root that way")
	assert.Equal(t, "", rootedUploadsPrefix("/"))
}

// TestObjectKeys_ARootedPrefix pins the readers' keys for #2132. A release
// before v0.44.0 recorded the prefix "/x" for s3://b//x and stored each object
// where it joined that prefix: a chunk at "/x/" + the relative key it records,
// a direct file at the full key it records, "/x/uploads/<id>/<path>".
// ResolveObjectKey drops the leading slash, so the readers named "x/…", which
// was never written. A rooted manifest read from x is read as stored, and the
// other spelling of each key is its alternate. Read from elsewhere, a copy, it
// is re-rooted as any other manifest is.
func TestObjectKeys_ARootedPrefix(t *testing.T) {
	const chunk = "uploads/u/shard-0/chunk-0.tar.zst"
	const rebalanced = "uploads/u/shard-1/chunk-rebalance-3.tar.zst"
	for _, tc := range []struct {
		name, recorded, read, s3Key, want string
		alts                              []string
		direct                            bool
	}{
		{name: "a chunk", recorded: "/x", read: "x", s3Key: chunk, want: "/x/" + chunk, alts: []string{"x/" + chunk}},
		{name: "a chunk, read as typed", recorded: "/x", read: "/x", s3Key: chunk, want: "/x/" + chunk, alts: []string{"x/" + chunk}},
		{name: "a chunk under a nested prefix", recorded: "/x/y", read: "x/y", s3Key: chunk, want: "/x/y/" + chunk,
			alts: []string{"x/y/" + chunk}},
		{name: "a chunk balance made, which has no prior key", recorded: "/x", read: "x", s3Key: rebalanced,
			want: "/x/" + rebalanced, alts: []string{"x/" + rebalanced}},
		{name: "a direct file", recorded: "/x", read: "x", s3Key: "/x/uploads/u/a.txt", want: "/x/uploads/u/a.txt",
			alts: []string{"x/uploads/u/a.txt"}, direct: true},
		{name: "a direct file a release since v0.44.0 stored", recorded: "/x", read: "x", s3Key: "x/uploads/u/files/a.txt",
			want: "x/uploads/u/files/a.txt", alts: []string{"x//uploads/u/files/a.txt", "/x/uploads/u/files/a.txt"}, direct: true},
		{name: "a chunk read where it was copied", recorded: "/x", read: "y", s3Key: chunk, want: "y/" + chunk,
			alts: []string{"y//" + chunk}},
		{name: "a direct file read where it was copied", recorded: "/x", read: "y", s3Key: "/x/uploads/u/a.txt",
			want: "y/uploads/u/a.txt", alts: []string{"y//uploads/u/a.txt"}, direct: true},
		// As before: no other prefix is rooted.
		{name: "a normalized prefix", recorded: "x", read: "x", s3Key: chunk, want: "x/" + chunk, alts: []string{"x//" + chunk}},
		{name: "a prefix with a trailing slash", recorded: "/x/", read: "x", s3Key: chunk, want: "x/" + chunk,
			alts: []string{"x//" + chunk}},
		{name: "a bucket root", recorded: "/", read: "", s3Key: chunk, want: chunk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manifest{Version: "2.2", UploadID: "u", Bucket: "b", Prefix: tc.recorded, SourcePath: "/src"}
			if tc.direct {
				m.Files = []FileEntry{{Path: "/src/a.txt", S3Key: tc.s3Key}}
			} else {
				m.TotalChunks, m.Chunks = 1, []ChunkEntry{{ID: 0, S3Key: tc.s3Key}}
				m.Files = []FileEntry{{Path: "/src/a.txt", S3Key: tc.s3Key}}
			}
			k := NewObjectKeys(m, tc.read)
			key := k.Key(tc.s3Key)
			assert.Equal(t, tc.want, key)
			assert.Equal(t, tc.alts, k.Alternates(key))
			_, prior := k.PriorObjectKey(key)
			assert.False(t, prior, "no key here is where the resolution before #1637 named it")
			assert.False(t, k.InCleanedPrefix(key))
		})
	}
}

// TestUploadOf_ARootedRoot: the read chain finds the upload whose root holds
// a rooted key (#2132), so a rooted chain's versions name their own data.
func TestUploadOf_ARootedRoot(t *testing.T) {
	for _, tc := range []struct {
		prefix, key, id string
	}{
		{"x", "x/uploads/u/shard-0/chunk-0.tar.zst", "u"},
		{"x", "x//uploads/u/shard-0/chunk-0.tar.zst", "u"},
		{"x", "/x/uploads/u/shard-0/chunk-0.tar.zst", "u"},
		{"x", "/y/uploads/u/shard-0/chunk-0.tar.zst", ""},
		{"", "uploads/u/a.txt", "u"},
		{"", "/uploads/u/a.txt", "u"},
	} {
		id, ok := uploadOf(tc.prefix, tc.key)
		assert.Equal(t, tc.id, id, "%q under %q", tc.key, tc.prefix)
		assert.Equal(t, tc.id != "", ok)
	}
}
