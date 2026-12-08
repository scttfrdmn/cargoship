//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// twoVersionsWriter1976 is a write-only writer with v1, of a.dat and b.dat
// packed into chunks, and v2, which replaces b.dat. The dataset reads a.dat
// from under v1's root.
func twoVersionsWriter1976(t *testing.T, e *uploadEmulator) (p syncRunParams, src, v1, v2 string,
	want map[string]string) {
	t.Helper()
	ctx := context.Background()
	want = map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src = writeSourceTree(t, want)
	p = fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 = first.Result.UploadID
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	return p, src, v1, res.Result.UploadID, want
}

// deleteAllowingDependents runs `cargoship delete --allow-dependents` of
// upload id under p's prefix.
func deleteAllowingDependents(t *testing.T, e *uploadEmulator, p syncRunParams, id string) {
	t.Helper()
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+id, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.NoError(t, err, out)
	require.Empty(t, e.keysUnder(t, p.prefix, id))
}

// assertTakenForADelete checks that res is the cycle after a delete of
// upload id, a version the cached dataset reads files from: it warned as
// #1643 warns, and uploaded a full version, the nth.
func assertTakenForADelete(t *testing.T, e *uploadEmulator, p syncRunParams, res *syncRunResult, id string, n int,
	want map[string]string) {
	t.Helper()
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "the dataset as cached reads files from a version that was deleted")
	assert.Contains(t, res.ParentWarning, "reads files from upload "+id+", which is no longer in")
	assert.NotContains(t, res.ParentWarning, "takes it for emptied by that balance")
	assertFullVersion(t, e, p, n, want)
}

// TestRunOneSync_AnOrphanBalanceChunkHidesNoDelete pins #1976's review M1,
// the reviewer's repro. A balance chunk that no manifest follows, as an
// interrupted `cargoship balance --execute` leaves one, or one still running,
// was taken for a balance since the entry, and a real `delete
// --allow-dependents` of v1 for one that emptied v1's root: every cycle after
// chained on with no warning, the entry recorded v1 as emptied for good, and
// the dataset didn't restore ("fetch ancestor … NoSuchKey"). A balance stores
// its manifest after its chunks, and nothing but a delete or a prune removes
// a version's manifest. The delete is seen.
func TestRunOneSync_AnOrphanBalanceChunkHidesNoDelete(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1, v2, want := twoVersionsWriter1976(t, e)
	e.putObject(t, p.prefix+"/uploads/"+v2+"/shard-1/chunk-rebalance-9.tar.zst", "cargoship-test 1976 orphan")
	deleteAllowingDependents(t, e, p, v1)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assertTakenForADelete(t, e, p, res, v1, 2, want)
}

// TestRunOneSync_AFinishedBalanceOfAnUnprunedDatasetHidesNoDelete pins
// #1976's review M1, item 3: a finished balance of a version the dataset
// reads, since the entry, and then a delete of v1. Only a delete or a
// `dataset prune` removes a version's manifest, and a prune that does keeps
// a .pre-compact.bak of the version it compacted. With none under a root the
// dataset reads, no prune removed v1's manifest: the empty root is a delete.
func TestRunOneSync_AFinishedBalanceOfAnUnprunedDatasetHidesNoDelete(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1, v2, want := twoVersionsWriter1976(t, e)
	out, err := e.balance(t, p.prefix, v2, nil, "--execute", "--yes", "--threshold", "1")
	require.NoError(t, err, out)
	require.NotEmpty(t, balanceChunks(t, e, p.prefix, v2), "the balance stored chunks of its own:\n%s", out)
	deleteAllowingDependents(t, e, p, v1)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assertTakenForADelete(t, e, p, res, v1, 2, want)
}

