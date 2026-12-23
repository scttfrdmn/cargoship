//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_BalancedCachedParentIsBuiltOn pins #1751. `balance
// --execute` repacks the files it moves into new chunks, rewrites the
// upload's manifest, then deletes the chunks it vacated. A write-only writer
// still holds the manifest it cached before the balance, which names the
// vacated chunks, so #1638's check counted them lost: the next cycle uploaded
// every file again as a full version, and its warning said an interrupted
// delete had left the version without its data. The version is whole, and a
// restore reads its stored, rebalanced manifest. The cycle builds on it.
func TestRunOneSync_BalancedCachedParentIsBuiltOn(t *testing.T) {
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
	before, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	require.Len(t, before.Chunks, 1, "the two files are packed into one chunk")

	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.True(t, res.NoChanges, "nothing changed locally, and the balanced version holds every file")
	assert.Equal(t, []string{v1}, syncUploadIDs(t, e, p.prefix), "no full version is uploaded")
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.NotContains(t, res.ParentWarning, "delete", "nothing was deleted, so it must not send the operator to delete a version")
	// The writer can't read the rebalanced manifest, so it says it builds on
	// a version it couldn't check.
	assert.Contains(t, res.ParentWarning, v1)
	assert.Contains(t, res.ParentWarning, "rewritten")
	assert.Contains(t, res.ParentWarning, "can't check")
	if t.Failed() {
		t.FailNow()
	}

	// A change chains to the balanced version, and the dataset restores.
	want["b.dat"] = "cargoship-test b, version two\n"
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, v1, vs[1].PreviousManifestID, "it builds on the balanced version")
	assert.Equal(t, manifest.SyncTypeIncremental, vs[1].SyncType)
	assertDatasetRestores(t, e, p.prefix, want)

	// The cycle after builds on the new version, which this writer wrote and
	// nothing rewrote: nothing to warn about.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.Empty(t, res.ParentWarning)
}

// TestRunOneSync_BalancedCachedParentWithLostDataGivesAFullVersion: a balanced version
// that then lost data objects the cache names, with nothing stored in their
// place, is still #1638's lost data: the cycle uploads a full version, and
// the warning doesn't say the balance did it (#1751).
func TestRunOneSync_BalancedCachedParentWithLostDataGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	// Then a delete of it removes its data and is interrupted before its
	// manifest.
	dropUploadData(t, e, p.prefix, v1)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges, "the files the cache says are stored are gone")
	assert.Contains(t, res.ParentWarning, v1)
	assert.Contains(t, res.ParentWarning, "missing")
	assert.NotContains(t, res.ParentWarning, "rewritten")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Empty(t, vs[1].PreviousManifestID, "the new version must not chain to %s", v1)
	assert.Equal(t, manifest.SyncTypeFull, vs[1].SyncType)
	assertDatasetRestores(t, e, p.prefix, want)
}

// randomText returns n random bytes as a string: content that
// compression can't shrink.
//
// #2788: its first bytes are 'r' at 0 and 4, which no signature the
// archiver's compression detector takes for compressed data starts with
// (pipeline.CompressionDetector). Random, they matched one, GZIP's 1F 8B or
// MP3's FF FB among them, once in about 13,300, and the detector caches the
// verdict by extension, so a run stored every .dat chunk as chunk-N.tar.
func randomText(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	for _, i := range []int{0, 4} {
		if i < n {
			b[i] = 'r'
		}
	}
	return string(b)
}
