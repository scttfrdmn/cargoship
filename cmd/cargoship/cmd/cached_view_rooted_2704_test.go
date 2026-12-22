package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestCachedView_ARootedRootIsListedAgainOnTheNextCycle pins the #2704
// review, round 2, 3. A cycle's view records /p, which a release before
// v0.44.0 stored an upload to s3://b//p under, and its listing found nothing
// under /p/uploads/<id>/ (manifest.HeldRooted), so the view is read under p,
// as a moved upload is (#2139). The manifest cache saved that verdict with
// the view, so every later cycle read it back as moved and never listed
// there again: objects stored there since, by a resume of an upload before
// #2132, were missed, and the cycle built on the version. Read back, the
// view keeps no listing's verdict, and the next cycle lists the rooted root
// again (checkCachedParent's refuseRootedChain), finds them, and stores a
// full version, as a cycle that read the version from S3 does.
func TestCachedView_ARootedRootIsListedAgainOnTheNextCycle(t *testing.T) {
	ctx := context.Background()
	const id = "20261222-0000000000000001"
	root := "/p/uploads/" + id + "/"
	lister := rankLister2483{stored: map[string]bool{}}
	view := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, DatasetID: id, VersionOrdinal: 1, Bucket: "b",
		Prefix: "/p", SourcePath: "/src", Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: "p/uploads/" + id + "/files/a.txt",
			Size: 1}}}
	held, err := manifest.HeldRooted(ctx, lister, "b", "p", view) // the first cycle
	require.NoError(t, err)
	require.False(t, held, "nothing is stored under the rooted root yet")
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	k := manifestcache.Key{Bucket: "b", Prefix: "/p", SourcePath: "/src", WriterID: "w1"}
	require.NoError(t, store.Save(k, view, "0.55.0"))

	lister.stored[root] = true                              // stored there since, by a resume of an upload before #2132
	back, err := store.Load(k, manifestcache.DefaultMaxAge) // the next cycle
	require.NoError(t, err)
	err = refuseRootedChain(ctx, lister, "b", "p", []*manifest.Manifest{back}, back, syncBuildsOn)
	var rooted *rootedChainError
	require.ErrorAs(t, err, &rooted, "the next cycle lists the rooted root again")
	assert.Equal(t, root, rooted.root)
	assert.True(t, rooted.storesFull(), "and stores a full version")
}
