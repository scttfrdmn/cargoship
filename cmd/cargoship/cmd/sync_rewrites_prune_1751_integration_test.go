//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedRewrites returns the upload IDs the writer's record of rewritten
// versions lists, in order.
func recordedRewrites(t *testing.T, p syncRunParams) []string {
	t.Helper()
	rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	require.NoError(t, err)
	ids := make([]string, len(rs))
	for i, r := range rs {
		ids[i] = r.UploadID
	}
	return ids
}

// pruneWriter runs `dataset prune --keep-last n --force` on the writer's
// dataset, with the operator's full access.
func pruneWriter(t *testing.T, e *uploadEmulator, p syncRunParams, n int) {
	t.Helper()
	vs := deletionTestVersions(t, e, p.prefix)
	require.NotEmpty(t, vs)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+p.prefix, "--dataset-id", vs[0].DatasetID,
		"--keep-last", strconv.Itoa(n), "--force", "--region", testRegion)
	require.NoError(t, err, out)
}

// TestRunOneSync_APrunedRewrittenVersionIsDropped pins item 1 of #1758's
// round-5 review, the reviewer's repro. A cycle built on v1 as a balance
// rewrote it, and recorded what it listed of v1. v2 and v3 replaced both of
// v1's files, and a routine `dataset prune --keep-last 2` removed v1 and
// compacted v2. The next cycle checked the record, found v1's manifest gone,
// counted every object it had listed as lost, and uploaded every file again
// with a warning that v1 was missing its data and that the dataset chained
// through it. Nothing did. A version the cached dataset no longer reads
// anything under is dropped from the record without a word.
func TestRunOneSync_APrunedRewrittenVersionIsDropped(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	require.Equal(t, []string{v1}, recordedRewrites(t, p))
	for _, name := range []string{"a.dat", "b.dat"} {
		want[name] = randomText(t, 5<<20+1<<19) // chunked, as v1 is, so prune compacts the chain
		touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		require.False(t, res.NoChanges)
	}
	pruneWriter(t, e, p, 2)
	assertDatasetRestores(t, e, p.prefix, want)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges, "nothing changed, and the dataset restores")
	assert.Empty(t, res.ParentWarning)
	assert.Empty(t, recordedRewrites(t, p), "v1 is out of the dataset, so out of the record")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "no full version")
}

// TestRunOneSync_ARewrittenVersionNoLongerReadIsDropped pins item 1(a) of
// #1758's round-5 review with v1's manifest still stored: v2 and v3
// replaced both of v1's files, and v1's balance chunks were removed since
// (a version the dataset no longer reads from). The next cycle counted them
// lost, though nothing it builds on reads them, and uploaded every file
// again. The record keeps a version only while the cached dataset reads
// something under it, and drops the rest without a word.
func TestRunOneSync_ARewrittenVersionNoLongerReadIsDropped(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	for _, name := range []string{"a.dat", "b.dat"} {
		want[name] = randomText(t, 5<<20+1<<19) // chunked, as v1 is, so prune compacts the chain
		touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		require.False(t, res.NoChanges)
	}
	deleteKeys(t, e, balanceChunks(t, e, p.prefix, v1)...)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges, "the dataset reads nothing of v1")
	assert.Empty(t, res.ParentWarning)
	assert.Empty(t, recordedRewrites(t, p), "the record drops v1")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 3, "no full version")
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_APrunedRewrittenVersionStillReadIsLeftToTheGoneRule pins
// item 1(b) of #1758's round-5 review. v2 replaced b.dat, so the dataset
// still reads a.dat from v1, the version a balance rewrote. `dataset prune
// --keep-last 1` removed v1's manifest and compacted v2, keeping the v1
// chunk that holds a.dat. The writer can't tell which of v1's objects
// compaction kept, so a missing manifest isn't lost data: the cycle built
// on v2 goes ahead. Whether v1's data is gone is #1643's call, made by
// whether v1 holds any object, and once it holds none the cycle uploads a
// full version with #1643's warning.
func TestRunOneSync_APrunedRewrittenVersionStillReadIsLeftToTheGoneRule(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	want["b.dat"] = randomText(t, 5<<20+1<<19) // chunked, as v1 is, so prune compacts the chain
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	pruneWriter(t, e, p, 1)
	assertDatasetRestores(t, e, p.prefix, want)
	require.NotEmpty(t, e.keysUnder(t, p.prefix, v1), "prune keeps the v1 chunk v2 reads")

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges, "a.dat's chunk is stored, under v1's root")
	assert.Empty(t, res.ParentWarning)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")

	deleteKeys(t, e, e.keysUnder(t, p.prefix, v1)...)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "v1 holds nothing now, and the dataset reads a.dat from it")
	assert.Contains(t, res.ParentWarning, "reads files from upload "+v1+", which is no longer", "#1643's rule")
	assert.NotContains(t, res.ParentWarning, "rewritten since it cached it")
	assertFullVersion(t, e, p, 2, want)
}

// TestRunOneSync_TheRecordHoldsOneEntryPerVersion pins nit 2 of #1758's
// round-5 review: each cycle that finds the parent rewritten records what it
// listed of it, in place of what an earlier cycle listed. Each entry costs a
// listing every cycle, and only a full version clears the record.
func TestRunOneSync_TheRecordHoldsOneEntryPerVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, _ := balancedWriter(t, e)
	for range 3 {
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.True(t, res.NoChanges)
		assert.Equal(t, []string{v1}, recordedRewrites(t, p), "one entry for v1")
	}
	touchFile(t, src, "b.dat", "cargoship-test 1758 b.dat, version 2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	assert.Equal(t, []string{v1}, recordedRewrites(t, p), "still one entry for v1")
}

// TestRunOneSync_ARecordThatCantBeClearedIsLoud pins nit 3 of #1758's
// round-5 review. A record that can't be read makes each cycle upload a
// full version, and a full version clears the record. One that can't be
// cleared either, as a directory at its path can't, made every cycle a full
// version, and the failed clear only reached a log line. The heartbeat's
// warning now says so, and names the path.
func TestRunOneSync_ARecordThatCantBeClearedIsLoud(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, _, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	path := rewritesRecordPath(t, p)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.MkdirAll(filepath.Join(path, "stuck"), 0o700))

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	t.Logf("cache note: %s", res.CacheNote)
	require.False(t, res.NoChanges, "a record that can't be read can't vouch for v1")
	assertFullVersion(t, e, p, 2, want)
	assert.Contains(t, res.ParentWarning, "can't be used")
	assert.Contains(t, res.ParentWarning, "couldn't be cleared", "the failed clear is in the heartbeat")
	assert.Contains(t, res.ParentWarning, path, "naming the path")
}
