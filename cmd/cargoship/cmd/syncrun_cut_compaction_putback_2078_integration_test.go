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

// cutCompactionWarning2078 is the clause of the warning of a full version
// for a compaction the chain was cut at whose manifest was written over.
const cutCompactionWarning2078 = "as a `dataset prune` compacted it, no longer holds the manifest this writer " +
	"recorded of the compaction"

// cutHead2078 is compactedHead2074's writer after a cycle within the entry's
// age, which found v2 gone and cut the chain at v3, the head, which the
// prune compacted. key is v3's manifest key.
func cutHead2078(t *testing.T, e *uploadEmulator) (p syncRunParams, want map[string]string, v3, key string) {
	t.Helper()
	p, want, v3, key = compactedHead2074(t, e, false)
	res := requireCacheCycle(t, p)
	require.True(t, res.NoChanges)
	require.Empty(t, heartbeatWarning(res))
	require.Equal(t, []string{v3}, entryChain(t, p), "the cycle cut the chain at the compaction")
	return p, want, v3, key
}

// cutBelowHead2078 is keptCompaction2051's writer, with balanced as it
// gives, after v4 replaced b.dat and c.dat, v2 was deleted with
// --allow-dependents, and a cycle within the entry's age found v2 gone and
// cut the chain at v3, below the head, which the prune compacted. key is
// v3's manifest key.
func cutBelowHead2078(t *testing.T, e *uploadEmulator, balanced bool) (p syncRunParams, want map[string]string,
	v3, key string) {
	t.Helper()
	return cutBelowHeadReplacing2078(t, e, balanced, "b.dat", "c.dat")
}

// cutBelowHeadReplacing2078 is cutBelowHead2078 with v4 replacing the files
// replace names, of b.dat and c.dat, v3's: with one of them left, the
// dataset still reads a file from v3.
func cutBelowHeadReplacing2078(t *testing.T, e *uploadEmulator, balanced bool, replace ...string) (p syncRunParams,
	want map[string]string, v3, key string) {
	t.Helper()
	ctx := context.Background()
	var v2 string
	p, want, v2, v3, key = keptCompaction2051(t, e, balanced)
	for _, name := range replace {
		want[name] = randomText(t, 5<<20+1<<19)
		touchFile(t, p.sourcePath, name, want[name], time.Now().Add(-time.Hour))
	}
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v4 := res.Result.UploadID
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.NoError(t, err, out)
	require.Empty(t, e.keysUnder(t, p.prefix, v2))
	res = requireCacheCycle(t, p)
	require.True(t, res.NoChanges)
	require.Empty(t, heartbeatWarning(res))
	require.Equal(t, []string{v4, v3}, entryChain(t, p), "the cycle cut the chain at the compaction")
	assertDatasetRestores(t, e, p.prefix, want)
	return p, want, v3, key
}

// cutRows2078 are #2078's cases: the chain cut at a compaction of the head,
// or of a version below it, with or without a balance of it the writer
// recorded before the prune.
var cutRows2078 = []struct {
	name            string
	below, balanced bool
}{
	{"the head, compacted (row 1)", false, false},
	{"below the head (row 2)", true, false},
	{"below the head, balanced before the prune (row 3)", true, true},
}

// cut2078 sets up the row c of cutRows2078.
func cut2078(t *testing.T, e *uploadEmulator, below, balanced bool) (p syncRunParams, want map[string]string,
	v3, key string) {
	t.Helper()
	if below {
		return cutBelowHead2078(t, e, balanced)
	}
	return cutHead2078(t, e)
}

