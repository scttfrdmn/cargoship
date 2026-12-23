package manifest

import (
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
		err := UnmarshalViewState(m, []byte(`{"files":[{"index":0,"path":"/src/a.txt","s3_key":"x/y/uploads/u/files/a.txt","dup_key":true}]}`))
		require.Error(t, err, "a state read the key of an entry that isn't a duplicate in its root")
		assert.False(t, m.Files[0].dupKey)
	})
}
