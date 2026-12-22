package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMarkCachedView_JudgesAVersionsOwnRootAgain pins the merge of #2767
// and #2778. A fleet writer's manifest cache reads its view of the dataset
// back from JSON (readBackView), and MarkCachedView judges it again, which
// #2767 did only for the files a prune merged into a compacted version. A
// view of a manifest planted under x//y that claims the upload ID of an
// upload stored at x/y, with a version built on it, read that upload's file
// under x/y/uploads/<id>/files/ with no check, as a read from S3 no longer
// does (markOwnCleanedRoots). The cached view's own files are judged as a
// read from S3 judges them, on a listing made for the view: the next cycle
// after an upload's manifest is stored there refuses them.
func TestMarkCachedView_JudgesAVersionsOwnRootAgain(t *testing.T) {
	const key = "x/y/uploads/" + id2738 + "/files/a.txt"
	ctx := context.Background()
	planted := ownCleaned2738("x//y", "a.txt", key)
	head := &Manifest{Version: ManifestVersion, UploadID: "20261222-00000000000027b0", DatasetID: id2738, Bucket: "b",
		Prefix: "x//y", SourcePath: "/src", PreviousManifestID: id2738, SyncType: SyncTypeIncremental,
		Files: []FileEntry{{Path: "/src/b.txt", S3Key: "x//y/uploads/20261222-00000000000027b0/files/b.txt", Size: 1}}}
	for _, tc := range []struct {
		name string
		view func() *Manifest
	}{
		{name: "a merged view", view: func() *Manifest { return MergeView([]*Manifest{head, planted}) }},
		{name: "a view of one version", view: func() *Manifest { return planted }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lister := &treeLister{keys: []string{key}}
			c := listedOver(t, lister)
			view := tc.view()

			first := readBackView(t, view)
			MarkCachedView(ctx, c, "b", "x//y", first)
			k := NewObjectKeys(first, "x//y")
			require.Equal(t, key, k.Key(key), "no manifest in the root: read where the upload stored it")
			require.NoError(t, k.CompactedRootErr(k.Key(key)))

			lister.keys = append(lister.keys, "x/y/uploads/"+id2738+"/manifest.json.gz") // an upload stored there since
			next := readBackView(t, view)
			MarkCachedView(ctx, c, "b", "x//y", next)
			k = NewObjectKeys(next, "x//y")
			assert.Equal(t, "x//y/"+key, k.Key(key), "read under the prefix as typed")
			err := k.CompactedRootErr(k.Key(key))
			require.True(t, IsCleanedRootHeld(err), "refused, naming the manifest: %v", err)
			assert.Contains(t, err.Error(), "an upload's manifest is stored at s3://b/x/y/uploads/"+id2738+"/manifest.json.gz")
		})
	}
}
