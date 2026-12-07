//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunOneSync_AnExpiryAfterABalanceOfAReplacedVersionIsRefreshed pins
// #1843's review round 3 (I1), the reviewer's repro. v1 stored a.dat to
// d.dat in shard-0/chunk-0, and v2 changed all four, so the entry, the
// dataset as of v2, names none of v1's objects: the merged chain keeps only
// the chunks a file it keeps is in. A balance of v1 then moved three files
// and kept chunk-0. Its rewrite of v1's manifest was judged by the objects
// under v1's root the entry doesn't name, and chunk-0, which v1 itself
// stored, isn't named as a balance names its chunks, so v1 was judged
// replaced: the expiry uploaded a full version, warning that its manifest
// "has been replaced". Main refreshed the entry. A version's own chunks are
// no evidence of a replacement.
func TestRunOneSync_AnExpiryAfterABalanceOfAReplacedVersionIsRefreshed(t *testing.T) {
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
	for name := range want {
		want[name] = randomText(t, 5<<20+1<<19)
		touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
	}
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)

	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.NotEmpty(t, balanceChunks(t, e, p.prefix, v1), "the balance stored chunks of its own:\n%s", out)
	require.Contains(t, e.keysUnder(t, p.prefix, v1), p.prefix+"/uploads/"+v1+"/shard-0/chunk-0.tar.zst",
		"the balance kept v1's chunk:\n%s", out)
	assertDatasetRestores(t, e, p.prefix, want)
	expireEntry(t, p)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.Empty(t, heartbeatWarning(res))
	assert.Equal(t, deltaSourceCache, res.DeltaSource, "a balance rewrote v1: the entry is refreshed")
	assert.True(t, res.NoChanges)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "no full version")
}
