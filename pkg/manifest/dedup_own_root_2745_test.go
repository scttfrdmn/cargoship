package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sum2745 is the SHA-256, in hex, of the bytes a.txt and its duplicate hold.
var sum2745 = func() string {
	s := sha256.Sum256([]byte("data"))
	return hex.EncodeToString(s[:])
}()

// dedupDirect2745 is a direct upload u of /src under x//y, as a v0.51.x
// resume of a v0.44.0 to v0.50.x --enable-dedup run wrote one, in format
// 2.3 (duplicateKeyOfFormat): a.txt stored under the prefix as
// path.Join cleaned it, and b.txt, a duplicate of it, recording a.txt's key
// and the SHA-256 of their bytes, sum ("" for none).
func dedupDirect2745(sum string) *Manifest {
	const key = "x/y/uploads/u/files/a.txt"
	return &Manifest{Version: "2.3", UploadID: "u", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
			{Path: "/src/a.txt", S3Key: key, Size: 4, Checksum: sum},
			{Path: "/src/b.txt", S3Key: key, Size: 4, IsDuplicate: true, Checksum: sum, DuplicateOfHash: sum},
		}}
}

// laterVersions2745 are versions built on u that changed a.txt, and that
// deleted it.
func laterVersions2745() map[string]*Manifest {
	return map[string]*Manifest{
		"a later version changed the original": {Version: "2.4", UploadID: "v2", DatasetID: "u", Prefix: "x//y",
			Bucket: "b", SourcePath: "/src", PreviousManifestID: "u", SyncType: "incremental",
			Files: []FileEntry{{Path: "/src/a.txt", S3Key: "uploads/v2/files/a.txt", Size: 5}}},
		"a later version deleted the original": {Version: "2.4", UploadID: "v2", DatasetID: "u", Prefix: "x//y",
			Bucket: "b", SourcePath: "/src", PreviousManifestID: "u", SyncType: "incremental",
			DeletedPaths: []string{"/src/a.txt"}, Files: []FileEntry{{Path: "/src/c.txt", S3Key: "uploads/v2/files/c.txt", Size: 1}}},
	}
}

// entry2745 returns the entry of m at path p.
func entry2745(t *testing.T, m *Manifest, p string) *FileEntry {
	t.Helper()
	for i := range m.Files {
		if m.Files[i].Path == p {
			return &m.Files[i]
		}
	}
	t.Fatalf("no entry at %s in %s", p, m.UploadID)
	return nil
}

