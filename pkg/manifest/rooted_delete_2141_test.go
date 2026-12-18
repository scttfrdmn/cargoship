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

// TestMayPredateV044 pins which manifests delete's guard takes for ones a
// release before v0.44.0 may have written (#2141): a format before 2.3,
// which every release before v0.51.0 wrote, or none recorded.
func TestMayPredateV044(t *testing.T) {
	for version, want := range map[string]bool{
		"": true, "2.0": true, "2.1": true, "2.2": true, "garbage": true,
		"2.3": false, "2.4": false, "2.10": false, "3.0": false,
	} {
		assert.Equal(t, want, MayPredateV044(&Manifest{Version: version}), version)
	}
	assert.False(t, MayPredateV044(nil))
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
