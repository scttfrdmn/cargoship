//go:build integration

package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keptEveryChunkNote is what the warning of a replaced manifest says of a
// balance that leaves the same listing (#1859).
const keptEveryChunkNote = "A `cargoship balance --execute` that kept every chunk the entry names leaves that too"

// writeOnlyPackedWriter is a write-only writer whose first version, v1, packs
// two files into one chunk under a 4-shard layout, as balancedExpiredWriter's.
func writeOnlyPackedWriter(t *testing.T, e *uploadEmulator) (p syncRunParams, want map[string]string, v1 string) {
	t.Helper()
	want = map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src := writeSourceTree(t, want)
	p = fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	return p, want, first.Result.UploadID
}

// versionOf returns the stored manifest of upload id under prefix.
func versionOf(t *testing.T, e *uploadEmulator, prefix, id string) *manifest.Manifest {
	t.Helper()
	for _, m := range deletionTestVersions(t, e, prefix) {
		if m.UploadID == id {
			return m
		}
	}
	require.Failf(t, "no version", "upload %s isn't stored under %s", id, prefix)
	return nil
}

// requireFullVersionOver asserts that res, the cycle after an expiry, uploaded
// a full version because the manifest of id isn't the one the writer
// recorded, and that the dataset then restores.
func requireFullVersionOver(t *testing.T, e *uploadEmulator, p syncRunParams, res *syncRunResult, id string,
	want map[string]string) {
	t.Helper()
	w := heartbeatWarning(res)
	t.Logf("warning: %s; note: %s", w, res.CacheNote)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, w, "the manifest of upload "+id+", which a restore of it reads, has been replaced since this "+
		"writer recorded it")
	assert.Contains(t, w, keptEveryChunkNote)
	if t.Failed() {
		t.FailNow()
	}
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_AnInterruptedBalanceBesideAnOverwrittenManifestIsAFullVersion
// pins #1859's case 2 (the #1843 round 2 review's repro). A balance killed
// after it stored a chunk and before it wrote its manifest leaves an orphan
// chunk-rebalance-* under the version's root, numbered and sharded as a
// balance numbers it. The version's manifest is then written over outside
// CargoShip. A write-only writer's expiry took the orphan for a balance's,
// beside every chunk the entry names, and refreshed with no warning: the
// dataset no longer restored. A listing doesn't tell that from a balance that
// kept every chunk, so neither is taken for a balance (#1997 tracks a marker
// that would).
func TestRunOneSync_AnInterruptedBalanceBesideAnOverwrittenManifestIsAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	p, want, v1 := writeOnlyPackedWriter(t, e)
	m := versionOf(t, e, p.prefix, v1)
	require.NotEmpty(t, m.Chunks)
	maxID, shard := -1, m.Chunks[0].ShardID
	for _, c := range m.Chunks {
		maxID = max(maxID, c.ID)
	}
	root := p.prefix + "/uploads/" + v1 + "/"
	e.putObject(t, root+fmt.Sprintf("shard-%d/chunk-rebalance-%d.tar.zst", shard, maxID+1), "cargoship-test orphan")
	// Written over with other bytes that still parse, as a copy of an edited
	// manifest would be, so the dataset's other readers aren't what fails.
	over := *m
	over.CompletedAt = m.CompletedAt.Add(time.Hour)
	require.NoError(t, over.UploadToS3(context.Background(), e.s3, true))
	expireEntry(t, p)

	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	requireFullVersionOver(t, e, p, res, v1, want)
}

// TestRunOneSync_AManifestOverwrittenAfterARecordedBalanceIsAFullVersion pins
// #1859's case 1. A balance of v1 vacated its chunk, so each expiry finds v1's
// data rewritten (rewrittenOrLost), builds on it and records it. The
// manifest was then exempt from #1830's check of the object the writer
// recorded, at every expiry after, as the balance's chunks still stood in
// for the vacated one: putting v1's manifest from before the balance back
// over it, which names the vacated chunk, was refreshed with no warning, and
// the dataset no longer restored. A manifest that isn't one the record lists,
// with no balance chunk stored since that no record lists, is replaced. A
// cycle within the entry's age records the version too, and leaves the
// entry's stamp of its manifest as the writer stored it, before the balance,
// so the manifest put back is the one the stamp records: only the record
// tells.
func TestRunOneSync_AManifestOverwrittenAfterARecordedBalanceIsAFullVersion(t *testing.T) {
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
				t.Logf("cycle %d: warning: %s; note: %s", i+1, heartbeatWarning(res), res.CacheNote)
				require.Equal(t, deltaSourceCache, res.DeltaSource, "cycle %d: the balance rewrote v1: it is built on", i+1)
				require.True(t, res.NoChanges)
				require.Equal(t, []string{v1}, rewritesOf(t, p))
			}

			e.putObject(t, key, string(before))
			expireEntry(t, p)
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			requireFullVersionOver(t, e, p, res, v1, want)
		})
	}
}