// TestObjectKeys_ADedupDuplicateInItsOwnRoot_2745 pins #2745. A direct
// upload from v0.31.0 to v0.51.1 with --enable-dedup gave a duplicate the
// key of the file whose content it has, which a direct upload before #2052
// stored under the prefix as path.Join cleaned it. #2088 review H1's
// binding read such a key only for the entry whose own path it is, so the
// duplicate was read there only through the original's entry: once a later
// version changed or deleted the original, the merged view read the
// duplicate under the prefix as typed, at x//y/x/y/uploads/u/files/a.txt,
// where nothing was stored, and its restore got a 404. A duplicate that
// records its SHA-256 is read where its bytes are now, which every reader
// checks it against. One that records none is read as before.
func TestObjectKeys_ADedupDuplicateInItsOwnRoot_2745(t *testing.T) {
	const stored = "x/y/uploads/u/files/a.txt"
	t.Run("the upload alone", func(t *testing.T) {
		m := dedupDirect2745(sum2745)
		k := NewObjectKeys(m, "x//y")
		assert.Equal(t, stored, k.Key(stored))
		assert.True(t, k.InCleanedPrefix(stored))
	})
	for name, v2 := range laterVersions2745() {
		t.Run(name, func(t *testing.T) {
			view := MergeChain([]*Manifest{v2, dedupDirect2745(sum2745)})
			dup := entry2745(t, view, "/src/b.txt")
			k := NewObjectKeys(view, "x//y")
			assert.Equal(t, stored, k.Key(dup.S3Key), "the duplicate is read where its bytes are")
			assert.True(t, k.InCleanedPrefix(stored), "and outside the prefix the view is read from")
		})
	}
	t.Run("a duplicate with no SHA-256", func(t *testing.T) {
		v2 := laterVersions2745()["a later version deleted the original"]
		view := MergeChain([]*Manifest{v2, dedupDirect2745("")})
		dup := entry2745(t, view, "/src/b.txt")
		assert.Equal(t, "x//y/"+stored, NewObjectKeys(view, "x//y").Key(dup.S3Key), "it is read as typed, as before")
	})
	t.Run("the v0.31.0 to v0.43.x root", func(t *testing.T) {
		const rootKey = "x/y/uploads/u/a.txt"
		m := dedupDirect2745(sum2745)
		m.Version = "2.2"
		m.Files = m.Files[1:]
		m.Files[0].S3Key = rootKey
		assert.Equal(t, rootKey, NewObjectKeys(m, "x//y").Key(rootKey))
	})
	t.Run("another upload's root", func(t *testing.T) {
		const other = "x/y/uploads/w/files/a.txt"
		m := dedupDirect2745(sum2745)
		m.Files = m.Files[1:]
		m.Files[0].S3Key = other
		assert.Equal(t, "x//y/"+other, NewObjectKeys(m, "x//y").Key(other),
			"a duplicate binds its own upload's root alone")
	})
}

// TestDigestMismatch_ADuplicateByItsUploadsKey_2745 pins that #2745's
// duplicate, which only its SHA-256 binds to the bytes at the key of another
// file of its upload, is checked against it with verification off too, as a
// compacted version's merged file is (#2689 review round 5). The original,
// read by its own path, isn't, as before.
func TestDigestMismatch_ADuplicateByItsUploadsKey_2745(t *testing.T) {
	other := sha256.Sum256([]byte("dat4"))
	for name, m := range map[string]*Manifest{
		"the upload alone": dedupDirect2745(sum2745),
		"a later version changed the original": MergeChain([]*Manifest{
			laterVersions2745()["a later version changed the original"], dedupDirect2745(sum2745)}),
	} {
		t.Run(name, func(t *testing.T) {
			se := NewSelectiveExtractor(m, nil, 0).SetVerify(false)
			assert.True(t, se.digestMismatch(entry2745(t, m, "/src/b.txt"), other[:]), "other bytes of its size")
			right, err := hex.DecodeString(sum2745)
			require.NoError(t, err)
			assert.False(t, se.digestMismatch(entry2745(t, m, "/src/b.txt"), right), "its own bytes")
		})
	}
	m := dedupDirect2745(sum2745)
	se := NewSelectiveExtractor(m, nil, 0).SetVerify(false)
	assert.False(t, se.digestMismatch(entry2745(t, m, "/src/a.txt"), other[:]), "--no-verify reads the original as stored")
}

// TestUnrecordableCleanedKeys_ADuplicateByItsUploadsKey_2745 pins what a
// compaction of #2745's chain can name. An older version's file at its own
// path's key it can't, as before (#2088 review Q3), nor its duplicate by
// that key: prune refuses to compact it, saying so. The upload's own
// compaction, of the upload alone, can name both.
func TestUnrecordableCleanedKeys_ADuplicateByItsUploadsKey_2745(t *testing.T) {
	versions := laterVersions2745()
	left := *versions["a later version deleted the original"]
	left.DeletedPaths = nil
	versions["a later version left the original"] = &left
	for name, v2 := range versions {
		t.Run(name, func(t *testing.T) {
			want := []string{"/src/b.txt"}
			if v2 == &left {
				want = []string{"/src/a.txt", "/src/b.txt"}
			}
			assert.ElementsMatch(t, want, UnrecordableCleanedKeys(MergeChain([]*Manifest{v2, dedupDirect2745(sum2745)})))
		})
	}
	assert.Empty(t, UnrecordableCleanedKeys(MergeChain([]*Manifest{dedupDirect2745(sum2745)})), "the upload alone")
}

