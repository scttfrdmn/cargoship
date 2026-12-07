//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_ARecordedBalanceChunkStaysEvidence pins #1843's review
// round 3 (R1): a balance chunk is evidence of a balance even when a record
// lists it. The entry keeps naming the chunk a balance vacated, so each
// expiry judges the balanced version again, and checkRewrites's record of
// it lists the balance's chunks: they are what stands in for the vacated
// one. Taken for the version's own chunks, which are no evidence, they would
// leave no balance chunk, and the first expiry after the record would upload
// a full version. Two expiries refresh the entry, the second against the
// record the first saved, and the dataset restores.
func TestRunOneSync_ARecordedBalanceChunkStaysEvidence(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	// Two files over four shards are one chunk that the balance vacates
	// (TestRunOneSync_BalancedCachedParentIsBuiltOn).
	want := map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
	balanced := balanceChunks(t, e, p.prefix, v1)
	require.NotEmpty(t, balanced)

	// v2 adds a file. Its cycle finds v1 rewritten, builds on it, and
	// records it, with the balance's chunks.
	want["c.dat"] = "cargoship-test c, version two\n"
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	require.Equal(t, []string{v1}, recordedRewrites(t, p))
	rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	require.NoError(t, err)
	require.Subset(t, rs[0].Objects, balanced, "the record lists the balance's chunks")

	for i := 1; i <= 2; i++ {
		expireEntry(t, p)
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		w := heartbeatWarning(res)
		t.Logf("expiry %d: warning: %s; note: %s", i, w, res.CacheNote)
		// The cycle can't read v1's stored manifest, so it says it builds on
		// a version it couldn't check, as the cycle that recorded it did.
		assert.Contains(t, w, "upload "+v1+", a version the dataset this source's manifest cache builds on reads "+
			"files from, was rewritten since this writer cached it", "expiry %d", i)
		assert.NotContains(t, w, "full version", "expiry %d", i)
		assert.Equal(t, deltaSourceCache, res.DeltaSource, "expiry %d: a balance rewrote v1, so the entry is refreshed", i)
		assert.True(t, res.NoChanges, "expiry %d", i)
		assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "expiry %d: no full version", i)
		assert.Equal(t, []string{v1}, recordedRewrites(t, p), "expiry %d", i)
	}
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_AnObjectStoredSinceTheRecordIsNoOwnChunk pins #1843's
// review round 3 (R10): revalidateExpired judges a version whose manifest
// was replaced by the record of it, as it judges one whose data objects are
// gone. The record lists what was stored under the version's roots when a
// cycle last found it rewritten. The version's own chunks were all stored
// before then, so a chunk stored since isn't one of them, though it is named
// as the pipeline names them. Without the record, any such name was taken
// for one of the version's own chunks, and the entry was refreshed. The
// version is v1, below the head: the head has no unnamed chunks of its own
// (ownChunks).
func TestRunOneSync_AnObjectStoredSinceTheRecordIsNoOwnChunk(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{}
	for _, name := range []string{"a.dat", "b.dat", "c.dat", "d.dat"} {
		want[name] = randomText(t, 5<<20+1<<19)
	}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	named := e.keysUnder(t, p.prefix, v1)
	// v2 adds a file, so the entry names every chunk of v1's.
	want["e.dat"] = "cargoship-test e, version two\n"
	touchFile(t, src, "e.dat", want["e.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v2 := res.Result.UploadID
	_, saved, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	require.NoError(t, err)
	require.Equal(t, []string{v2, v1}, saved.Chain)
	require.Contains(t, saved.Stamps, v1)

	// The balance moves files out of a chunk it keeps, so every object the
	// entry names is still stored, and v1's manifest is replaced
	// (TestRunOneSync_AnExpiryAfterABalanceThatLeftTheCachedChunksIsRefreshed).
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.NotEmpty(t, balanceChunks(t, e, p.prefix, v1), "the balance stored chunks of its own:\n%s", out)
	stored := map[string]bool{}
	for _, k := range e.keysUnder(t, p.prefix, v1) {
		stored[k] = true
	}
	for _, k := range named {
		require.True(t, isManifestObjectKey(k) || stored[k], "every object the entry names is still stored: %s", k)
	}
	expireEntry(t, p)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the balance rewrote v1: %s", heartbeatWarning(res))
	require.Equal(t, []string{v1}, recordedRewrites(t, p))

	// Suppose the refresh's save failed, as its note says one can ("so the
	// next cycle lists it again"). Then the entry is as v2's cycle saved it,
	// with v1's manifest from before the balance, and the record was saved.
	// Then an object is stored under v1's root, named as v1's own chunks
	// are. No current command writes one there.
	require.NoError(t, p.manifestCache.Refresh(cacheKeyFor(p), v2, saved.Chain, saved.Stamps))
	expireEntry(t, p)
	e.putObject(t, p.prefix+"/uploads/"+v1+"/shard-9/chunk-0.tar.zst", "x")

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s", w)
	assert.Contains(t, w, "the manifest of upload "+v1+", which a restore of it reads, has been replaced")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3, "a full version")
	assert.Equal(t, manifest.SyncTypeFull, vs[2].SyncType)
	assertDatasetRestores(t, e, p.prefix, want)
}