// stripRecordedManifests drops the manifests p's record of rewritten
// versions lists, as a v0.52.0 build before #1859 saves it.
func stripRecordedManifests(t *testing.T, p syncRunParams) {
	t.Helper()
	rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	require.NoError(t, err)
	require.NotEmpty(t, rs)
	for i := range rs {
		require.NotEmpty(t, rs[i].Manifests, "this build records the manifests")
		rs[i].Manifests = nil
	}
	require.NoError(t, p.manifestCache.SaveRewrites(cacheKeyFor(p), rs))
}

// TestRunOneSync_ARecordWithoutItsManifestsChecksTheStamp pins #1859's
// fallback for a record of a rewritten version that lists no manifest, as a
// v0.52.0 build before #1859 writes it (v0.51.1 keeps no such record). It
// can't say which manifest is the balance's, so the version's manifest is
// checked against the entry's stamp of it, as any other version's is: never
// taken as it stands. Recorded at an expiry, the stamp is the balance's
// manifest, so the next expiry refreshes and records the manifests, and one
// after a manifest is put back over it is a full version. Recorded by a
// cycle within the entry's age, the stamp is the manifest from before the
// balance, so the next expiry is a full version: a cost, not a loss.
func TestRunOneSync_ARecordWithoutItsManifestsChecksTheStamp(t *testing.T) {
	setup := func(t *testing.T, expired bool) (*uploadEmulator, syncRunParams, map[string]string, string, []byte) {
		t.Helper()
		e := newUploadEmulator(t)
		p, want, v1 := writeOnlyPackedWriter(t, e)
		key := p.prefix + "/uploads/" + v1 + "/" + manifest.ManifestFileNameGZ
		before := e.object(t, key)
		out, err := e.balance(t, p.prefix, v1, nil, "--execute")
		require.NoError(t, err, out)
		require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
		if expired {
			expireEntry(t, p)
		}
		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		require.Equal(t, deltaSourceCache, res.DeltaSource, "the balance rewrote v1: it is built on")
		require.Equal(t, []string{v1}, rewritesOf(t, p))
		stripRecordedManifests(t, p)
		return e, p, want, v1, before
	}
	t.Run("recorded at an expiry", func(t *testing.T) {
		e, p, want, v1, before := setup(t, true)
		expireEntry(t, p)
		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
		require.Equal(t, deltaSourceCache, res.DeltaSource, "the manifest is the one stamped: the entry is refreshed")
		require.True(t, res.NoChanges)
		rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
		require.NoError(t, err)
		require.Len(t, rs, 1)
		assert.NotEmpty(t, rs[0].Manifests, "the refresh records the manifests")

		stripRecordedManifests(t, p)
		e.putObject(t, p.prefix+"/uploads/"+v1+"/"+manifest.ManifestFileNameGZ, string(before))
		expireEntry(t, p)
		res, err = runOneSync(context.Background(), p)
		require.NoError(t, err)
		requireFullVersionOver(t, e, p, res, v1, want)
	})
	t.Run("recorded by a cycle within the entry's age", func(t *testing.T) {
		e, p, want, v1, _ := setup(t, false)
		expireEntry(t, p)
		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		requireFullVersionOver(t, e, p, res, v1, want)
	})
	// #2005 review F1: a cycle within the entry's age that lists the
	// version again doesn't give such a record the manifests it lists: one
	// put back since would pass for the one first seen, and the expiry would
	// take it as it stands. Only an expiry that vouched for the version by
	// the entry's stamp does.
	t.Run("recorded at an expiry, a cycle between the put-back and the next", func(t *testing.T) {
		e, p, want, v1, before := setup(t, true)
		e.putObject(t, p.prefix+"/uploads/"+v1+"/"+manifest.ManifestFileNameGZ, string(before))
		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		t.Logf("the cycle between: warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
		require.Equal(t, deltaSourceCache, res.DeltaSource, "the record lists no manifest to hold it to")
		rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
		require.NoError(t, err)
		require.Len(t, rs, 1)
		assert.Empty(t, rs[0].Manifests, "the put-back isn't recorded as the manifest first seen")

		expireEntry(t, p)
		res, err = runOneSync(context.Background(), p)
		require.NoError(t, err)
		requireFullVersionOver(t, e, p, res, v1, want)
	})
}
