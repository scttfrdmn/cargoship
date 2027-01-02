package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRootedDeleteKeys pins the keys delete builds for an upload held rooted
// (#2141): its rooted roots, its final manifest's keys under /p/uploads/<id>/,
// and none at a bucket root.
func TestRootedDeleteKeys(t *testing.T) {
	assert.Equal(t, []string{"/p/uploads/u/"}, RootedUploadRoots(&Manifest{UploadID: "u", Prefix: "/p"}))
	assert.Equal(t, []string{"/x//y/uploads/u/", "/x/y/uploads/u/"}, RootedUploadRoots(&Manifest{UploadID: "u", Prefix: "/x//y"}))
	assert.Nil(t, RootedUploadRoots(&Manifest{UploadID: "u", Prefix: "p"}), "an upload that records p")
	assert.Nil(t, RootedUploadRoots(nil))

	assert.Equal(t, "/p/uploads/", RootedUploadsPrefix("p"))
	assert.Equal(t, "/p/uploads/", RootedUploadsPrefix("/p"))
	assert.Empty(t, RootedUploadsPrefix(""))

	// #2545: and under /p//uploads/, where a sync before v0.44.0 stored an
	// upload to s3://b//p/, for a manifest that records "/p/".
	assert.Equal(t, []string{"/p//uploads/u/", "/p/uploads/u/"}, RootedUploadRoots(&Manifest{UploadID: "u", Prefix: "/p/"}))

	var want []string
	for _, base := range []string{"/p/uploads/u/", "/p//uploads/u/"} {
		want = append(want, base+ManifestFileNameGZ, base+ManifestFileName, base+EncryptedManifestFileNameGZ,
			base+EncryptedManifestFileName)
	}
	assert.Equal(t, want, RootedManifestObjectKeys("p", "u"))
	assert.Nil(t, RootedManifestObjectKeys("", "u"))
}

// TestRootedCleanedAtBucketRoot pins the prefixes path.Join cleans to the
// bucket root, whose direct files a delete can't name (#2141).
func TestRootedCleanedAtBucketRoot(t *testing.T) {
	for prefix, want := range map[string]bool{
		"/x/..": true, "/x/y/../..": true, "/x/../": true,
		"/x": false, "/x//y": false, "/x/../y": false, "x/..": false, "": false, "/x/": false,
	} {
		assert.Equal(t, want, RootedCleanedAtBucketRoot(prefix), prefix)
	}
}

// TestObjectKeys_RootedTwin pins the other spelling of a key of a manifest
// read rooted (#2132), which delete removes an object at too (#2141), and
// none for a manifest read unrooted.
func TestObjectKeys_RootedTwin(t *testing.T) {
	m := &Manifest{UploadID: "u", Prefix: "/p", Chunks: []ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}}}
	at := NewObjectKeys(m, "p")
	key := at.Key("uploads/u/shard-0/chunk-0.tar.zst")
	assert.Equal(t, "/p/uploads/u/shard-0/chunk-0.tar.zst", key)
	twin, ok := at.RootedTwin(key)
	assert.True(t, ok)
	assert.Equal(t, "p/uploads/u/shard-0/chunk-0.tar.zst", twin)

	_, ok = NewObjectKeys(&Manifest{UploadID: "u", Prefix: "p"}, "p").RootedTwin("p/uploads/u/shard-0/chunk-0.tar.zst")
	assert.False(t, ok)
}
