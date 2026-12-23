package manifest

import (
	"cmp"
	"encoding/json"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestViewState_ADuplicateReadInItsRootIsReadThereBack pins the #2775
// review, round 3. MergeChain reads #2745's duplicate in its upload's root
// by what the version that recorded it says (FileEntry.dupKey), but the
// view state didn't keep that, and read back, as a fleet writer's manifest
// cache reads its view, NewObjectKeys judged the duplicate by the newest
// version's upload ID and format, which aren't the ones that wrote it. So
// it read the duplicate under the prefix as typed again, at
// x//y/x/y/uploads/u/files/a.txt, where nothing is stored. Read back with
// its state, the view reads it where the view built from S3 does, and so
// does the next version merged over it.
func TestViewState_ADuplicateReadInItsRootIsReadThereBack(t *testing.T) {
	const stored = "x/y/uploads/u/files/a.txt"
	for name, v2 := range laterVersions2745() {
		t.Run(name, func(t *testing.T) {
			view := MergeView([]*Manifest{v2, dedupDirect2745(sum2745)})
			dup := entry2745(t, view, "/src/b.txt").S3Key
			require.Equal(t, stored, NewObjectKeys(view, "x//y").Key(dup), "the view reads the duplicate where its bytes are")
			back := readBackView(t, view)
			assert.Equal(t, stored, NewObjectKeys(back, "x//y").Key(dup), "read back, it reads it there too")

			next := &Manifest{Version: ManifestVersion, UploadID: "20261222-0000000000000009", DatasetID: view.DatasetID,
				Bucket: view.Bucket, Prefix: view.Prefix, SourcePath: "/src", PreviousManifestID: view.UploadID,
				SyncType: "incremental", DeletedPaths: []string{"/src/gone.txt"}}
			again := readBackView(t, MergeView([]*Manifest{next, back}))
			assert.Equal(t, stored, NewObjectKeys(again, "x//y").Key(dup), "and so does the view merged over it")
		})
	}
	t.Run("a state that marks an entry no duplicate", func(t *testing.T) {
		m := dedupDirect2745(sum2745)
		err := UnmarshalViewState(m, []byte(`{"version":2,"files":[{"index":0,"path":"/src/a.txt","s3_key":"x/y/uploads/u/files/a.txt","dup_key":true}]}`))
		require.Error(t, err, "a state read the key of an entry that isn't a duplicate in its root")
		assert.False(t, m.Files[0].dupKey)
	})
}

// TestViewState_ADuplicatesBindingIsHeldToWhatBindsIt pins the #2775 review,
// round 4, 1. A view's state marked a duplicate read in its upload's root
// (dup_key) on any entry that is a duplicate, so a state saved with the
// mark on one with no SHA-256, or on a key a chunk, a manifest or a control
// object is stored at, read that object as the duplicate's. A state that
// marks one is refused, as ownDuplicateKey refuses the entry itself: it
// records no 64 hex digits, or its key isn't a plain one in an upload's
// root under the prefix as path.Join cleaned it, or is shaped like a stored
// object there. One that binds is set.
func TestViewState_ADuplicatesBindingIsHeldToWhatBindsIt(t *testing.T) {
	const root = "x/y/uploads/u/"
	for _, tc := range []struct {
		name, key, sum, format string
		ok                     bool
	}{
		{name: "a duplicate that binds", key: root + "files/a.txt", sum: sum2745, ok: true},
		{name: "one that binds in the v0.31.0 to v0.43.x root", key: root + "a.txt", sum: sum2745, format: "2.2", ok: true},
		{name: "one with no SHA-256", key: root + "files/a.txt"},
		{name: "one with too few hex digits", key: root + "files/a.txt", sum: sum2745[:40]},
		{name: "one at the upload's manifest", key: root + "manifest.json.gz", sum: sum2745},
		{name: "one at a chunk", key: root + "shard-0/chunk-0.tar.zst", sum: sum2745},
		{name: "one at a partial manifest", key: root + "manifest.partial.json.gz", sum: sum2745},
		{name: "one in no upload's root", key: "x/y/files/a.txt", sum: sum2745},
		{name: "one with a .. segment", key: "x/y/uploads/u/v/../files/a.txt", sum: sum2745},
		{name: "one under the prefix as typed", key: "x//y/uploads/u/files/a.txt", sum: sum2745},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := func() *Manifest {
				return &Manifest{Version: ManifestVersion, UploadID: "v2", DatasetID: "u", Prefix: "x//y", Bucket: "b",
					SourcePath: "/src", ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
						{Path: "/src/b.txt", S3Key: tc.key, Size: 4, IsDuplicate: true, Checksum: tc.sum, DuplicateOfHash: tc.sum}}}
			}
			saved := view()
			saved.merged, saved.Files[0].dupKey = true, true                                  // as a state saved with the mark on it
			saved.Files[0].dupOf = dupRecord{uploadID: "u", format: cmp.Or(tc.format, "2.3")} // round 5
			state, err := MarshalViewState(saved)
			require.NoError(t, err)
			m := view()
			err = UnmarshalViewState(m, state)
			if tc.ok {
				require.NoError(t, err)
				assert.True(t, m.Files[0].dupKey)
				return
			}
			require.Error(t, err, "a state bound %s, recording %q, in its upload's root", tc.key, tc.sum)
			assert.False(t, m.Files[0].dupKey, "and nothing is set")
			assert.False(t, m.merged)
		})
	}
}

