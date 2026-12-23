package manifest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dupView2775 is a view whose one entry, b.txt, is a duplicate that records
// key and sum2745, as a manifest cache reads the view back from its JSON.
func dupView2775(key string) *Manifest {
	return &Manifest{Version: ManifestVersion, UploadID: "v2", DatasetID: "u", Prefix: "x//y", Bucket: "b",
		SourcePath: "/src", ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
			{Path: "/src/b.txt", S3Key: key, Size: 4, IsDuplicate: true, Checksum: sum2745, DuplicateOfHash: sum2745}}}
}

// dupState2775 is a view state that marks dupView2775's entry, at key, read
// in its upload's root as a duplicate (dup_key), of the version of format
// that upload id recorded (dup_of), or with no dup_of when id is "".
func dupState2775(key, id, format string) []byte {
	of := ""
	if id != "" {
		of = `,"dup_of":{"upload_id":"` + id + `","format":"` + format + `"}`
	}
	return []byte(`{"version":2,"merged":true,"files":[{"index":0,"path":"/src/b.txt","s3_key":"` + key +
		`","dup_key":true` + of + `}]}`)
}

// TestViewState_ADuplicatesBindingIsHeldToTheUploadThatRecordedIt pins the
// #2775 review, round 5, 2. A view's state that marked a duplicate read in
// its upload's root (dup_key) was held to a plain key in any upload's root
// under the prefix cleaned, in either layout, whatever version recorded the
// entry, where ownDuplicateKey binds one only in the root of the upload
// whose version recorded it, in the layout of that version's format. So a
// state read another upload's object, or a key of the v0.31.0 to v0.43.x
// layout for a 2.3 entry, as the duplicate's. The state carries the upload
// and format of the version that recorded it (dup_of), as MergeChain judged
// it, and a state that binds outside them is refused, as one that carries
// none.
func TestViewState_ADuplicatesBindingIsHeldToTheUploadThatRecordedIt(t *testing.T) {
	view := MergeView([]*Manifest{laterVersions2745()["a later version deleted the original"], dedupDirect2745(sum2745)})
	state, err := MarshalViewState(view)
	require.NoError(t, err)
	assert.Contains(t, string(state), `"dup_key":true,"dup_of":{"upload_id":"u","format":"2.3"}`,
		"the state says which upload's version, of which format, recorded the duplicate")

	for _, tc := range []struct {
		name, key, id, format string
		ok                    bool
	}{
		{name: "in the root of the upload that recorded it", key: "x/y/uploads/u/files/a.txt", id: "u", format: "2.3", ok: true},
		{name: "of format 2.2, in its root", key: "x/y/uploads/u/a.txt", id: "u", format: "2.2", ok: true},
		{name: "in another upload's root", key: "x/y/uploads/w/files/a.txt", id: "u", format: "2.3"},
		{name: "of the layout another format wrote", key: "x/y/uploads/u/a.txt", id: "u", format: "2.3"},
		{name: "of a format no release that stored a file there wrote", key: "x/y/uploads/u/files/a.txt", id: "u", format: "2.4"},
		{name: "of a version that names no upload of it", key: "x/y/uploads/u/files/a.txt", id: "..", format: "2.3"},
		{name: "with no version that recorded it", key: "x/y/uploads/u/files/a.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := dupView2775(tc.key)
			err := UnmarshalViewState(m, dupState2775(tc.key, tc.id, tc.format))
			if tc.ok {
				require.NoError(t, err)
				assert.True(t, m.Files[0].dupKey)
				return
			}
			require.Error(t, err, "a state bound %s, recorded by %q of format %q", tc.key, tc.id, tc.format)
			assert.False(t, m.Files[0].dupKey, "and nothing is set")
		})
	}
}

// TestViewState_ADuplicateAtAStoredObjectsNameIsReadAsTheChainReadsIt pins
// the #2775 review, round 5, 1, as it is settled for now: a duplicate a 2.2
// direct upload recorded directly in its root at a name an upload stores an
// object of its own by, manifest.yaml or shard-notes, isn't bound by
// MergeChain (ownDuplicateKey, storedObjectShaped's wide rule), so it is read
// under the prefix as typed; and a view's state that marks it bound is
// refused too, so a view read back reads it where the view built from S3
// does. Narrowing that rule to the names uploads store is #2830, for both.
func TestViewState_ADuplicateAtAStoredObjectsNameIsReadAsTheChainReadsIt(t *testing.T) {
	for _, name := range []string{"manifest.yaml", "shard-notes"} {
		t.Run(name, func(t *testing.T) {
			key := "x/y/uploads/u/" + name
			v1 := &Manifest{Version: "2.2", UploadID: "u", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
				ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
					{Path: "/src/" + name, S3Key: key, Size: 4, Checksum: sum2745},
					{Path: "/src/b.txt", S3Key: key, Size: 4, IsDuplicate: true, Checksum: sum2745, DuplicateOfHash: sum2745}}}
			assert.False(t, ownDuplicateKey(v1, &v1.Files[1]), "the chain doesn't bind it")
			view := MergeView([]*Manifest{{Version: "2.4", UploadID: "v2", DatasetID: "u", Prefix: "x//y", Bucket: "b",
				SourcePath: "/src", PreviousManifestID: "u", SyncType: "incremental", DeletedPaths: []string{"/src/" + name},
				Files: []FileEntry{{Path: "/src/c.txt", S3Key: "uploads/v2/files/c.txt", Size: 1}}}, v1})
			typed := NewObjectKeys(view, "x//y").Key(key)
			require.True(t, strings.HasPrefix(typed, "x//y/"), "the view reads it under the prefix as typed: %s", typed)

			m := dupView2775(key)
			require.Error(t, UnmarshalViewState(m, dupState2775(key, "u", "2.2")), "a state bound it")
			assert.False(t, m.Files[0].dupKey)
		})
	}
}
