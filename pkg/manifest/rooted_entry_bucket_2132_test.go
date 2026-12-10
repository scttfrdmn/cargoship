package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestObjectKeys_ARootedViewReadsAnOlderVersionFromAnotherBucketRooted pins
// the order of Key's resolutions in the merge of #2152 into #2139. V1 was
// written to s3://a//x by a release before v0.44.0, so it records the prefix
// "/x" and bucket a, and is copied to bucket b, where V2 is written on it
// and records b. The merged view is rooted (rootedKey), and V1's entries
// carry their own version's bucket (entryPrefix, #2151). Resolved by those
// first, V1's chunk dropped the rooted reading and was read at
// x/uploads/<V1>/…, where it isn't: a rooted view's key is read as stored
// first.
func TestObjectKeys_ARootedViewReadsAnOlderVersionFromAnotherBucketRooted(t *testing.T) {
	const v1, v2 = "20261209-0000000000000001", "20261209-0000000000000002"
	chunk1 := "uploads/" + v1 + "/shard-0/chunk-0.tar.zst"
	chunk2 := "uploads/" + v2 + "/shard-0/chunk-0.tar.zst"
	old := &Manifest{Version: ManifestVersion, UploadID: v1, Bucket: "a", Prefix: "/x", SourcePath: "/src",
		Files:  []FileEntry{{Path: "/src/old.txt", S3Key: chunk1, Size: 1}},
		Chunks: []ChunkEntry{{S3Key: chunk1, FileCount: 1, FilePaths: []string{"/src/old.txt"}}}}
	next := &Manifest{Version: ManifestVersion, UploadID: v2, Bucket: "b", Prefix: "/x", SourcePath: "/src",
		PreviousManifestID: v1, SyncType: SyncTypeIncremental,
		Files:  []FileEntry{{Path: "/src/new.txt", S3Key: chunk2, Size: 1}},
		Chunks: []ChunkEntry{{S3Key: chunk2, FileCount: 1, FilePaths: []string{"/src/new.txt"}}}}
	require.Equal(t, "/x/"+chunk1, NewObjectKeys(old, "x").Key(chunk1), "V1 read on its own")

	eff := MergeChain([]*Manifest{next, old})
	require.Len(t, eff.Chunks, 2)
	k := NewObjectKeys(eff, "x")
	assert.Equal(t, "/x/"+chunk1, k.Key(chunk1), "V1's chunk, through V2's merged view")
	assert.Equal(t, "/x/"+chunk2, k.Key(chunk2), "and V2's")
	twin, ok := k.rootedTwin(k.Key(chunk1))
	assert.True(t, ok)
	assert.Equal(t, "x/"+chunk1, twin, "with the unslashed key as its alternate")
}
