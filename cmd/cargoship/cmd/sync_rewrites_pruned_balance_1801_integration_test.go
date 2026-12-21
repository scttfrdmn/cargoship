//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nextListedSecond waits until S3's clock and this machine's are both in a
// later second than either reads now. S3 lists an object's time to the
// second, so an object stored after it lists as stored after every object
// stored, or entry recorded, before. The emulator's clock is not this one:
// it can fall behind it over a long run (#2604).
func nextListedSecond(t *testing.T) {
	t.Helper()
	newS3Clock(t).nextSecond(t)
}

// goneKeys returns those of keys no longer stored under upload id.
func goneKeys(t *testing.T, e *uploadEmulator, prefix, id string, keys []string) []string {
	t.Helper()
	stored := e.keysUnder(t, prefix, id)
	var gone []string
	for _, k := range keys {
		if !slices.Contains(stored, k) {
			gone = append(gone, k)
		}
	}
	return gone
}

// stripRecordTimes removes the S3 time from every version the writer's
// record of rewritten versions names, as a record written before #1847's
// round 2 has none.
func stripRecordTimes(t *testing.T, p syncRunParams) {
	t.Helper()
	path := rewritesRecordPath(t, p)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var f map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &f))
	var rs []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(f["rewrites"], &rs))
	for _, r := range rs {
		delete(r, "listed")
	}
	f["rewrites"], err = json.Marshal(rs)
	require.NoError(t, err)
	data, err = json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// TestRunOneSync_ABalanceOfTheCompactedVersionIsNoLoss pins #1847's review,
// the reviewer's repro. v1, as a balance rewrote it, was recorded with the
// count of files the dataset read from under it. v2 added c.dat, and `dataset
// prune --keep-last 1` removed v1's manifest and compacted v2, keeping v1's
// objects. A balance of v2 then moved one of v1's chunks into v2's root, and
// the dataset still restored. The next cycle found that chunk gone from v1's
// root while the dataset still read as many files from under it, warned that
// it was lost, and uploaded a full version. The balance's chunk under v2's
// root, which the cache doesn't name, was stored after v1 was recorded: a
// balance ran since, so v1 is left to #1643's rule, with no warning.
func TestRunOneSync_ABalanceOfTheCompactedVersionIsNoLoss(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, v1, want, kept := prunedBalancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	require.Empty(t, res.ParentWarning)

	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 1)
	v2 := vs[0].UploadID
	// The first balance may move v2's own chunk: balance until one moved
	// v1's. #2629: v2 is made imbalanced first, so the balance moves a.dat
	// and c.dat, and b.dat stays under v1's root.
	var moved []string
	for i := 0; i < 4 && len(moved) == 0; i++ {
		e.reimbalance(t, p.prefix, v2, map[string]int{"a.dat": 0, "b.dat": 1, "c.dat": 0})
		out, err := e.balance(t, p.prefix, v2, nil, "--execute", "--yes", "--threshold", "1")
		require.NoError(t, err, out)
		moved = goneKeys(t, e, p.prefix, v1, kept)
	}
	require.NotEmpty(t, moved, "a balance moved a chunk of v1's")
	require.Less(t, len(moved), len(kept), "v1's root still holds an object, so #1643 sees it stored")
	require.NotEmpty(t, balanceChunks(t, e, p.prefix, v2), "into v2's root")
	assertDatasetRestores(t, e, p.prefix, want)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges, "nothing is lost: a balance moved the chunk")
	assert.NotContains(t, res.ParentWarning, "upload "+v1)
	assert.NotContains(t, res.ParentWarning, "its manifest is gone")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")
	assert.NotContains(t, recordedRewrites(t, p), v1, "v1 is left to #1643's rule")
	assertDatasetRestores(t, e, p.prefix, want)
}

// twiceBalancedPrunedWriter is balancedWriter with v1 recorded, v2 adding
// c.dat and d.dat on it, a balance of v2 a second or more after v1's, v2
// recorded too, v3 adding e.dat, and a `dataset prune --keep-last 1` that
// removed v1's and v2's manifests and compacted v3. Each recorded version
// kept every object, since the dataset still reads all its files. It
// returns v2 and v2's balance chunks.
func twiceBalancedPrunedWriter(t *testing.T, e *uploadEmulator) (p syncRunParams, v1, v2 string, want map[string]string,
	chunks []string) {
	t.Helper()
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	for _, name := range []string{"c.dat", "d.dat"} {
		want[name] = randomText(t, 5<<20+1<<19)
		touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
	}
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v2 = res.Result.UploadID

	nextListedSecond(t) // v2's balance lists as stored after v1's
	out, err := e.balance(t, p.prefix, v2, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated v2's chunk:\n%s", out)
	chunks = balanceChunks(t, e, p.prefix, v2)
	require.NotEmpty(t, chunks)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	require.ElementsMatch(t, []string{v1, v2}, recordedRewrites(t, p))

	want["e.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "e.dat", want["e.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	pruneWriter(t, e, p, 1)
	assertDatasetRestores(t, e, p.prefix, want)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1)
	require.Empty(t, goneKeys(t, e, p.prefix, v2, chunks), "the prune kept v2's chunks")

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.True(t, res.NoChanges, "nothing is lost yet")
	require.Empty(t, res.ParentWarning)
	return p, v1, v2, want, chunks
}

// TestRunOneSync_ALossAfterAnOlderBalanceIsStillSeen (#1847 review round 2):
// only a balance chunk stored since a version was recorded says a balance
// may have moved its objects. v1's balance chunks, under a root the dataset
// reads and which the cache doesn't name, were stored before v2 was
// recorded, so when an object of v2's is then removed outside CargoShip, the
// loss is still seen.
func TestRunOneSync_ALossAfterAnOlderBalanceIsStillSeen(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v2, want, chunks := twiceBalancedPrunedWriter(t, e)

	deleteKeys(t, e, chunks[0])
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "the dataset reads the object that is gone")
	assert.Contains(t, res.ParentWarning, "upload "+v2+", a version this writer found rewritten since it cached it")
	assert.Contains(t, res.ParentWarning, chunks[0])
	assert.Contains(t, res.ParentWarning, "its manifest is gone")
	assertFullVersion(t, e, p, 2, want)
}

// TestRunOneSync_ARecordWithoutItsTimeDoesntTakeARecordedChunkForNew (#1847
// review rounds 2 and 3): a record written before it saved an S3 time can't
// tell an older balance from one since, so any balance chunk under a root
// the dataset reads that the cache doesn't name stands the check down, as
// main's rule did (TestSyncParent_BalancedSince), unless a record lists it,
// since it was stored when that version was recorded. v1's balance chunks
// are v1's record's, so when an object of v2's is removed outside
// CargoShip, the loss is seen without the times too. In round 2 this cycle
// took v1's chunks for a balance since: no changes, no warning, and v2 left
// out of the record, on a dataset that didn't restore.
func TestRunOneSync_ARecordWithoutItsTimeDoesntTakeARecordedChunkForNew(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v2, want, chunks := twiceBalancedPrunedWriter(t, e)

	stripRecordTimes(t, p)
	deleteKeys(t, e, chunks[0])
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "v1's balance chunks are v1's record's: the dataset reads the object that is gone")
	assert.Contains(t, res.ParentWarning, "upload "+v2+", a version this writer found rewritten since it cached it")
	assert.Contains(t, res.ParentWarning, chunks[0])
	assert.Contains(t, res.ParentWarning, "its manifest is gone")
	assertFullVersion(t, e, p, 2, want)
}
