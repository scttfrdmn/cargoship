//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_AManifestPutBackBeforeAPlainCycleIsAFullVersion pins #2005's
// review F1, the reviewer's repro: #1859's case 1 with a cycle between the
// put-back and the expiry, as an agent's cadence has it. Each cycle that
// built on v1 as the balance rewrote it recorded v1 again, with its
// manifests as listed, so the cycle after the put-back recorded the
// put-back's, and the next expiry refreshed over it: the dataset didn't
// restore (a HeadObject 404 on the vacated chunk). A record's manifests are
// never replaced by what a cycle lists now, and one listed that isn't among
// them, with no balance since, refuses the cached parent within the entry's
// age too: the cycle uploads a full version.
func TestRunOneSync_AManifestPutBackBeforeAPlainCycleIsAFullVersion(t *testing.T) {
	for _, c := range []struct {
		name    string
		expired bool // the cycles that record v1 re-validate an expired entry
	}{
		{"recorded at an expiry", true},
		{"recorded by a cycle within the entry's age", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, want, v1 := writeOnlyPackedWriter(t, e)
			key := p.prefix + "/uploads/" + v1 + "/" + manifest.ManifestFileNameGZ
			before := e.object(t, key)
			out, err := e.balance(t, p.prefix, v1, nil, "--execute")
			require.NoError(t, err, out)
			require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
			for i := range 2 {
				if c.expired {
					expireEntry(t, p)
				}
				res, err := runOneSync(ctx, p)
				require.NoError(t, err)
				require.Equal(t, deltaSourceCache, res.DeltaSource, "cycle %d: the balance rewrote v1: it is built on", i+1)
				require.True(t, res.NoChanges)
				require.Equal(t, []string{v1}, rewritesOf(t, p))
			}

			e.putObject(t, key, string(before))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("the cycle after the put-back: warning: %s; note: %s", w, res.CacheNote)
			require.Equal(t, manifest.SyncTypeFull, res.SyncType, "the manifest isn't the one recorded")
			assert.Contains(t, w, "upload "+v1+", a version this writer found rewritten since it cached it, and built "+
				"on, at ")
			assert.Contains(t, w, "has a manifest that isn't one this writer recorded of it then: "+key)
			assert.Contains(t, w, "uploads every file again as a full version of the dataset")
			assertDatasetRestores(t, e, p.prefix, want)
			assert.Empty(t, rewritesOf(t, p), "the full version clears the record")

			expireEntry(t, p)
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("the expiry after it: warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
			assert.True(t, res.NoChanges, "the full version is built on")
			assert.Empty(t, heartbeatWarning(res))
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// balancedSecondVersion is a write-only writer with v1, of a.dat and b.dat
// packed into a chunk, and v2, which replaces b.dat and adds c.dat, packed
// into a chunk of its own, which a `cargoship balance --execute` of v2 then
// vacated. The dataset reads a.dat from v1's root. before is v2's manifest
// as stored before the balance, which names the chunk it vacated.
func balancedSecondVersion(t *testing.T, e *uploadEmulator) (p syncRunParams, want map[string]string, v2 string,
	before []byte) {
	t.Helper()
	ctx := context.Background()
	p, want, _ = writeOnlyPackedWriter(t, e)
	src := p.sourcePath
	want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v2 = res.Result.UploadID
	before = e.object(t, p.prefix+"/uploads/"+v2+"/"+manifest.ManifestFileNameGZ)
	out, err := e.balance(t, p.prefix, v2, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated v2's chunk:\n%s", out)
	return p, want, v2, before
}

// assertBuiltOnCompacted checks that res, a cycle after a `dataset prune`
// compacted v2, the version a balance rewrote, built on it: the compaction's
// manifest isn't taken for one written over the balance's.
func assertBuiltOnCompacted(t *testing.T, e *uploadEmulator, p syncRunParams, res *syncRunResult, v2 string) {
	t.Helper()
	w := heartbeatWarning(res)
	t.Logf("warning: %s; note: %s", w, res.CacheNote)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.True(t, res.NoChanges, "nothing changed, and the dataset restores")
	assert.NotContains(t, w, "has been replaced since this writer recorded it")
	assert.NotContains(t, w, "isn't one this writer recorded")
	assert.NotContains(t, w, "full version")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")
	assert.Equal(t, []string{v2}, rewritesOf(t, p))
}

// TestRunOneSync_APruneThatCompactsARecordedBalancedVersionIsNoReplacement
// pins #2005's review F2, the reviewer's scenario: a `dataset prune
// --keep-last 1` compacted v2, a version a balance rewrote and the writer
// recorded, so v2's manifest is the compaction's and not the one recorded.
// The next expiry took it for one written over the balance's, uploaded a
// full version, and warned that it was replaced. The compaction is judged as
// #1830 judges one (throughCompaction), and isn't a replacement. Its
// residual, an entry whose stamp of v2's manifest predates the balance, as
// when a cycle within the entry's age recorded v2, judged no compaction (the
// backup isn't the size stamped) and uploaded a full version: the record
// lists the size of each manifest, so the backup is matched against the one
// recorded too. A cycle within the entry's age between the prune and the
// expiry lists v2 again and judges it a compaction there too, which, as
// review round 3 has it, it records as the new first sight. The record's
// size is then the compaction's, not the backup's, and the stamp predates
// the balance, so the record marks it a compaction (Rewrite.Compacted): the
// expiry still ends v2's chain there and builds on it (#2016 review item 4).
// Without the mark it walked on to the pruned v1, whose manifest is gone,
// and uploaded a full version.
func TestRunOneSync_APruneThatCompactsARecordedBalancedVersionIsNoReplacement(t *testing.T) {
	for _, c := range []struct {
		name    string
		expired bool // the cycle that records v2 re-validates an expired entry
		between bool // a cycle within the entry's age runs between the prune and the expiry
	}{
		{"recorded at an expiry", true, false}, // the reviewer's
		{"recorded at an expiry, a cycle between", true, true},
		{"recorded by a cycle within the entry's age", false, false}, // the residual
		{"recorded by a cycle within the entry's age, a cycle between", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, want, v2, _ := balancedSecondVersion(t, e)
			if c.expired {
				expireEntry(t, p)
			}
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.Equal(t, deltaSourceCache, res.DeltaSource, "the balance rewrote v2: it is built on")
			require.True(t, res.NoChanges)
			require.Equal(t, []string{v2}, rewritesOf(t, p))

			pruneWriter(t, e, p, 1)
			require.Len(t, deletionTestVersions(t, e, p.prefix), 1)
			key := p.prefix + "/uploads/" + v2 + "/" + manifest.ManifestFileNameGZ
			require.Contains(t, e.keysUnder(t, p.prefix, v2), key+preCompactBackupSuffix, "the prune compacted v2")
			assertDatasetRestores(t, e, p.prefix, want)

			if c.between {
				res, err = runOneSync(ctx, p)
				require.NoError(t, err)
				assertBuiltOnCompacted(t, e, p, res, v2)
				// #2005 review round 3, #2016 review item 4: the cycle records
				// the compaction as the new first sight, marked as one, so the
				// expiry still ends v2's chain there though neither the stamp
				// nor the record's size tells the backup for its copy.
				rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
				require.NoError(t, err)
				require.Len(t, rs, 1)
				assert.True(t, rs[0].Compacted, "the record says v2's manifest is a compaction's")
				require.Len(t, rs[0].Manifests, 1)
				assert.Equal(t, etagOf(t, e, key), strings.Trim(rs[0].Manifests[key], `"`),
					"the compaction is recorded as listed")
			}

			expireEntry(t, p)
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			assertBuiltOnCompacted(t, e, p, res, v2)
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// TestRevalidateExpired_RecordsAVersionItFindsRewrittenBeforeTheRefresh pins
// #2005's review F3. An expiry that finds a version rewritten by a balance
// refreshes the entry, and the cycle's check of the cached parent records
// the version after it (checkRewrites). A writer stopped between the two
// kept a refreshed entry and no record, so the next cycle recorded the
// version as it was listed then: a manifest written over the balance's in
// between was taken for the balance's. The record is saved before the
// refresh.
func TestRevalidateExpired_RecordsAVersionItFindsRewrittenBeforeTheRefresh(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1 := writeOnlyPackedWriter(t, e)
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
	expireEntry(t, p)

	store := syncManifestStore{s3: p.s3Client, kms: p.enc.kmsClient, bucket: p.bucket, prefix: p.prefix}
	prev := resolvePreviousManifest(p, func() (*manifest.Manifest, error) {
		pred, err := resolveSyncPredecessor(ctx, store, p.sourcePath)
		return pred.dataset, err
	})
	require.NoError(t, prev.err)
	require.NotNil(t, prev.expired, "the entry expired")
	prev, chk, err := revalidateExpired(ctx, p, store, prev)
	require.NoError(t, err)
	require.True(t, prev.refreshed, "the expiry refreshed the entry: %+v", chk)
	require.Len(t, prev.rewritten, 1)

	// The cycle stops here, before it checks the cached parent.
	rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	require.NoError(t, err)
	require.Len(t, rs, 1, "the version found rewritten is recorded before the refresh")
	assert.Equal(t, v1, rs[0].UploadID)
	key := p.prefix + "/uploads/" + v1 + "/" + manifest.ManifestFileNameGZ
	assert.Contains(t, rs[0].Manifests, key, "with the manifest as the expiry listed it")
	assert.Positive(t, rs[0].ManifestSizes[key], "and its size")
	assert.NotEmpty(t, rs[0].Objects)
}