// TestViewState_AStateOfAnEarlierBuildIsRebuilt pins the #2775 review,
// round 4, 2. A view's state saved before it kept a duplicate's binding
// (dup_key) has none, and nothing works it out again, so a fleet writer's
// cached view read #2745's duplicate under the prefix as typed after the
// upgrade, where nothing is stored, cycle after cycle. Such a state is at
// an earlier version now, and is refused, as one this build doesn't trust,
// so the view is read from S3 again, merged from its versions, and read
// back from what that view saves, it reads the duplicate in its root. One
// a later build wrote is refused too, and #2848: not as one that needs a
// newer cargoship, which the cache took for an entry this build can't read,
// so a write-only writer's every cycle failed after a downgrade. A view
// state is the cache's, read again from S3, and no format of the manifest's.
func TestViewState_AStateOfAnEarlierBuildIsRebuilt(t *testing.T) {
	const stored = "x/y/uploads/u/files/a.txt"
	v2 := laterVersions2745()["a later version deleted the original"]
	view := MergeView([]*Manifest{v2, dedupDirect2745(sum2745)})
	state, err := MarshalViewState(view)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &fields))
	require.Contains(t, fields, "version", "a state says which build's it is")

	raw, err := json.Marshal(view)
	require.NoError(t, err)
	for name, version := range map[string]json.RawMessage{"an earlier build's": nil, "a later build's": json.RawMessage(`99`)} {
		t.Run(name, func(t *testing.T) {
			old := maps.Clone(fields)
			delete(old, "version")
			if version != nil {
				old["version"] = version
			}
			data, err := json.Marshal(old)
			require.NoError(t, err)
			back, err := FromJSON(raw)
			require.NoError(t, err)
			err = UnmarshalViewState(back, data)
			require.Error(t, err, "%s state was trusted", name)
			assert.NotErrorIs(t, err, ErrNeedsNewerCargoship, "#2848: a view state is no format of the manifest's")
			assert.False(t, back.merged, "nothing is set")
		})
	}
	rebuilt := readBackView(t, MergeView([]*Manifest{v2, dedupDirect2745(sum2745)}))
	dup := entry2745(t, rebuilt, "/src/b.txt").S3Key
	assert.Equal(t, stored, NewObjectKeys(rebuilt, "x//y").Key(dup), "the view rebuilt from S3 reads it in its root")
}
