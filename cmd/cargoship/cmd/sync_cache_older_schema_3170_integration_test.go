//go:build integration

package cmd

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRunOneSync_AnOlderSchemaCacheIsACache pins #3170: a write-only
// writer whose cache entry is at an older schema, as every entry is once
// SchemaVersion is bumped, doesn't diff against it, nor read the dataset
// from it (#1586 kept its identity, which the alpha reset dropped): it
// uploads every file again, as a full version of a new dataset, and the
// entry is written over with that version, which the next cycle diffs
// against.
//
// The version a cycle before recorded as pending beside the entry (#1952),
// whose manifest didn't land, isn't lost. The discard leaves the record,
// the full version holds every file of the source, the pending version's
// changes included, and the cycle after it finds the record stale, as the
// entry now describes another version, and removes it.
func TestRunOneSync_AnOlderSchemaCacheIsACache(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3170 a\n", "b.txt": "cargoship-test 3170 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{
		s3Client: writeOnlyS3(e), bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		manifestCache: store,
	}

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceNone, res.DeltaSource)
	touchFile(t, src, "a.txt", "cargoship-test 3170 a, v2\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the write-only writer diffs against its cache")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	ds, v2 := vs[0].DatasetID, vs[1].UploadID

	// A cycle whose manifest write was never confirmed recorded its version
	// beside the entry: b.txt's change, whose manifest didn't land.
	k := cacheKeyFor(p)
	touchFile(t, src, "b.txt", "cargoship-test 3170 b, v3\n", time.Now().Add(-30*time.Minute))
	lost := &manifest.Manifest{UploadID: "20270101-000000-pend3170", PreviousManifestID: v2, SourcePath: abs}
	require.NoError(t, store.SavePending(k, manifestcache.Pending{Base: v2, Sent: manifest.ObjectStamp{
		Key: p.prefix + "/uploads/" + lost.UploadID + "/manifest.json.gz", Size: 100, ETag: `"0123"`}}, lost))

	// The entry as the release before a SchemaVersion bump left it.
	rewriteCacheEntryField(t, store, "schema_version", manifestcache.SchemaVersion-1)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceNone, res.DeltaSource, "an older-schema entry is not diffed against")
	assert.Contains(t, res.CacheNote, "entry schema")
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	assert.NotEqual(t, ds, full.DatasetID, "nor read for its dataset: the full version starts a new one")
	assert.Equal(t, 1, full.VersionOrdinal)
	assert.Empty(t, full.PreviousManifestID)
	require.Len(t, full.Files, 2, "every file is uploaded again")
	for _, f := range full.Files {
		if filepath.Base(f.Path) == "b.txt" {
			assert.Equal(t, int64(len("cargoship-test 3170 b, v3\n")), f.Size, "the pending version's change is stored")
		}
	}
	_, pm, ok, err := store.LoadPending(k)
	require.NoError(t, err)
	require.True(t, ok, "the discard leaves the pending version")
	assert.Equal(t, lost.UploadID, pm.UploadID)
	cached, err := store.Load(k, 0)
	require.NoError(t, err, "the entry is written over, at this schema")
	assert.Equal(t, full.UploadID, cached.UploadID)

	// The next cycle diffs against it, and drops the pending version, now
	// stale: its changes are in the full version.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	_, _, ok, err = store.LoadPending(k)
	require.NoError(t, err)
	assert.False(t, ok, "a stale pending version is removed")
}
