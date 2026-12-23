package manifest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cleanedEntry is a direct upload u of /src under prefix, version 2.3, whose
// one file, at path, records key.
func cleanedEntry(prefix, path, key string) *Manifest {
	return &Manifest{Version: "2.3", UploadID: "u", Prefix: prefix, Bucket: "b", SourcePath: "/src",
		Files: []FileEntry{{Path: path, S3Key: key}}}
}

// TestObjectKeys_ADirectFileStoredBeforeTheFix pins #2052's readers. Before
// #2052 the direct uploader path.Join-ed the prefix into each file's key, so
// under a prefix such as x//y, which the upload's chunks and manifests keep,
// it stored and recorded x/y/uploads/<id>/files/<path>. The readers took the
// key for one relative to the prefix and read x//y/x/y/uploads/…, which was
// never written: such an upload could not be restored, verified, deleted or
// pruned. Such a key is the object's key now, for the entry whose own upload
// stored it there.
//
// #2088 review, H1: and for nothing else. The first fix took every key under
// the cleaned prefix's uploads/ tree as scoped, which holds every upload of
// the dataset at x/y, so a manifest planted at x//y named, and delete removed,
// that dataset's chunks, files and manifests; with "..", a parent's or a
// sibling's. A key that isn't the entry's own, under its manifest's upload
// ID, is scoped under the prefix as typed, as before (crafted rows).
// ResolveObjectKey, which sees no entry, scopes every one of them.
func TestObjectKeys_ADirectFileStoredBeforeTheFix(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, path, key, want string
		m                             func(*Manifest)
	}{
		{name: "x//y", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/files/a.txt", want: "x/y/uploads/u/files/a.txt"},
		{name: "x///y", prefix: "x///y", path: "/src/a.txt", key: "x/y/uploads/u/files/a.txt", want: "x/y/uploads/u/files/a.txt"},
		{name: "a ./ segment", prefix: "x/./y", path: "/src/a.txt", key: "x/y/uploads/u/files/a.txt", want: "x/y/uploads/u/files/a.txt"},
		{name: "a ../ segment", prefix: "x/../y", path: "/src/a.txt", key: "y/uploads/u/files/a.txt", want: "y/uploads/u/files/a.txt"},
		{name: "v0.31.0 to v0.43.x, under uploads/<id>/", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/a.txt",
			want: "x/y/uploads/u/a.txt", m: func(m *Manifest) { m.Version = "2.2" }},
		// #2798: a release of format 2.3 stored no file there.
		{name: "that layout at format 2.3", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/a.txt",
			want: "x//y/x/y/uploads/u/a.txt"},
		// #2545: "/x//y/" is rooted, as "/x//y" is (#2143), so the key is
		// read as path.Join stored it, and its other spelling, the one
		// without the slash, is its alternate (rootedTwin).
		{name: "a legacy state's slashes", prefix: "/x//y/", path: "/src/a.txt", key: "/x/y/uploads/u/files/a.txt",
			want: "/x/y/uploads/u/files/a.txt"},
		{name: "in a directory", prefix: "x//y", path: "/src/d/b.txt", key: "x/y/uploads/u/files/d/b.txt",
			want: "x/y/uploads/u/files/d/b.txt"},
		{name: "outside the source root, by its base name", prefix: "x//y", path: "/elsewhere/c.txt",
			key: "x/y/uploads/u/files/c.txt", want: "x/y/uploads/u/files/c.txt"},
		// As before.
		{name: "since the fix", prefix: "x//y", path: "/src/a.txt", key: "x//y/uploads/u/files/a.txt",
			want: "x//y/uploads/u/files/a.txt"},
		{name: "a normalized prefix", prefix: "x/y", path: "/src/a.txt", key: "x/y/uploads/u/files/a.txt",
			want: "x/y/uploads/u/files/a.txt"},
		{name: "outside the cleaned prefix's uploads/", prefix: "x//y", path: "/src/a.txt", key: "x/y/a.txt",
			want: "x//y/x/y/a.txt"},
		{name: "a prefix that cleans to the bucket root", prefix: "x/..", path: "/src/a.txt", key: "uploads/u/files/a.txt",
			want: "x/../uploads/u/files/a.txt"},
		{name: "format 2.1, before v0.31.0", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/files/a.txt",
			want: "x//y/x/y/uploads/u/files/a.txt", m: func(m *Manifest) { m.Version = "2.1" }},
		// #2088 review, H1: crafted, naming another dataset's objects.
		{name: "crafted: another upload's file", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/v/files/a.txt",
			want: "x//y/x/y/uploads/v/files/a.txt"},
		{name: "crafted: a file the entry isn't", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/files/b.txt",
			want: "x//y/x/y/uploads/u/files/b.txt"},
		{name: "crafted: a chunk", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/shard-0/chunk-0.tar.zst",
			want: "x//y/x/y/uploads/u/shard-0/chunk-0.tar.zst"},
		{name: "crafted: a manifest", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/manifest.json.gz",
			want: "x//y/x/y/uploads/u/manifest.json.gz"},
		{name: "crafted: a parent's upload, by ..", prefix: "a/b/..", path: "/src/a.txt", key: "a/uploads/v/files/a.txt",
			want: "a/b/../a/uploads/v/files/a.txt"},
		{name: "crafted: a sibling's upload, by ..", prefix: "a/../s", path: "/src/a.txt", key: "s/uploads/v/files/a.txt",
			want: "a/../s/s/uploads/v/files/a.txt"},
		{name: "crafted: a chunked manifest's file", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/files/a.txt",
			want: "x//y/x/y/uploads/u/files/a.txt", m: func(m *Manifest) {
				m.TotalChunks, m.Chunks = 1, []ChunkEntry{{ID: 1, S3Key: "uploads/u/shard-0/chunk-1.tar.zst"}}
			}},
		{name: "crafted: no upload ID", prefix: "x//y", path: "/src/a.txt", key: "x/y/uploads/u/files/a.txt",
			want: "x//y/x/y/uploads/u/files/a.txt", m: func(m *Manifest) { m.UploadID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := cleanedEntry(tc.prefix, tc.path, tc.key)
			if tc.m != nil {
				tc.m(m)
			}
			k := NewObjectKeys(m, tc.prefix)
			assert.Equal(t, tc.want, k.Key(tc.key))
			p := strings.Trim(tc.prefix, "/")
			cleaned := !strings.HasPrefix(tc.want, p+"/")
			assert.Equal(t, cleaned, k.InCleanedPrefix(tc.want), "outside the prefix, in the cleaned one")

			got := ResolveObjectKey(tc.prefix, "b", tc.key)
			assert.True(t, strings.HasPrefix(got, p+"/"), "without its entry, %q is scoped under %q", got, p)
			assert.Equal(t, got, ResolveObjectKey(tc.prefix, "b", got), "idempotent")
		})
	}
}