// prunedThreeVersions1976 is twoVersionsWriter1976 with v3, which adds
// c.dat, and a `dataset prune --keep-last 2` that removed v1's manifest and
// compacted v2, beside its .pre-compact.bak. v1's root keeps a.dat's chunk,
// and the cycle after the prune finds nothing changed.
func prunedThreeVersions1976(t *testing.T, e *uploadEmulator) (p syncRunParams, src, v1, v2 string,
	want map[string]string) {
	t.Helper()
	ctx := context.Background()
	p, src, v1, v2, want = twoVersionsWriter1976(t, e)
	want["c.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	pruneWriter(t, e, p, 2)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	require.NotEmpty(t, e.keysUnder(t, p.prefix, v1), "the prune kept a.dat's chunk")
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	require.Empty(t, res.ParentWarning)
	return p, src, v1, v2, want
}

// TestRunOneSync_AnOrphanBalanceChunkInAPrunedDatasetHidesNoLoss pins
// #1976's review M1, item 1, where a prune did remove v1's manifest. A
// balance chunk counts only when its version's manifest is listed as
// written at its time or after, as a balance writes it after its chunks. An
// orphan stored after the compaction's manifest has none after it, so when
// what the prune kept of v1 is then removed, the cycle takes it for gone.
func TestRunOneSync_AnOrphanBalanceChunkInAPrunedDatasetHidesNoLoss(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1, v2, want := prunedThreeVersions1976(t, e)
	nextListedSecond(t) // the orphan lists as stored after v2's compacted manifest
	e.putObject(t, p.prefix+"/uploads/"+v2+"/shard-1/chunk-rebalance-9.tar.zst", "cargoship-test 1976 orphan")
	deleteKeys(t, e, e.keysUnder(t, p.prefix, v1)...)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assertTakenForADelete(t, e, p, res, v1, 3, want)
}

// TestRunOneSync_ADeleteAfterAnOlderBalanceOfAPrunedDatasetIsStillSeen
// (#1861, #1976 review M1): in a dataset a prune compacted, only a balance
// chunk stored since the entry says a balance may have emptied a root. v2's
// balance chunks were stored before the entry, so a `delete
// --allow-dependents` of v3 is seen.
func TestRunOneSync_ADeleteAfterAnOlderBalanceOfAPrunedDatasetIsStillSeen(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := emptiedRootWriter(t, e, true)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	v3 := vs[1].UploadID
	nextListedSecond(t) // the entry saved below lists as stored after the balance
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	assertNotTakenForADelete(t, res.ParentWarning, v1)
	deleteAllowingDependents(t, e, p, v3)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assertTakenForADelete(t, e, p, res, v3, 3, want)
}

// TestRunOneSync_ABalanceOfACompactedVersionTheDatasetDoesntReadIsNoDelete
// pins #1976's review L1. v3 replaced b.dat again, so the dataset reads
// nothing of v2's own, and a prune removed v1's manifest and compacted v2,
// which still names a.dat's chunk under v1. A balance of v2 moved that chunk
// into v2's root, so v1's root is empty, and the balance's chunk is under a
// root the cached dataset doesn't read. The check lists the roots of the
// entry's chain too, so it isn't taken for a delete.
func TestRunOneSync_ABalanceOfACompactedVersionTheDatasetDoesntReadIsNoDelete(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, v2, want := twoVersionsWriter1976(t, e)
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	pruneWriter(t, e, p, 2)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	for i := 0; i < 4 && len(e.keysUnder(t, p.prefix, v1)) > 0; i++ {
		out, err := e.balance(t, p.prefix, v2, nil, "--execute", "--yes", "--threshold", "1")
		require.NoError(t, err, out)
	}
	require.Empty(t, e.keysUnder(t, p.prefix, v1), "a balance of v2 moved v1's last chunk into v2's root")
	assertDatasetRestores(t, e, p.prefix, want)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges)
	assertNotTakenForADelete(t, res.ParentWarning, v1)
	assertEmptiedNoted(t, p, res.ParentWarning, v1, v2)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "no full version")
}

// TestRunOneSync_AnEmptiedJudgmentEndsWhenTheEntryExpires (#1976 review M1,
// item 4): the entry keeps a version judged emptied by a balance until a
// full version, or until it expires. Its re-validation then lists every
// object it names, finds the version's gone, and the cycle uploads a full
// version, as the docs say.
func TestRunOneSync_AnEmptiedJudgmentEndsWhenTheEntryExpires(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := emptiedRootWriter(t, e, false)
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	assertNotTakenForADelete(t, res.ParentWarning, v1)
	_, rec, err := p.manifestCache.LoadRecorded(cacheKeyFor(p), 0)
	require.NoError(t, err)
	require.Equal(t, []string{v1}, rec.Emptied, "the entry records the judgment")
	n := len(deletionTestVersions(t, e, p.prefix))

	expireEntry(t, p)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s; cache note: %s", heartbeatWarning(res), res.CacheNote)
	require.False(t, res.NoChanges)
	assertFullVersion(t, e, p, n+1, want)
}

// assertEmptiedNoted checks that warning, the heartbeat warning of the cycle
// that judged upload id emptied by a balance, says so (#1976 review M1,
// item 2): it names id and the balance chunk under upload root it took for
// the proof, and what to run if id was deleted.
func assertEmptiedNoted(t *testing.T, p syncRunParams, warning, id, root string) {
	t.Helper()
	assert.Contains(t, warning, "upload "+id+", a version the dataset this source's manifest cache builds on reads "+
		"files from, has nothing left under its uploads/"+id+"/")
	assert.Contains(t, warning, p.prefix+"/uploads/"+root+"/shard-")
	assert.Contains(t, warning, "/chunk-rebalance-")
	assert.Contains(t, warning, "takes it for emptied by that balance")
	assert.Contains(t, warning, "If it was deleted")
	assert.Contains(t, warning, "cargoship verify --deep")
	assert.Contains(t, warning, "cargoship sync --force")
}
