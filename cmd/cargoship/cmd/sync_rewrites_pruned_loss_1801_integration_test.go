//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedFiles returns how many files the writer's record of rewritten
// versions says the dataset read from under id's roots when it was recorded.
func recordedFiles(t *testing.T, p syncRunParams, id string) int {
	t.Helper()
	rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	require.NoError(t, err)
	for _, r := range rs {
		if r.UploadID == id {
			return r.Files
		}
	}
	t.Fatalf("upload %s isn't recorded", id)
	return 0
}

// prunedBalancedWriter is balancedWriter with v1 recorded as the version a
// cycle built on, v2 adding c.dat on it, and a `dataset prune --keep-last 1`
// that removed v1's manifest and compacted v2. The dataset still reads a.dat
// and b.dat from under v1's root, so the prune kept every object there. It
// returns v1's data objects.
func prunedBalancedWriter(t *testing.T, e *uploadEmulator) (p syncRunParams, v1 string, want map[string]string, kept []string) {
	t.Helper()
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	want["c.dat"] = randomText(t, 5<<20+1<<19) // chunked, as v1 is, so prune compacts the chain
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	before := e.keysUnder(t, p.prefix, v1)
	pruneWriter(t, e, p, 1)
	assertDatasetRestores(t, e, p.prefix, want)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1)
	for _, k := range e.keysUnder(t, p.prefix, v1) {
		if !isManifestObjectKey(k) {
			kept = append(kept, k)
		}
	}
	require.NotEmpty(t, kept)
	require.Less(t, len(kept), len(before), "the prune removed v1's manifest")
	return p, v1, want, kept
}

// TestRunOneSync_APrunedRewrittenVersionThatLosesAnObjectGivesAFullVersion
// pins #1801, the reviewer's repro from #1758's round 5. A cycle built on v1
// as a balance rewrote it, and recorded what it listed of v1. v2 added
// c.dat, and `dataset prune --keep-last 1` removed v1's manifest, keeping
// every v1 object, since the dataset still reads both of v1's files. Then
// one of them was removed outside CargoShip. The next cycle found v1's
// manifest gone, left v1 to #1643's rule, which only asks whether any object
// is still stored under it, and reported no changes, with no warning, on a
// dataset that didn't restore. The record now keeps how many files the
// dataset read from under v1 when it was recorded; while it still reads as
// many, each object listed then holds one of them, so a prune kept it, and
// one that is gone is lost.
func TestRunOneSync_APrunedRewrittenVersionThatLosesAnObjectGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, v1, want, kept := prunedBalancedWriter(t, e)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.True(t, res.NoChanges, "nothing is lost yet")
	assert.Empty(t, res.ParentWarning)
	assert.Equal(t, []string{v1}, recordedRewrites(t, p), "v1 is still checked")

	deleteKeys(t, e, kept[len(kept)-1])
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "the dataset reads the object that is gone")
	assert.Contains(t, res.ParentWarning, "upload "+v1+", a version this writer found rewritten since it cached it")
	assert.Contains(t, res.ParentWarning, kept[len(kept)-1])
	assert.Contains(t, res.ParentWarning, "its manifest is gone")
	assert.NotContains(t, res.ParentWarning, "cargoship delete s3://", "no delete of v1 was interrupted: its manifest is gone")
	assertFullVersion(t, e, p, 2, want)
	assert.Empty(t, recordedRewrites(t, p), "the full version clears the record")
}

// TestRunOneSync_TheRecordKeepsItsCountWhenAnExpiryListsTheVersionAgain
// (#1801): the cycle that re-validates an expired entry finds v1 rewritten
// again, since the entry still names the chunks the balance vacated, and
// records what it listed in place of the record. The count of files the
// dataset read from under v1 is kept while v1 is stored as it was recorded,
// so a loss after a later prune is still seen.
func TestRunOneSync_TheRecordKeepsItsCountWhenAnExpiryListsTheVersionAgain(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	files := recordedFiles(t, p, v1)
	require.Equal(t, 2, files, "the dataset reads a.dat and b.dat from under v1")
	want["c.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)

	expireEntry(t, p)
	res = requireCacheCycle(t, p)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.True(t, res.NoChanges, "the entry is re-validated")
	assert.Equal(t, files, recordedFiles(t, p, v1), "listed again as it was recorded")

	pruneWriter(t, e, p, 1)
	var kept []string
	for _, k := range e.keysUnder(t, p.prefix, v1) {
		if !isManifestObjectKey(k) {
			kept = append(kept, k)
		}
	}
	require.NotEmpty(t, kept)
	deleteKeys(t, e, kept[0])
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges)
	assert.Contains(t, res.ParentWarning, "its manifest is gone")
	assertFullVersion(t, e, p, 2, want)
}

// TestRunOneSync_TheRecordDropsItsCountWhenTheVersionGainedAChunk (#1801):
// a version stored otherwise than as recorded, as a second balance whose
// vacated chunks weren't deleted leaves it, may hold a chunk of files the
// dataset no longer reads, which a prune removes. So the re-validation of an
// expired entry that lists it again records no count, and after the prune
// the version is left to #1643's rule: no false loss.
func TestRunOneSync_TheRecordDropsItsCountWhenTheVersionGainedAChunk(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	require.Equal(t, 2, recordedFiles(t, p, v1))
	want["c.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)

	chunk := balanceChunks(t, e, p.prefix, v1)[0]
	extra := chunk[:strings.LastIndex(chunk, "chunk-rebalance-")] + "chunk-rebalance-99.tar.zst"
	e.putObject(t, extra, "cargoship-test 1801: a balance chunk stored since v1 was recorded")
	expireEntry(t, p)
	res = requireCacheCycle(t, p)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.True(t, res.NoChanges, "the entry is re-validated")
	assert.Zero(t, recordedFiles(t, p, v1), "v1 isn't stored as it was recorded")

	pruneWriter(t, e, p, 1)
	assertDatasetRestores(t, e, p.prefix, want)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges, "the dataset restores")
	assert.Empty(t, res.ParentWarning)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")
}
