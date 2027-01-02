package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// claimsUploadV is a direct upload's manifest read from x//y that records
// upload V of /src, whose files a.txt and b.txt it records at
// x/y/uploads/V/files/…, as a direct upload before #2052 stored them under the
// prefix path.Join cleaned. That is a real upload's manifest when x/y's
// uploads/V/ holds only those files, and one planted under x//y, claiming the
// ID and the files of the upload V at x/y, when its manifest is there too
// (#2088 review, H1).
func claimsUploadV() (*manifest.Manifest, []string) {
	files := []string{"x/y/uploads/V/files/a.txt", "x/y/uploads/V/files/b.txt"}
	return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: files[0], Size: 1, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/b.txt", S3Key: files[1], Size: 1, ObjectETag: "e", Mode: new(uint32(0o644))}}}, files
}

// victimRoots are the two cases claimsUploadV can be: the objects x/y holds
// for each, and whether they are another upload's.
var victimRoots = []struct {
	name    string
	stored  map[string]int64
	another bool
}{
	{"another upload's, whose manifest is in that root",
		map[string]int64{"x/y/uploads/V/files/a.txt": 1, "x/y/uploads/V/files/b.txt": 1, "x/y/uploads/V/manifest.json.gz": 1}, true},
	{"a partial upload's, whose partial manifest is in that root",
		map[string]int64{"x/y/uploads/V/files/a.txt": 1, "x/y/uploads/V/files/b.txt": 1, "x/y/uploads/V/manifest.partial.json.gz": 1}, true},
	{"the upload's own, stored before the fix", map[string]int64{"x/y/uploads/V/files/a.txt": 1, "x/y/uploads/V/files/b.txt": 1}, false},
}

// TestDeleteAndPrune_KeepAClaimedUploadsFilesUnderTheCleanedPrefix pins
// #2088 review H1, fix 2. A manifest's upload ID isn't bound to where it is
// read from, so one planted at x//y/uploads/V/ can claim the ID and paths of
// the upload V at x/y, and name its files exactly as a direct upload before
// #2052 recorded its own. delete and dataset prune removed them. They are
// kept now when a manifest, final or partial, is stored in their root, which
// a real upload stored before the fix doesn't have there: its manifest is
// under x//y. A stub lister, since the emulator stored x//y/k and x/y/k at
// one path before v0.136.0 (#2142).
func TestDeleteAndPrune_KeepAClaimedUploadsFilesUnderTheCleanedPrefix(t *testing.T) {
	for _, tc := range victimRoots {
		t.Run(tc.name, func(t *testing.T) {
			m, files := claimsUploadV()
			present := existingSet{files[0]: 1, files[1]: 1}
			wantDeleted, wantKept := files, []string(nil)
			if tc.another {
				wantDeleted, wantKept = []string{}, files
			}

			t.Run("delete", func(t *testing.T) {
				keys := uploadObjectKeys(m, m.Prefix)
				require.ElementsMatch(t, files, keys, "the files are read where they are")
				f := &fakeLister{pageSize: 1000, objects: tc.stored}
				deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), keys,
					uploadPriorKeys(m, m.Prefix), uploadOwnObjectKeys(m, m.Prefix), present)
				require.NoError(t, err)
				assert.ElementsMatch(t, wantDeleted, deletable)
				assert.ElementsMatch(t, wantKept, kept)
			})
			t.Run("dataset prune", func(t *testing.T) {
				plan := &manifest.PrunePlan{Prune: []*manifest.Manifest{m}, KeepObjectKeys: map[string]bool{}}
				keys := plan.PrunableObjectKeys()
				require.ElementsMatch(t, files, keys)
				f := &fakeLister{pageSize: 1000, objects: tc.stored}
				deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), keys,
					plan.PrunablePriorKeys(), plan.PrunableOwnObjectKeys(), present)
				require.NoError(t, err)
				assert.ElementsMatch(t, wantDeleted, deletable)
				assert.ElementsMatch(t, wantKept, kept)
			})
		})
	}
}

