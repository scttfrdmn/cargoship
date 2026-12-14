//go:build integration

package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_CachedAncestorWithLostDataGivesAFullVersion pins #2233.
// #2196 made a cycle that reads its manifests from S3 refuse a chain whose
// older versions' data objects are gone, but a write-only writer's cycle,
// which diffs against its manifest cache, checked only its parent's own data
// (#1638). With v1's b.dat gone and v1's manifest kept, it reported no
// changes, and a cycle with a change chained to v2 and recorded b.dat as
// unchanged, at the object that is gone: a restore of HEAD failed. It now
// lists the roots of the versions the cached dataset reads from, and, as for
// a cached parent whose own data is gone, uploads a full version in the same
// dataset, saying which version's data is gone.
func TestRunOneSync_CachedAncestorWithLostDataGivesAFullVersion(t *testing.T) {
	for _, mode := range lostAncestorModes {
		for _, change := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/changed=%v", mode.name, change), func(t *testing.T) {
				e := newUploadEmulator(t)
				ctx := context.Background()
				want := map[string]string{"a.dat": mode.body(t, "a"), "b.dat": mode.body(t, "b")}
				src := writeSourceTree(t, want)
				p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
				first, err := runOneSync(ctx, p)
				require.NoError(t, err)
				v1 := first.Result.UploadID
				want["a.dat"] = mode.body(t, "a, v2")
				touchFile(t, src, "a.dat", want["a.dat"], time.Now().Add(-2*time.Hour))
				second, err := runOneSync(ctx, p)
				require.NoError(t, err)
				require.Equal(t, deltaSourceCache, second.DeltaSource)
				vs := deletionTestVersions(t, e, p.prefix)
				require.Len(t, vs, 2)
				ds, head := vs[0].DatasetID, vs[1]
				require.Equal(t, v1, head.PreviousManifestID)
				key := dropAncestorObject(t, e, p.prefix, v1, mode.name == "direct")

				if change {
					want["a.dat"] = mode.body(t, "a, v3")
					touchFile(t, src, "a.dat", want["a.dat"], time.Now().Add(-time.Hour))
				}
				res, err := runOneSync(ctx, p)
				require.NoError(t, err)
				t.Logf("parent warning: %s", res.ParentWarning)
				require.False(t, res.NoChanges, "the cache says b.dat is stored, but its object is gone")
				assert.Contains(t, res.ParentWarning, head.UploadID, "it names the version the cache builds on")
				assert.Contains(t, res.ParentWarning, "s3://"+e.bucket+"/"+key, "it names the object that isn't stored")
				assert.Contains(t, res.ParentWarning, `b.dat"`, "it names the file that doesn't restore")
				assert.Contains(t, res.ParentWarning, "full version")
				vs = deletionTestVersions(t, e, p.prefix)
				require.Len(t, vs, 3)
				full := vs[2]
				assert.Empty(t, full.PreviousManifestID, "the new version must not chain to the broken one (%s)", head.UploadID)
				assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
				assert.Equal(t, ds, full.DatasetID, "it stays in the dataset")
				assert.Equal(t, head.VersionOrdinal+1, full.VersionOrdinal)
				assert.Len(t, full.Files, 2, "every file is uploaded again")
				assertDatasetRestores(t, e, p.prefix, want)

				// The cycle after builds on the full version.
				res, err = runOneSync(ctx, p)
				require.NoError(t, err)
				assert.True(t, res.NoChanges)
				assert.Equal(t, deltaSourceCache, res.DeltaSource)
				assert.Empty(t, res.ParentWarning)
			})
		}
	}
}

// TestRunOneSync_CachedAncestorBalancedSinceIsBuiltOn: a version before the
// one the cache builds on, rewritten by `cargoship balance --execute` since
// the writer cached it, has lost the chunk the cache names, but holds the
// balance's in its place, and the dataset restores (#2233). The cycle
// judges it as it judges a balanced parent (#1751): it builds on it, says it
// was rewritten, and records what it listed, so the cycles after hold it to
// that.
func TestRunOneSync_CachedAncestorBalancedSinceIsBuiltOn(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	// Over direct mode's 5 MB average, so the files are packed into a chunk,
	// and two files over four shards are one chunk that the balance vacates.
	want := map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	want["a.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "a.dat", want["a.dat"], time.Now().Add(-2*time.Hour))
	second, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, second.DeltaSource)
	v2 := second.Result.UploadID

	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.True(t, res.NoChanges, "nothing changed locally, and the balanced version holds b.dat")
	assert.ElementsMatch(t, []string{v1, v2}, syncUploadIDs(t, e, p.prefix), "no full version is uploaded")
	assert.Contains(t, res.ParentWarning, v1)
	assert.Contains(t, res.ParentWarning, "rewritten")
	assert.NotContains(t, res.ParentWarning, "full version")
	assertDatasetRestores(t, e, p.prefix, want)
	if t.Failed() {
		t.FailNow()
	}

	// The cycle after holds v1 to what this one recorded of it, and builds on.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.NotContains(t, res.ParentWarning, "full version")

	// A loss of the balance's chunk after that is lost data: a full version.
	dropUploadData(t, e, p.prefix, v1, ".tar.zst")
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "b.dat's object is gone")
	assert.Contains(t, res.ParentWarning, v1)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	assert.Empty(t, vs[2].PreviousManifestID)
	assert.Equal(t, manifest.SyncTypeFull, vs[2].SyncType)
	assertDatasetRestores(t, e, p.prefix, want)
}
