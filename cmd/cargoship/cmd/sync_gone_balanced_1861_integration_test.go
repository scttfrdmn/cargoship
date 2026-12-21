//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// emptiedRootWriter is #1861's repro. balancedWriter's v1, whose balance
// stored a.dat and b.dat in chunk-rebalance-N chunks of their own, is built
// on by a cycle that records it, and v2 replaces b.dat. With older, v3 adds
// c.dat on v2. A `dataset prune` then removes v1's manifest and compacts v2,
// so v1's root keeps only a.dat's chunk, and balances of v2 run until one
// moved that chunk into v2's root, which leaves v1's root empty. The dataset
// restores. The cached dataset still reads a.dat from v1's root, and nothing
// is left under it.
func emptiedRootWriter(t *testing.T, e *uploadEmulator, older bool) (p syncRunParams, src, v1 string,
	want map[string]string) {
	t.Helper()
	ctx := context.Background()
	p, src, v1, want = balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v2 := res.Result.UploadID
	keep := 1
	if older {
		want["c.dat"] = randomText(t, 5<<20+1<<19)
		touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		require.False(t, res.NoChanges)
		keep = 2 // v2 is compacted, under v3
	}
	pruneWriter(t, e, p, keep)
	require.Len(t, deletionTestVersions(t, e, p.prefix), keep)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "v1's root still holds a.dat's chunk")
	require.Empty(t, res.ParentWarning)

	// Which chunk a balance moves depends on the shard layout: balance until
	// v1's root is empty. #1976 review round 3: a balance chunk in the
	// second of v2's backup isn't taken for one, so they list after it.
	// #2629: v2 is made imbalanced again first, so each balance moves files.
	nextListedSecond(t)
	for i := 0; i < 4 && len(e.keysUnder(t, p.prefix, v1)) > 0; i++ {
		e.reimbalance(t, p.prefix, v2, nil)
		out, err := e.balance(t, p.prefix, v2, nil, "--execute", "--yes", "--threshold", "1")
		require.NoError(t, err, out)
	}
	require.Empty(t, e.keysUnder(t, p.prefix, v1), "a balance of v2 moved v1's last chunk into v2's root")
	require.NotEmpty(t, balanceChunks(t, e, p.prefix, v2))
	assertDatasetRestores(t, e, p.prefix, want)
	return p, src, v1, want
}

