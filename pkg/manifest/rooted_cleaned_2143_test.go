package manifest

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestObjectKeys_ARootedPrefixPathJoinCleans pins the readers' keys for
// #2143. A release before v0.44.0 recorded the prefix "/x//y" for
// s3://b//x//y and keyed a direct upload's files with path.Join, which kept
// the leading slash and collapsed the "//": v0.43.1 at
// "/x/y/uploads/<id>/<path>", and a v0.44.0–v0.51.1 resume of its state at
// "/x/y/uploads/<id>/files/<path>". It recorded each key as it stored it.
// The readers took such a key for a file a direct upload before #2052
// stored under x/y (cleanedFileKey) and dropped the slash, so restore,
// verify and info got NoSuchKey. A manifest held rooted reads it as stored
// now, with the spelling without the slash as its alternate, and the H1
// binding of #2088 holds for it: it is in the uploads/ tree of the upload
// such a release stored for s3://b//x/y. A moved manifest, and a copy read
// from another prefix, read their keys as before.
func TestObjectKeys_ARootedPrefixPathJoinCleans(t *testing.T) {
	for _, tc := range []struct {
		name, recorded, read, path, s3Key, want string
		alts                                    []string
		moved, cleaned, own                     bool
	}{
		{name: "v0.43.1", recorded: "/x//y", read: "x//y", s3Key: "/x/y/uploads/u/a.txt",
			want: "/x/y/uploads/u/a.txt", alts: []string{"x/y/uploads/u/a.txt"}, cleaned: true},
		{name: "a v0.44.0–v0.51.1 resume of its state", recorded: "/x//y", read: "x//y", s3Key: "/x/y/uploads/u/files/a.txt",
			want: "/x/y/uploads/u/files/a.txt", alts: []string{"x/y/uploads/u/files/a.txt"}, cleaned: true},
		{name: "read by its slashed URL", recorded: "/x//y", read: "/x//y", s3Key: "/x/y/uploads/u/files/a.txt",
			want: "/x/y/uploads/u/files/a.txt", alts: []string{"x/y/uploads/u/files/a.txt"}, cleaned: true},
		{name: "a nested path", recorded: "/x//y", read: "x//y", path: "/src/d/b.txt", s3Key: "/x/y/uploads/u/files/d/b.txt",
			want: "/x/y/uploads/u/files/d/b.txt", alts: []string{"x/y/uploads/u/files/d/b.txt"}, cleaned: true},
		{name: "a . segment", recorded: "/x/./y", read: "x/./y", s3Key: "/x/y/uploads/u/files/a.txt",
			want: "/x/y/uploads/u/files/a.txt", alts: []string{"x/y/uploads/u/files/a.txt"}, cleaned: true},
		{name: "a .. segment", recorded: "/x/../y", read: "x/../y", s3Key: "/y/uploads/u/files/a.txt",
			want: "/y/uploads/u/files/a.txt", alts: []string{"y/uploads/u/files/a.txt"}, cleaned: true},
		{name: "recorded without the slash", recorded: "/x//y", read: "x//y", s3Key: "x/y/uploads/u/files/a.txt",
			want: "x/y/uploads/u/files/a.txt", alts: []string{"/x/y/uploads/u/files/a.txt"}, cleaned: true},
		// #2798: a key at the name of an object an upload stores of its
		// own isn't read there (storedObjectShaped), as in another
		// upload's root; one named like a manifest but not one is, and is
		// such an object's to delete, prune and lifecycle.
		{name: "shaped like the root's own manifest", recorded: "/x//y", read: "x//y", path: "/src/manifest.json.gz",
			s3Key: "/x/y/uploads/u/manifest.json.gz", want: "x//y/x/y/uploads/u/manifest.json.gz",
			alts: []string{"x//y//x/y/uploads/u/manifest.json.gz", "/x//y/x/y/uploads/u/manifest.json.gz"}},
		{name: "named like a manifest", recorded: "/x//y", read: "x//y", path: "/src/manifest.yaml",
			s3Key: "/x/y/uploads/u/manifest.yaml", want: "/x/y/uploads/u/manifest.yaml",
			alts: []string{"x/y/uploads/u/manifest.yaml"}, cleaned: true, own: true},
		// As before.
		{name: "moved", recorded: "/x//y", read: "x//y", s3Key: "/x/y/uploads/u/files/a.txt", moved: true,
			want: "x/y/uploads/u/files/a.txt", cleaned: true},
		{name: "a copy read from z", recorded: "/x//y", read: "z", s3Key: "/x/y/uploads/u/files/a.txt",
			want: "z/uploads/u/files/a.txt", alts: []string{"z//uploads/u/files/a.txt"}},
		{name: "another upload's root", recorded: "/x//y", read: "x//y", s3Key: "/x/y/uploads/other/files/a.txt",
			want: "x//y/x/y/uploads/other/files/a.txt",
			alts: []string{"x//y//x/y/uploads/other/files/a.txt", "/x//y/x/y/uploads/other/files/a.txt"}},
		{name: "a rooted prefix path.Join leaves", recorded: "/x/y", read: "x/y", s3Key: "/x/y/uploads/u/files/a.txt",
			want: "/x/y/uploads/u/files/a.txt", alts: []string{"x/y/uploads/u/files/a.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.path
			if p == "" {
				p = "/src/a.txt"
			}
			m := &Manifest{Version: "2.2", UploadID: "u", Bucket: "b", Prefix: tc.recorded, SourcePath: "/src",
				Files: []FileEntry{{Path: p, S3Key: tc.s3Key}}, readUnrooted: tc.moved}
			k := NewObjectKeys(m, tc.read)
			key := k.Key(tc.s3Key)
			assert.Equal(t, tc.want, key)
			assert.Equal(t, tc.alts, k.Alternates(key))
			assert.Equal(t, tc.cleaned, k.InCleanedPrefix(key), "under #2088 review H1's binding")
			assert.Equal(t, tc.own, k.OwnObjectInCleanedPrefix(key))
		})
	}
}