// TestObjectKeys_AManifestNameAsAFileOfTheUploadBeforeV044: an entry can
// claim the key of a manifest under the cleaned prefix, as a v0.31.0 to
// v0.43.x upload stored a root-level file named like one at uploads/<id>/.
// A key read there is outside the prefix the manifest is read from
// (InCleanedPrefix), so delete, prune and lifecycle check whether a
// manifest is stored in its root before acting on it (#2088 review, H1).
//
// #2798: one at the name of an object an upload stores of its own
// (storedObjectShaped), manifest.json.gz, isn't read there, as a
// duplicate's isn't (#2830): a planted version read another upload's
// manifest as its file. One named like a manifest but not one,
// manifest.yaml, is.
func TestObjectKeys_AManifestNameAsAFileOfTheUploadBeforeV044(t *testing.T) {
	for _, tc := range []struct {
		name string
		read bool
	}{
		{name: "manifest.json.gz"},
		{name: "manifest.yaml", read: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := "x/y/uploads/u/" + tc.name
			m := cleanedEntry("x//y", "/src/"+tc.name, key)
			m.Version = "2.2"
			k := NewObjectKeys(m, "x//y")
			if !tc.read {
				assert.Equal(t, "x//y/"+key, k.Key(key))
				assert.False(t, k.InCleanedPrefix(k.Key(key)))
				return
			}
			assert.Equal(t, key, k.Key(key))
			assert.True(t, k.InCleanedPrefix(key))
		})
	}
}

