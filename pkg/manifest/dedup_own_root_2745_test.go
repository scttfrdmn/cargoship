package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sum2745 is the SHA-256, in hex, of the bytes a.txt and its duplicate hold.
var sum2745 = func() string {
	s := sha256.Sum256([]byte("data"))
	return hex.EncodeToString(s[:])
}()

// dedupDirect2745 is a direct upload u of /src under x//y, as --enable-dedup
// made one from v0.44.0 to v0.50.x: a.txt stored under the prefix as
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
// upload from v0.31.0 to v0.50.x with --enable-dedup gave a duplicate the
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