// TestHeldRooted_TheRootPathJoinCleaned pins HeldRooted for #2143. A
// manifest that records "/x//y" was held rooted only while an object was
// under /x//y/uploads/<id>/. Such a release stored a direct upload's files
// under /x/y/uploads/<id>/, and a v0.44.0–v0.51.1 resume stored the
// manifest under x//y/uploads/<id>/, so nothing was there: it was taken for
// a moved manifest, and read under x//y. It is held rooted, and says where,
// while an object is under /x/y/uploads/<id>/, or that listing fails.
func TestHeldRooted_TheRootPathJoinCleaned(t *testing.T) {
	const file = "/x/y/uploads/u/files/a.txt"
	denied := errors.New("AccessDenied")
	for _, tc := range []struct {
		name, recorded string
		file           string // the file's key, when it isn't file
		objects        []string
		err            error
		root           string
		asked          []string
		key            string // where NewObjectKeys(m, "x//y") reads file afterwards
	}{
		{name: "the manifest under /x//y/", recorded: "/x//y", objects: []string{"/x//y/uploads/u/manifest.json.gz", file},
			root: "/x//y/uploads/u/", asked: []string{"/x//y/uploads/u/"}, key: file},
		{name: "the files under /x/y/ alone", recorded: "/x//y", objects: []string{"x//y/uploads/u/manifest.json.gz", file},
			root: "/x/y/uploads/u/", asked: []string{"/x//y/uploads/u/", "/x/y/uploads/u/"}, key: file},
		{name: "moved: nothing under either", recorded: "/x//y", objects: []string{"x//y/uploads/u/manifest.json.gz",
			"x/y/uploads/u/files/a.txt"}, asked: []string{"/x//y/uploads/u/", "/x/y/uploads/u/"}, key: "x/y/uploads/u/files/a.txt"},
		{name: "a prefix path.Join leaves", recorded: "/x/y", objects: []string{file}, root: "/x/y/uploads/u/",
			asked: []string{"/x/y/uploads/u/"}},
		// #2161 review: path.Join joined "/x/.." to the bucket root, so such
		// a release stored the files under /uploads/<id>/. Taken for a moved
		// manifest, a delete of a resume's said "Already gone" and exited 0.
		{name: "a prefix path.Join joins to the bucket root", recorded: "/x/..", file: "/uploads/u/files/a.txt",
			objects: []string{"x/../uploads/u/manifest.json.gz", "/uploads/u/files/a.txt"}, root: "/uploads/u/",
			asked: []string{"/x/../uploads/u/", "/uploads/u/"}},
		{name: "a prefix path.Join joins to the bucket root, moved", recorded: "/x/..", file: "/uploads/u/files/a.txt",
			objects: []string{"x/../uploads/u/manifest.json.gz", "uploads/u/files/a.txt"},
			asked:   []string{"/x/../uploads/u/", "/uploads/u/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := file
			if tc.file != "" {
				f = tc.file
			}
			m := &Manifest{Version: ManifestVersion, UploadID: "u", Bucket: "b", Prefix: tc.recorded, SourcePath: "/src",
				Files: []FileEntry{{Path: "/src/a.txt", S3Key: f}}}
			l := &rootedLister{objects: tc.objects, err: tc.err}
			read := NormalizePrefix(tc.recorded)
			root, err := HeldRootedAt(context.Background(), l, "b", read, m)
			require.NoError(t, err)
			assert.Equal(t, tc.root, root)
			assert.Equal(t, tc.asked, l.asked)
			if tc.key != "" {
				assert.Equal(t, tc.key, NewObjectKeys(m, read).Key(f))
			}
		})
	}

	t.Run("the listing of /x/y/ fails", func(t *testing.T) {
		m := &Manifest{Version: ManifestVersion, UploadID: "u", Bucket: "b", Prefix: "/x//y", SourcePath: "/src",
			Files: []FileEntry{{Path: "/src/a.txt", S3Key: file}}}
		l := &failingSecondLister{rootedLister: rootedLister{objects: []string{"x//y/uploads/u/manifest.json.gz"}}, err: denied}
		held, err := HeldRooted(context.Background(), l, "b", "x//y", m)
		assert.True(t, held, "the files may be there")
		require.ErrorIs(t, err, denied)
		assert.Contains(t, err.Error(), "s3://b//x/y/uploads/u/")
		assert.Equal(t, file, NewObjectKeys(m, "x//y").Key(file))
	})
}