// TestObjectKeys_ADuplicatesKeyAnUnboundEntrySharesIsReadAsTyped pins the
// #2775 review: ObjectKeys resolves a key, not an entry, so once a
// duplicate's key was read in its upload's root, every entry that records
// that key was, and digestMismatch checks only a bound one with
// --no-verify. A duplicate with no SHA-256 beside one with it read the
// original's object unchecked, and a manifest planted under x//y with a
// duplicate given any 64 hex digits beside one with none read any plain key
// in the upload's root unchecked, a chunk's or a manifest's of a root of
// the v0.31.0 to v0.43.x layout too. A key an entry with no binding of its
// own also records is read as typed for each of them, where nothing was
// stored, as a merged file's is (sharedAncestorKeys).
func TestObjectKeys_ADuplicatesKeyAnUnboundEntrySharesIsReadAsTyped(t *testing.T) {
	const stored = "x/y/uploads/u/files/a.txt"
	unbound := func(m *Manifest, e FileEntry) *Manifest {
		m.Files = append(m.Files, e)
		return m
	}
	bogus := strings.Repeat("0", 64)
	for name, tc := range map[string]struct {
		m   *Manifest
		key string
	}{
		"a duplicate with no SHA-256 once the original changed": {
			m: MergeChain([]*Manifest{laterVersions2745()["a later version changed the original"],
				unbound(dedupDirect2745(sum2745), FileEntry{Path: "/src/c.txt", S3Key: stored, Size: 4, IsDuplicate: true})}),
			key: stored,
		},
		"an entry that isn't a duplicate once the original changed": {
			m: MergeChain([]*Manifest{laterVersions2745()["a later version changed the original"],
				unbound(dedupDirect2745(sum2745), FileEntry{Path: "/src/d.txt", S3Key: stored, Size: 4})}),
			key: stored,
		},
		"a plant naming a manifest in a root of the v0.31.0 to v0.43.x layout": {
			m: &Manifest{Version: "2.2", UploadID: "u", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
				ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
					{Path: "/src/b.txt", S3Key: "x/y/uploads/u/manifest.json.gz", Size: 4, IsDuplicate: true, Checksum: bogus},
					{Path: "/src/c.txt", S3Key: "x/y/uploads/u/manifest.json.gz", Size: 4, IsDuplicate: true},
				}},
			key: "x/y/uploads/u/manifest.json.gz",
		},
		"a plant naming a chunk in a root of the v0.31.0 to v0.43.x layout": {
			m: &Manifest{Version: "2.2", UploadID: "u", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
				ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
					{Path: "/src/b.txt", S3Key: "x/y/uploads/u/shard-0/chunk-0.tar.zst", Size: 4, IsDuplicate: true, Checksum: bogus},
					{Path: "/src/c.txt", S3Key: "x/y/uploads/u/shard-0/chunk-0.tar.zst", Size: 4, IsDuplicate: true},
				}},
			key: "x/y/uploads/u/shard-0/chunk-0.tar.zst",
		},
	} {
		t.Run(name, func(t *testing.T) {
			k := NewObjectKeys(tc.m, "x//y")
			assert.Equal(t, "x//y/"+tc.key, k.Key(tc.key), "an unbound entry's key is read in the upload's root")
			assert.False(t, k.InCleanedPrefix(tc.key))
		})
	}
	t.Run("every entry that records the key is bound", func(t *testing.T) {
		m := MergeChain([]*Manifest{laterVersions2745()["a later version changed the original"],
			unbound(dedupDirect2745(sum2745), FileEntry{Path: "/src/c.txt", S3Key: stored, Size: 4, IsDuplicate: true,
				Checksum: sum2745, DuplicateOfHash: sum2745})})
		assert.Equal(t, stored, NewObjectKeys(m, "x//y").Key(stored))
	})
}