// TestRunOneSync_ABalanceThatEmptiesAPrunedVersionsRootIsNoDelete pins
// #1861, the issue's repro. A balance of the version a prune compacted moved
// every chunk left under the pruned version's root into its own, and the
// dataset still restored. #1643's check, which asks only whether anything is
// left under each version the cached dataset reads, took the pruned version
// for deleted: the next cycle warned that it was, "as `cargoship delete
// --allow-dependents` deletes a version others build on", and uploaded a full
// version. A balance chunk the cache doesn't name, stored since the entry,
// says a balance ran since, so the empty root isn't taken for a delete. The
// writer remembers that it judged it so: the cycle after one that saved the
// entry again, and one after the dataset stopped reading from the balanced
// version, didn't see the balance's chunk as new, or at all, and took the
// root for deleted again.
func TestRunOneSync_ABalanceThatEmptiesAPrunedVersionsRootIsNoDelete(t *testing.T) {
	for _, tc := range []struct {
		name      string
		older     bool
		chainless bool
	}{
		{name: "a balance of the version the entry builds on"},
		{name: "a balance of a version under it", older: true},
		// #1976 review: the roots the dataset reads are listed even when the
		// entry's chain doesn't name them, as an entry with none doesn't,
		// and as one whose chain the re-validation of its expiry ended at
		// the version a prune compacted (throughCompaction) doesn't.
		{name: "a balance of a version under it, an entry without its chain", older: true, chainless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, src, v1, want := emptiedRootWriter(t, e, tc.older)
			if tc.chainless {
				dropEntryChain(t, p)
			}
			vs := deletionTestVersions(t, e, p.prefix)
			n, v2 := len(vs), vs[0].UploadID

			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("parent warning: %s", res.ParentWarning)
			assert.True(t, res.NoChanges, "nothing was deleted: a balance moved v1's last chunk")
			// A balance that moved a chunk of v2's own is said, as #1751 says it.
			assertNotTakenForADelete(t, res.ParentWarning, v1)
			assertEmptiedNoted(t, p, res.ParentWarning, v1, v2) // #1976 review M1, item 2
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no full version")

			// A version with changes saves the entry again. b.dat changes
			// once more, so the dataset no longer reads from v2's root,
			// where the balance's chunk is.
			want["b.dat"] = randomText(t, 5<<20+1<<19)
			touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("parent warning: %s", res.ParentWarning)
			require.False(t, res.NoChanges)
			assertNotTakenForADelete(t, res.ParentWarning, v1)
			vs = deletionTestVersions(t, e, p.prefix)
			require.Len(t, vs, n+1)
			assert.NotEmpty(t, vs[n].PreviousManifestID, "it chains on, not a full version")

			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("parent warning: %s", res.ParentWarning)
			assert.True(t, res.NoChanges, "the root a balance emptied is judged so once")
			assert.Empty(t, res.ParentWarning)
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1, "no full version")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// assertNotTakenForADelete checks that warning, a cycle's heartbeat warning,
// doesn't take upload v1, whose root a balance emptied, for deleted (#1861),
// as #1643 takes one: the cycle chains on. The note of the cycle that judges
// it emptied names it (assertEmptiedNoted).
func assertNotTakenForADelete(t *testing.T, warning, v1 string) {
	t.Helper()
	assert.NotContains(t, warning, "reads files from upload "+v1+", which is no longer in")
	assert.NotContains(t, warning, "no longer in")
	assert.NotContains(t, warning, "uploads every file again")
}

// TestRunOneSync_ADeleteAfterAnOlderBalanceIsStillSeen (#1861): only a
// balance chunk stored since the entry says that a balance may have emptied
// a version's root. v1's balance chunks, under a root the dataset reads and
// which the cache doesn't name, were stored before the entry, so when an
// operator deletes v2 with `delete --allow-dependents`, the delete is seen,
// and the cycle uploads a full version.
func TestRunOneSync_ADeleteAfterAnOlderBalanceIsStillSeen(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, _, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	nextListedSecond(t) // the entries saved below list as stored after v1's balance
	for _, name := range []string{"b.dat", "c.dat"} {
		want[name] = randomText(t, 5<<20+1<<19)
		touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		require.False(t, res.NoChanges)
	}
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	v2 := vs[1].UploadID
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.NoError(t, err, out)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "the cache says b.dat's new version is stored, but the version that stored it was deleted")
	assert.Contains(t, res.ParentWarning, "reads files from upload "+v2+", which is no longer in")
	assert.Contains(t, res.ParentWarning, "deleted, as `cargoship delete --allow-dependents` deletes a version")
	assertFullVersion(t, e, p, 3, want)
}

// TestRunOneSync_AnEntryWithoutItsTimeKeepsTheDeleteRule (#1861): an entry
// written before it kept an S3 time can't tell a balance since it from an
// older one. The writer remembers a root it judged emptied by a balance, so
// a wrong judgment would stand, and such an entry keeps #1643's rule: the
// empty root is taken for a delete, and the cycle uploads a full version,
// the safe way to be wrong, until a cycle saves the entry with its time.
func TestRunOneSync_AnEntryWithoutItsTimeKeepsTheDeleteRule(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1, want := emptiedRootWriter(t, e, false)
	stripEntryTime(t, p)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges)
	assert.Contains(t, res.ParentWarning, "reads files from upload "+v1+", which is no longer in")
	assertFullVersion(t, e, p, 2, want)
}

// stripEntryTime removes the S3 time from the writer's manifest cache
// entry, as an entry written before #1861 has none.
func stripEntryTime(t *testing.T, p syncRunParams) {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "one cache entry")
	data, err := os.ReadFile(entries[0])
	require.NoError(t, err)
	var f map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &f))
	require.Contains(t, f, "listed", "the entry records its time")
	delete(f, "listed")
	data, err = json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(entries[0], data, 0o600))
}