// TestRunOneSync_APutBackOverTheCompactionTheChainWasCutAtIsAFullVersion
// pins #2078. A write-only writer's cycle within its entry's age found a
// version a `dataset prune` removed gone, and cut the chain the entry
// records at the version the prune compacted, which builds on nothing. The
// backup the prune keeps beside the compaction was then stored over it, as
// prune's failed undo leaves it: a manifest that builds on the versions the
// prune removed. Once cut, the chain check lists nothing of the chain, so
// every cycle after built on a dataset that didn't restore ("fetch ancestor
// … NoSuchKey"), with no warning. Of the head, and of a version below it
// with no balance, the cut recorded the stamp of the manifest the prune
// backed up, so the expiry took the put-back for the manifest stamped and
// refreshed: it never healed. The cycle after the put-back uploads a full
// version, which restores. With nothing put back, the cycles after the cut,
// and its expiry, build on the dataset.
func TestRunOneSync_APutBackOverTheCompactionTheChainWasCutAtIsAFullVersion(t *testing.T) {
	for _, c := range cutRows2078 {
		for _, putBack := range []bool{true, false} {
			name := c.name + ", nothing put back"
			if putBack {
				name = c.name + ", put back"
			}
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				ctx := context.Background()
				p, want, v3, key := cut2078(t, e, c.below, c.balanced)
				if putBack {
					e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
				}
				n := len(deletionTestVersions(t, e, p.prefix))
				res, err := runOneSync(ctx, p)
				require.NoError(t, err)
				w := heartbeatWarning(res)
				t.Logf("warning: %s; note: %s", w, res.CacheNote)
				if putBack {
					assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the put-back builds on the versions removed")
					assert.Contains(t, w, "upload "+v3)
					assert.Contains(t, w, cutCompactionWarning2078)
					assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
					if t.Failed() {
						t.FailNow()
					}
					assertDatasetRestores(t, e, p.prefix, want)
					return
				}
				assert.True(t, res.NoChanges)
				assert.Empty(t, w)
				expireEntry(t, p)
				res, err = runOneSync(ctx, p)
				require.NoError(t, err)
				t.Logf("expiry: warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
				assert.True(t, res.NoChanges, "the expiry refreshes")
				assert.Empty(t, heartbeatWarning(res))
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no full version")
				assertDatasetRestores(t, e, p.prefix, want)
			})
		}
	}
}

// TestRunOneSync_AnExpiryAfterACutAtABalancedCompactionIsRefreshed pins
// #2078's row 4. A cycle within the entry's age cut the chain at v3, below
// the head, which a balance the writer recorded rewrote before a `dataset
// prune` compacted it. The cut recorded the entry's stamp of v3, from before
// the balance, so the next expiry found v3's manifest, the compaction, not
// the one stamped, and uploaded a full version, warning that it "has been
// replaced", with nothing written over it. The cut records the compaction's
// stamp: the expiry refreshes.
func TestRunOneSync_AnExpiryAfterACutAtABalancedCompactionIsRefreshed(t *testing.T) {
	e := newUploadEmulator(t)
	p, want, _, _ := cutBelowHead2078(t, e, true)
	n := len(deletionTestVersions(t, e, p.prefix))
	expireEntry(t, p)
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.True(t, res.NoChanges, "nothing was written over the compaction: the expiry refreshes")
	assert.Empty(t, heartbeatWarning(res))
	assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no full version")
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_AnExpiryAfterAPutBackOverTheCompactionTheChainWasCutAtIsAFullVersion
// pins #2078 at the expiry. The backup was put back over the compaction the
// chain was cut at, and the entry expired before any cycle saw it. Of the
// head, and of a version below it with no balance, the cut recorded the stamp
// of the manifest the prune backed up, which the put-back is, so the expiry
// took it for the manifest stamped, and refreshed a dataset that didn't
// restore, at every expiry after too. The cut records the compaction's
// stamp: the expiry uploads a full version, which restores.
func TestRunOneSync_AnExpiryAfterAPutBackOverTheCompactionTheChainWasCutAtIsAFullVersion(t *testing.T) {
	for _, c := range cutRows2078 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v3, key := cut2078(t, e, c.below, c.balanced)
			e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
			n := len(deletionTestVersions(t, e, p.prefix))
			expireEntry(t, p)
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			requireFullVersionOver(t, e, p, res, v3, want)
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
		})
	}
}