// TestObjectKeys_AnUploadsOwnObjectUnderTheCleanedPrefix pins #2088 review
// R2: of the keys InCleanedPrefix reports, those of the v0.31.0 to v0.43.x
// form, "<cleaned>/uploads/<id>/<path>", whose <path> is a chunk's, under a
// shard-… directory, or a manifest's, in the root, are an upload's own
// object's (OwnObjectInCleanedPrefix), which delete, prune and lifecycle
// never act on. A file's is not, nor is any key of the files/ form, whatever
// its path, nor a key read from another prefix, which is in that prefix.
// #2798: each of format 2.2, as v0.31.0 to v0.43.x wrote it; and a key at
// the name of an object an upload stores of its own, a chunk's or a
// manifest's (storedObjectShaped), isn't read there at all (typed), so
// those that are, and are an upload's own object's, are named like one
// without being one.
func TestObjectKeys_AnUploadsOwnObjectUnderTheCleanedPrefix(t *testing.T) {
	for _, tc := range []struct {
		path, key  string
		own, typed bool
	}{
		{"/src/shard-0/chunk-0.tar.zst", "x/y/uploads/u/shard-0/chunk-0.tar.zst", false, true},
		{"/src/shard-12/chunk-rebalance-3.tar", "x/y/uploads/u/shard-12/chunk-rebalance-3.tar", false, true},
		{"/src/manifest.json.gz", "x/y/uploads/u/manifest.json.gz", false, true},
		{"/src/manifest.partial.json.gz", "x/y/uploads/u/manifest.partial.json.gz", false, true},
		{"/src/shard-0/notes.txt", "x/y/uploads/u/shard-0/notes.txt", true, false},
		{"/src/manifest.yaml", "x/y/uploads/u/manifest.yaml", true, false},
		{"/src/a.txt", "x/y/uploads/u/a.txt", false, false},
		{"/src/sub/manifest.json.gz", "x/y/uploads/u/sub/manifest.json.gz", false, false},
		{"/src/manifests.txt", "x/y/uploads/u/manifests.txt", false, false},
		{"/src/shard-0/chunk-0.tar.zst", "x/y/uploads/u/files/shard-0/chunk-0.tar.zst", false, false},
		{"/src/manifest.json.gz", "x/y/uploads/u/files/manifest.json.gz", false, false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			entry := func() *Manifest {
				m := cleanedEntry("x//y", tc.path, tc.key)
				m.Version = "2.2"
				return m
			}
			k := NewObjectKeys(entry(), "x//y")
			if tc.typed {
				require.Equal(t, "x//y/"+tc.key, k.Key(tc.key))
				assert.False(t, k.InCleanedPrefix(k.Key(tc.key)))
				return
			}
			require.Equal(t, tc.key, k.Key(tc.key))
			require.True(t, k.InCleanedPrefix(tc.key))
			assert.Equal(t, tc.own, k.OwnObjectInCleanedPrefix(tc.key))
			elsewhere := NewObjectKeys(entry(), "z")
			assert.False(t, elsewhere.OwnObjectInCleanedPrefix(elsewhere.Key(tc.key)), "read from z, it is in z")
		})
	}
}

// TestObjectKeys_ADirectFileStoredBeforeTheFixReadElsewhere: read from
// another prefix, such a key is re-rooted there, as a key under the prefix as
// written is (#1032), and is in that prefix. ResolveObjectKeyAt, which sees no
// entry, re-roots it as any key scoped under the recorded prefix.
func TestObjectKeys_ADirectFileStoredBeforeTheFixReadElsewhere(t *testing.T) {
	for _, key := range []string{"x/y/uploads/u/files/a.txt", "x//y/uploads/u/files/a.txt"} {
		k := NewObjectKeys(cleanedEntry("x//y", "/src/a.txt", key), "z")
		assert.Equal(t, "z/uploads/u/files/a.txt", k.Key(key))
		assert.False(t, k.InCleanedPrefix("z/uploads/u/files/a.txt"))
	}
	assert.Equal(t, "z/uploads/u/files/a.txt",
		NewObjectKeys(cleanedEntry("x/y", "/src/a.txt", "x/y/uploads/u/files/a.txt"), "z").Key("x/y/uploads/u/files/a.txt"))
	assert.Equal(t, "z/x/y/uploads/u/files/a.txt", ResolveObjectKeyAt("x//y", "z", "b", "x/y/uploads/u/files/a.txt"))
}

// TestMergeChain_ADirectFileAnOlderVersionStoredBeforeTheFix: in a merged
// chain, an older version's file is judged by that version's upload ID, which
// its key holds, not the newest one's, so the chain restores it. A manifest
// written from the chain, as compaction writes one, can't say that, so
// compaction refuses it (UnrecordableCleanedKeys).
func TestMergeChain_ADirectFileAnOlderVersionStoredBeforeTheFix(t *testing.T) {
	root := &Manifest{Version: "2.3", UploadID: "v1", DatasetID: "v1", VersionOrdinal: 1, Bucket: "b", Prefix: "x//y",
		SourcePath: "/src", Files: []FileEntry{{Path: "/src/a.txt", S3Key: "x/y/uploads/v1/files/a.txt", Size: 1}}}
	delta := &Manifest{Version: "2.3", UploadID: "v2", DatasetID: "v1", VersionOrdinal: 2, PreviousManifestID: "v1",
		Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		Files: []FileEntry{{Path: "/src/b.txt", S3Key: "x/y/uploads/v2/files/b.txt", Size: 1}}}

	assert.Nil(t, UnrecordableCleanedKeys(root), "read back, the version reads its own keys")
	merged := MergeChain([]*Manifest{delta, root})
	require.Len(t, merged.Files, 2)
	k := NewObjectKeys(merged, merged.Prefix)
	for _, f := range merged.Files {
		assert.Equal(t, f.S3Key, k.Key(f.S3Key), "%s resolves as the version that recorded it did", f.Path)
		assert.True(t, k.InCleanedPrefix(f.S3Key))
	}
	assert.Equal(t, []string{"/src/a.txt"}, UnrecordableCleanedKeys(merged))
}