// TestObjectKeys_ADuplicateIsReadInItsRootByItsFormatsLayoutAlone pins the
// #2775 review, round 2. ownDuplicateKey read a duplicate in its upload's
// root under the prefix cleaned by any plain path there, whatever the
// manifest's format, so a manifest planted under x//y that claims a real
// x/y upload's ID could name x/y/uploads/<id>/manifest.json.gz as a
// duplicate, which readers GET and plain verify HEADs, whether it holds
// the planted SHA-256 or not. A duplicate is read there now only by the
// layout a release that wrote its format stored a file at: the root's own
// level for format 2.2 (v0.31.0 to v0.43.x), files/ for 2.2 and 2.3
// (v0.44.0 to v0.51.1), and never at a key shaped like a chunk, a manifest
// or a control object, in the root or in an upload root below it.
func TestObjectKeys_ADuplicateIsReadInItsRootByItsFormatsLayoutAlone(t *testing.T) {
	dup := func(version, key string) *Manifest {
		return &Manifest{Version: version, UploadID: "u", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
			ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
				{Path: "/src/b.txt", S3Key: key, Size: 4, IsDuplicate: true, Checksum: sum2745, DuplicateOfHash: sum2745},
			}}
	}
	for name, tc := range map[string]struct {
		version, key string
		read         bool
	}{
		"format 2.3 naming the manifest at the cleaned prefix":         {version: "2.3", key: "x/y/uploads/u/manifest.json.gz"},
		"format 2.2 naming the manifest at the cleaned prefix":         {version: "2.2", key: "x/y/uploads/u/manifest.json.gz"},
		"format 2.2 naming a partial manifest at the cleaned prefix":   {version: "2.2", key: "x/y/uploads/u/manifest.partial.json"},
		"format 2.2 naming a chunk at the cleaned prefix":              {version: "2.2", key: "x/y/uploads/u/shard-0/chunk-0.tar.zst"},
		"format 2.3 naming a file in the root, not files/":             {version: "2.3", key: "x/y/uploads/u/a.txt"},
		"format 2.4 naming a file in files/":                           {version: "2.4", key: "x/y/uploads/u/files/a.txt"},
		"format 2.3 naming the manifest of an upload nested in files/": {version: "2.3", key: "x/y/uploads/u/files/d/uploads/w/manifest.json.gz"},
		"format 2.2 naming a chunk of an upload nested in files/":      {version: "2.2", key: "x/y/uploads/u/files/d/uploads/w/shard-1/chunk-3.tar.zst"},
		"format 2.2, a file in the root (v0.31.0 to v0.43.x)":          {version: "2.2", key: "x/y/uploads/u/a.txt", read: true},
		"format 2.2, a file in files/ (v0.44.0 to v0.50.x)":            {version: "2.2", key: "x/y/uploads/u/files/a.txt", read: true},
		"format 2.3, a file in files/ (v0.51.0 and v0.51.1)":           {version: "2.3", key: "x/y/uploads/u/files/a.txt", read: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := dup(tc.version, tc.key)
			k := NewObjectKeys(m, "x//y")
			if tc.read {
				assert.Equal(t, tc.key, k.Key(tc.key), "a duplicate a release of its format stored is read where it is")
				return
			}
			assert.Equal(t, "x//y/"+tc.key, k.Key(tc.key), "it is read as typed, where nothing was stored")
			assert.False(t, k.InCleanedPrefix(tc.key))
			view := MergeChain([]*Manifest{laterVersions2745()["a later version changed the original"], m})
			assert.Equal(t, "x//y/"+tc.key, NewObjectKeys(view, "x//y").Key(tc.key), "in a chain's merged view too")
		})
	}
}