// claimsInFlightChunks is a direct upload's manifest read from x//y, of
// format 2.2 (v0.31.0 to v0.43.x), that records upload V of /src with files
// whose paths are those of V's own objects at x/y, its chunk and its partial
// manifest, at the keys that form gave a file: "x/y/uploads/V/<path>", with no
// files/ segment (#2088 review, R2). V is a chunked upload at x/y that has
// stored its first chunk and not yet its first partial manifest (#1691), so
// no manifest is in its root for StoredUploads.Holding to find.
func claimsInFlightChunks() (*manifest.Manifest, []string) {
	files := []string{"x/y/uploads/V/shard-0/chunk-0.tar.zst", "x/y/uploads/V/manifest.partial.json.gz"}
	return &manifest.Manifest{Version: "2.2", UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{
			{Path: "/src/shard-0/chunk-0.tar.zst", S3Key: files[0], Size: 1, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/manifest.partial.json.gz", S3Key: files[1], Size: 1, ObjectETag: "e", Mode: new(uint32(0o644))},
		}}, files
}

// TestDeleteAndPrune_KeepAnUploadsOwnObjectsUnderTheCleanedPrefix pins #2088
// review R2. A file a direct upload stored from v0.31.0 to v0.43.x is at
// "<cleaned>/uploads/<id>/<path>", any key of the root, so a manifest under
// x//y can name the chunk of a chunked upload at x/y by a path it claims.
// Only Holding stood in the way, and in the #1691 window, before that
// upload's first partial manifest, its root holds none: delete and prune
// removed the chunk. A key there shaped like an upload's chunk or manifest is
// kept now, whatever the root holds.
func TestDeleteAndPrune_KeepAnUploadsOwnObjectsUnderTheCleanedPrefix(t *testing.T) {
	m, keys := claimsInFlightChunks()
	chunk := keys[0]
	stored := map[string]int64{chunk: 1} // the in-flight upload's first chunk, no manifest yet
	present := existingSet{chunk: 1}

	t.Run("delete", func(t *testing.T) {
		require.ElementsMatch(t, keys, uploadObjectKeys(m, m.Prefix), "the entries are read where they say")
		f := &fakeLister{pageSize: 1000, objects: stored}
		deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), []string{chunk},
			uploadPriorKeys(m, m.Prefix), uploadOwnObjectKeys(m, m.Prefix), present)
		require.NoError(t, err)
		assert.Empty(t, deletable, "another upload's chunk is never deleted")
		assert.Equal(t, []string{chunk}, kept)
	})
	t.Run("dataset prune", func(t *testing.T) {
		plan := &manifest.PrunePlan{Prune: []*manifest.Manifest{m}, KeepObjectKeys: map[string]bool{}}
		require.ElementsMatch(t, keys, plan.PrunableObjectKeys())
		f := &fakeLister{pageSize: 1000, objects: stored}
		deletable, kept, err := deletablePriors(context.Background(), manifest.NewStoredUploads(f, "b"), []string{chunk},
			plan.PrunablePriorKeys(), plan.PrunableOwnObjectKeys(), present)
		require.NoError(t, err)
		assert.Empty(t, deletable, "another upload's chunk is never pruned")
		assert.Equal(t, []string{chunk}, kept)
	})
	t.Run("lifecycle tag-existing", func(t *testing.T) {
		f := &fakeTagging{tags: map[string]map[string]string{chunk: {}}}
		objects := dataObjectKeys([]*manifest.Manifest{m}, m.Prefix)
		require.Len(t, objects, 1, "a manifest-named key is never tagged")
		require.Equal(t, chunk, objects[0].key)
		_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", objects[0], false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "may be another upload's")
		assert.Empty(t, f.puts, "another upload's chunk is never tagged")
	})
}

// TestTagExisting_KeepsAClaimedUploadsFilesUnderTheCleanedPrefix: lifecycle
// tag-existing tags only where delete deletes (#2088 review H1, fix 2).
// Tagging another upload's files would put them under this one's lifecycle
// rule.
func TestTagExisting_KeepsAClaimedUploadsFilesUnderTheCleanedPrefix(t *testing.T) {
	for _, tc := range victimRoots {
		t.Run(tc.name, func(t *testing.T) {
			m, files := claimsUploadV()
			tags := map[string]map[string]string{}
			for k := range tc.stored {
				tags[k] = map[string]string{}
			}
			f := &fakeTagging{tags: tags}
			objects := dataObjectKeys([]*manifest.Manifest{m}, m.Prefix)
			require.Len(t, objects, len(files))
			for _, o := range objects {
				_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", o, false)
				if tc.another {
					require.Error(t, err, o.key)
					assert.Contains(t, err.Error(), "may be another upload's")
				} else {
					require.NoError(t, err, o.key)
				}
			}
			if tc.another {
				assert.Empty(t, f.puts, "nothing is tagged")
			} else {
				assert.ElementsMatch(t, files, f.puts)
			}
		})
	}
}