// failingSecondLister is rootedLister, failing every listing after its
// first with err.
type failingSecondLister struct {
	rootedLister
	err error
}

func (l *failingSecondLister) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input,
	opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if len(l.asked) > 0 {
		l.asked = append(l.asked, aws.ToString(in.Prefix))
		return nil, l.err
	}
	return l.rootedLister.ListObjectsV2(ctx, in, opts...)
}

// TestUploadRootsOf_ARootedKey: StoredUploads.Holding checks a key with a
// leading slash in the roots a release before v0.44.0 stored a manifest in
// with that slash too (#2143): /x/y/uploads/<id>/, for an upload to
// s3://b//x/y, and /x/y//uploads/<id>/, for one to s3://b//x/y//, which
// recorded "/x/y/" (#2161 review).
func TestUploadRootsOf_ARootedKey(t *testing.T) {
	assert.Equal(t, []string{"x/y/uploads/u/", "x/y//uploads/u/", "/x/y/uploads/u/", "/x/y//uploads/u/"},
		UploadRootsOf("/x/y/uploads/u/files/a.txt"))
	assert.Equal(t, []string{"uploads/u/", "/uploads/u/"}, UploadRootsOf("/uploads/u/files/a.txt"), "at the bucket root")
	assert.Equal(t, []string{"x/y/uploads/u/", "x/y//uploads/u/"}, UploadRootsOf("x/y/uploads/u/files/a.txt"), "as before")
}

// TestRootedCleanedRoot: the root a release before v0.44.0 stored a direct
// upload's files in for a rooted prefix path.Join changes is that join's
// (#2143), the bucket root's /uploads/<id>/ for one it joins there (#2161
// review), and "" for any other prefix.
func TestRootedCleanedRoot(t *testing.T) {
	for _, tc := range []struct{ prefix, id, want string }{
		{"/x//y", "u", "/x/y/uploads/u/"},
		{"/x/./y", "u", "/x/y/uploads/u/"},
		{"/x/../y", "u", "/y/uploads/u/"},
		{"/x/..", "u", "/uploads/u/"},
		{"/x/../..", "u", "/uploads/u/"},
		{"/x/y", "u", ""},                  // path.Join leaves it
		{"x//y", "u", ""},                  // not rooted
		{"/x//y/", "u", "/x/y/uploads/u/"}, // #2545: its manifest under /x//y//uploads/u/
		{"/x/", "u", "/x/uploads/u/"},      // #2545: its manifest under /x//uploads/u/
		{"/x//y//", "u", ""},               // not rooted: IsRootedPrefix
		{"/x//y", "a/b", ""},
		{"/x//y", "..", ""},
	} {
		assert.Equal(t, tc.want, RootedCleanedRoot(tc.prefix, tc.id), "%q %q", tc.prefix, tc.id)
	}
}
