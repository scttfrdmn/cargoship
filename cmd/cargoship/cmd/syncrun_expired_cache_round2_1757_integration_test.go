//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// manifestReadRole is a write-only writer's role that may GET its manifests,
// as the policy lets it since #1561, but not HEAD them. A cycle can't read
// its chain as a sync reads it (guardedChain finds each manifest object with
// HEAD), so it diffs against its manifest cache, but it can read the chain
// as a restore reads it (#1757 round 2). A read of a manifest that isn't
// stored tries its pre-#1012 location, writerPrefix + "//uploads/", too,
// which the policy's grant doesn't match, so S3 refuses it.
func manifestReadRole(base *s3.Client, writerPrefix string) *s3.Client {
	c := fleetRoleS3(base, writerPrefix, manifestObjectsOnly(writerPrefix))
	noHead := middleware.InitializeMiddlewareFunc("noHead", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, ok := in.Parameters.(*s3.HeadObjectInput); ok {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(noHead, middleware.After)
		})
	})
}

// expiryRoles are the two roles a write-only writer re-validates an expired
// entry with (#1757 round 2): one that reads its manifests, which walks the
// chain as a restore resolves it, and one that can't, which judges the
// chain the entry records from the listing, stopping at a compacted version.
var expiryRoles = []struct {
	name   string
	role   func(e *uploadEmulator) *s3.Client
	marker bool // the walk stops at a compaction's .pre-compact.bak
}{
	{"manifests read", func(e *uploadEmulator) *s3.Client { return manifestReadRole(e.s3, "writers/w1") }, false},
	{"manifests denied", func(e *uploadEmulator) *s3.Client { return fleetRoleS3(e.s3, "writers/w1", nil) }, true},
}

// expireEntry expires p's manifest cache entry.
func expireEntry(t *testing.T, p syncRunParams) {
	t.Helper()
	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
}

// entryChain returns the chain p's manifest cache entry records.
func entryChain(t *testing.T, p syncRunParams) []string {
	t.Helper()
	_, rec, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	chain := rec.Chain
	require.NoError(t, err)
	return chain
}

// dropEntryChain removes the chain from p's manifest cache entry, as an
// entry written before v0.52.0 has none. The digest covers the manifest
// alone, so the entry stays valid.
func dropEntryChain(t *testing.T, p syncRunParams) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	raw, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var entry map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &entry))
	require.Contains(t, entry, "chain")
	delete(entry, "chain")
	out, err := json.Marshal(entry)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths[0], out, 0o600))
	require.Empty(t, entryChain(t, p))
}

// requireCacheCycle runs a cycle that must diff against the cache.
func requireCacheCycle(t *testing.T, p syncRunParams) *syncRunResult {
	t.Helper()
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the writer diffs against its cache")
	return res
}

// TestRunOneSync_AnExpiredEntryRefreshesAfterAPruneCompactsItsChain pins
// #1757's round-1 review, I1. Re-validation required a manifest for every
// version the entry's chain recorded, and a `dataset prune` removes the
// manifests of the versions it prunes once it has compacted the oldest kept
// one, keeping the data that version reads. So the expiry after any prune
// uploaded the full version #1757 removes, and a second prune dropped b.txt,
// which the writer doesn't track the delete of. The chain is now judged as a
// restore resolves it: a compacted version ends it.
func TestRunOneSync_AnExpiredEntryRefreshesAfterAPruneCompactsItsChain(t *testing.T) {
	for _, c := range []struct {
		name     string
		versions int
		keep     string
	}{
		{"keep-last 1 over 2 versions (P12)", 2, "1"},
		{"keep-last 2 over 3 versions (P12b)", 3, "2"},
	} {
		for _, r := range expiryRoles {
			t.Run(c.name+", "+r.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				p, src, want := expiredWriter(t, e)
				p.s3Client = r.role(e)
				if c.versions == 3 {
					want["c.txt"] = "cargoship-test c, v3\n"
					touchFile(t, src, "c.txt", want["c.txt"], time.Now().Add(-time.Hour))
				}
				res := requireCacheCycle(t, p) // the expiry, refreshed
				require.Empty(t, heartbeatWarning(res))
				vs := deletionTestVersions(t, e, p.prefix)
				require.Len(t, vs, c.versions)
				require.Len(t, entryChain(t, p), c.versions)

				e.pruneKeepLast(t, p.prefix, vs[0].DatasetID, c.keep)
				expireEntry(t, p)
				res, err := runOneSync(context.Background(), p)
				require.NoError(t, err)
				t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
				assert.Equal(t, manifest.SyncTypeIncremental, res.SyncType)
				assert.Equal(t, deltaSourceCache, res.DeltaSource)
				assert.True(t, res.NoChanges, "every object the dataset reads, and every manifest a restore reads, is stored")
				assert.Empty(t, heartbeatWarning(res))
				assert.Len(t, deletionTestVersions(t, e, p.prefix), len(vs)-1, "no full version")
				if r.marker {
					assert.Contains(t, res.CacheNote, ".pre-compact.bak", "the note says the walk stopped at the compaction")
				} else {
					assert.NotContains(t, res.CacheNote, ".pre-compact.bak")
				}
				_, err = p.manifestCache.Load(cacheKeyFor(p), 0)
				assert.NoError(t, err, "the entry is refreshed")
				assert.Len(t, entryChain(t, p), len(vs)-1, "it records the chain a restore reads now")

				// A change chains on, and a second prune keeps b.txt.
				want["a.txt"] = "cargoship-test a, after the prune\n"
				touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))
				res = requireCacheCycle(t, p)
				require.Equal(t, manifest.SyncTypeIncremental, res.SyncType)
				e.pruneKeepLast(t, p.prefix, vs[0].DatasetID, "1")
				assertDatasetRestores(t, e, p.prefix, want) // b.txt among it
			})
		}
	}
}

// chainOfThree is expiredWriter with a third version, of a changed c.txt,
// and the entry expired again: v1 is two versions below HEAD.
func chainOfThree(t *testing.T, e *uploadEmulator) (p syncRunParams, vs []*manifest.Manifest) {
	t.Helper()
	p, src, _ := expiredWriter(t, e)
	requireCacheCycle(t, p)
	touchFile(t, src, "c.txt", "cargoship-test c, v3\n", time.Now().Add(-time.Hour))
	res := requireCacheCycle(t, p)
	require.False(t, res.NoChanges)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	expireEntry(t, p)
	return p, vs
}

// TestRunOneSync_AChainlessExpiredEntryOverALostAncestorGivesAFullVersion
// pins #1757's round-1 review, I2 (P1). An entry with no chain, as every
// writer's is at the upgrade, checked the manifests of its own version and
// the one before it only. v1's manifest is gone, so the dataset doesn't
// restore, yet the entry was refreshed and the writer kept chaining. Before
// #1757, the full version at expiry healed it.
//
// #3167: a read of the lost manifest tried its pre-#1012 "//" location too,
// which a write-only role may not read, so S3 refused it, and the cache's
// walk found it gone. That read is gone: the cycle's S3 read is told
// NoSuchKey, and a listing of the version's root shows no manifest, so it
// is gone (judgeBrokenChain), and the cycle uploads the full version.
func TestRunOneSync_AChainlessExpiredEntryOverALostAncestorGivesAFullVersion(t *testing.T) {
	for _, lost := range []struct {
		name string
		at   int // which version, oldest first, loses its manifest
	}{
		{"v1, two below HEAD (P1)", 0},
		{"v2, the version before HEAD", 1},
	} {
		t.Run(lost.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, vs := chainOfThree(t, e)
			p.s3Client = manifestReadRole(e.s3, "writers/w1")
			dropEntryChain(t, p)
			gone := vs[lost.at].UploadID
			e.deleteKeys(t, p.prefix+"/uploads/"+gone+"/"+manifest.ManifestFileNameGZ)

			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("warning: %s", w)
			assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the dataset as cached doesn't restore")
			assert.False(t, res.NoChanges)
			assert.Contains(t, w, gone, "the warning names the version whose manifest is gone")
			assert.Contains(t, w, "chains through upload "+gone+", whose manifest is no longer in")
		})
	}
}

// TestWalkExpiredChain_EndsAtAManifestThatIsntStored: the walk of an
// expired entry's chain ends at a version whose manifest a read finds
// nowhere, as gone, and at one S3 refuses the read of, as denied there
// (#1757 round 2). A cycle reaches the walk only when S3 refused it a read;
// one that may read every name is told NoSuchKey, as this store is.
func TestWalkExpiredChain_EndsAtAManifestThatIsntStored(t *testing.T) {
	e := newUploadEmulator(t)
	p, vs := chainOfThree(t, e)
	entry, _, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	require.NoError(t, err)
	store := syncManifestStore{s3: e.s3, bucket: e.bucket, prefix: p.prefix}
	ctx := context.Background()

	w, err := walkExpiredChain(ctx, store, entry)
	require.NoError(t, err)
	assert.Equal(t, []string{vs[2].UploadID, vs[1].UploadID, vs[0].UploadID}, w.chain)
	assert.Empty(t, w.gone)
	assert.NoError(t, w.denied)

	e.deleteKeys(t, p.prefix+"/uploads/"+vs[0].UploadID+"/"+manifest.ManifestFileNameGZ)
	w, err = walkExpiredChain(ctx, store, entry)
	require.NoError(t, err)
	assert.Equal(t, vs[0].UploadID, w.gone, "NoSuchKey ends the walk as gone")
	assert.NoError(t, w.denied)

	store.s3 = fleetRoleS3(e.s3, p.prefix, nil)
	w, err = walkExpiredChain(ctx, store, entry)
	require.NoError(t, err)
	assert.Error(t, w.denied)
	assert.Equal(t, vs[2].UploadID, w.deniedAt, "the first read refused")
	assert.Empty(t, w.gone)
}

// TestRunOneSync_AChainlessExpiredEntryIsWalkedAndRecordsItsChain: an entry
// with no chain whose versions are all stored is refreshed once the walk
// reads them, and records the chain it read (#1757 round 2).
func TestRunOneSync_AChainlessExpiredEntryIsWalkedAndRecordsItsChain(t *testing.T) {
	e := newUploadEmulator(t)
	p, vs := chainOfThree(t, e)
	p.s3Client = manifestReadRole(e.s3, "writers/w1")
	dropEntryChain(t, p)

	res := requireCacheCycle(t, p)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.True(t, res.NoChanges)
	assert.Empty(t, heartbeatWarning(res))
	assert.Equal(t, []string{vs[2].UploadID, vs[1].UploadID, vs[0].UploadID}, entryChain(t, p),
		"the refresh records the chain it walked")
}

// TestRunOneSync_AChainlessExpiredEntryThatCantBeReadGivesAFullVersion: an
// entry with no chain whose manifests the role can't read can't be checked
// to restore, so the cycle uploads the full version it did before #1757, and
// says why (#1757 round 2).
func TestRunOneSync_AChainlessExpiredEntryThatCantBeReadGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	p, _, _ := expiredWriter(t, e)
	dropEntryChain(t, p)

	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s", w)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, w, "records no chain", "the warning says why it couldn't be checked")
	assert.Contains(t, w, "b.txt", "and names the file the full version leaves out")
}

// TestRunOneSync_ADeniedWalkWithoutAMarkerNeedsEveryManifest: the chain an
// entry records, judged from the listing when the manifests can't be read,
// needs every version's manifest up to a compacted one. With none, a
// version whose manifest is gone breaks it.
func TestRunOneSync_ADeniedWalkWithoutAMarkerNeedsEveryManifest(t *testing.T) {
	e := newUploadEmulator(t)
	p, vs := chainOfThree(t, e)
	e.deleteKeys(t, p.prefix+"/uploads/"+vs[0].UploadID+"/"+manifest.ManifestFileNameGZ)

	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s; note: %s", w, res.CacheNote)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, w, vs[0].UploadID)
	assert.NotContains(t, res.CacheNote, ".pre-compact.bak")
}

// balancedExpiredWriter is a write-only writer whose v1, of two files packed
// into one chunk, `cargoship balance --execute` rewrote, and whose manifest
// cache entry then expired. With second, a second version, of a file added
// to the source, is built on v1 before the balance.
func balancedExpiredWriter(t *testing.T, e *uploadEmulator, second bool) (p syncRunParams, want map[string]string, v1 string) {
	t.Helper()
	ctx := context.Background()
	// Over direct mode's 5 MB average, so the files are packed into a chunk.
	want = map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src := writeSourceTree(t, want)
	p = fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 = first.Result.UploadID
	if second {
		want["c.txt"] = "cargoship-test c\n"
		touchFile(t, src, "c.txt", want["c.txt"], time.Now().Add(-time.Hour))
		res := requireCacheCycle(t, p)
		require.False(t, res.NoChanges)
	}
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
	expireEntry(t, p)
	return p, want, v1
}

// rewritesOf returns the upload IDs of p's record of rewritten versions.
func rewritesOf(t *testing.T, p syncRunParams) []string {
	t.Helper()
	rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	require.NoError(t, err)
	var ids []string
	for _, r := range rs {
		ids = append(ids, r.UploadID)
	}
	return ids
}

// TestRunOneSync_AnExpiredEntryOverABalancedVersionIsRefreshed pins #1757's
// round-1 review, N3 (PM1). A balance packs the files it moves into new
// chunks and deletes the ones it vacated, so the keys the entry names are
// gone, and re-validation uploaded a full version: "1 of the 1 data objects
// it names is no longer in …". The data was rewritten, not lost. A version
// with a missing key is judged as #1758 judges the cached parent: what a
// balance leaves is a rewrite, built on as stored and recorded, so a later
// loss of it is seen. That holds for the version the entry describes and
// for one its chain reads.
func TestRunOneSync_AnExpiredEntryOverABalancedVersionIsRefreshed(t *testing.T) {
	for _, c := range []struct {
		name   string
		second bool // v1 is the version before HEAD, not HEAD
	}{
		{"HEAD", false},
		{"the version before HEAD", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v1 := balancedExpiredWriter(t, e, c.second)
			versions := len(deletionTestVersions(t, e, p.prefix))

			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("warning: %s; note: %s", w, res.CacheNote)
			assert.Equal(t, manifest.SyncTypeIncremental, res.SyncType)
			assert.Equal(t, deltaSourceCache, res.DeltaSource)
			assert.True(t, res.NoChanges, "the balanced version holds every file")
			assert.Len(t, deletionTestVersions(t, e, p.prefix), versions, "no full version")
			assert.NotContains(t, w, "no longer in", "nothing was lost")
			assert.Contains(t, w, v1)
			assert.Contains(t, w, "rewritten")
			assert.Equal(t, []string{v1}, rewritesOf(t, p), "what the cycle listed of the rewrite is recorded")
			_, err = p.manifestCache.Load(cacheKeyFor(p), 0)
			assert.NoError(t, err, "the entry is refreshed")
			if t.Failed() {
				t.FailNow()
			}
			assertDatasetRestores(t, e, p.prefix, want)

			// The record is checked: a loss of the balance's chunk is lost data.
			var chunks []string
			for _, k := range e.keysUnder(t, p.prefix, v1) {
				if strings.Contains(k, "chunk-rebalance-") {
					chunks = append(chunks, k)
				}
			}
			require.NotEmpty(t, chunks)
			e.deleteKeys(t, chunks...)
			res, err = runOneSync(context.Background(), p)
			require.NoError(t, err)
			t.Logf("warning: %s", heartbeatWarning(res))
			assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the rewritten version lost data the record lists")
			assert.Contains(t, heartbeatWarning(res), v1)
		})
	}
}

// TestRunOneSync_AnExpiredEntryWarnsOnlyOfAFullVersionItWrites pins #1757's
// round-1 review, N2. The warning said "This cycle uploads every file again
// as a full version" when nothing was written: an emptied source with
// allow_empty_source has no changes, and a dry run writes nothing. #1894:
// the emptied source's warning says the cycle writes nothing, and why.
func TestRunOneSync_AnExpiredEntryWarnsOnlyOfAFullVersionItWrites(t *testing.T) {
	t.Run("an emptied source", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, src, _ := expiredWriter(t, e)
		expireToAFullVersion(t, e, p)
		emptyDir(t, src)
		p.allowEmptySource = true
		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		w := heartbeatWarning(res)
		t.Logf("warning: %s", w)
		require.True(t, res.NoChanges, "a full version of no files has no changes")
		assert.NotContains(t, w, "uploads every file again", "nothing was written")
		// #1929 review round 3: why it couldn't be re-validated.
		assert.Contains(t, w, "had expired, and 1 of the ")
		assert.Contains(t, w, "data objects it names is no longer in s3://"+e.bucket+"/"+p.prefix)
		assert.Contains(t, w, "the cycle writes nothing, and the dataset still holds every file it holds now")
		assert.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	})
	t.Run("a dry run", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, _, _ := expiredWriter(t, e)
		expireToAFullVersion(t, e, p)
		p.dryRun = true
		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		w := heartbeatWarning(res)
		t.Logf("warning: %s", w)
		assert.Contains(t, w, "would upload every file again as a full version")
		assert.NotContains(t, w, "This cycle uploads")
		assert.Contains(t, w, "b.txt", "it names what the full version would leave out")
		assert.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	})
}

// TestRunOneSync_AnExpiredEntrySaysALeftOutFileWithoutItsDataIsLost pins
// #1757's round-1 review, N2: a file the full version leaves out whose data
// object is gone doesn't "stay only in the versions before it". It is lost.
func TestRunOneSync_AnExpiredEntrySaysALeftOutFileWithoutItsDataIsLost(t *testing.T) {
	e := newUploadEmulator(t)
	p, _, _ := expiredWriter(t, e)
	v1 := deletionTestVersions(t, e, p.prefix)[0].UploadID
	e.deleteKeys(t, storedKeyOf(t, e, p.prefix, v1, "b.txt")) // b.txt is deleted locally too

	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s", w)
	require.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, w, "b.txt")
	assert.Contains(t, w, "lost")
	assert.NotContains(t, w, "stay only in the versions before it", "b.txt's data is gone")
}

// TestRunOneSync_ADryRunDoesntRefreshAnExpiredEntry pins #1757's round-1
// review, M25: a dry run lists the entry and writes nothing, the refresh
// included, and doesn't say it refreshed it.
func TestRunOneSync_ADryRunDoesntRefreshAnExpiredEntry(t *testing.T) {
	e := newUploadEmulator(t)
	p, _, _ := expiredWriter(t, e)
	p.dryRun = true
	res := requireCacheCycle(t, p)
	t.Logf("note: %s", res.CacheNote)
	assert.True(t, res.NoChanges)
	assert.NotContains(t, res.CacheNote, "so it was refreshed")
	_, err := p.manifestCache.Load(cacheKeyFor(p), 0)
	assert.ErrorIs(t, err, manifestcache.ErrExpired, "a dry run doesn't refresh the entry")
}

// TestRunOneSync_ARefreshThatCantBeSavedSaysSo pins #1757's round-1 review,
// M30: a refresh the cache can't save is a note, and the next cycle lists
// the entry again.
func TestRunOneSync_ARefreshThatCantBeSavedSaysSo(t *testing.T) {
	e := newUploadEmulator(t)
	p, _, _ := expiredWriter(t, e)
	paths, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	blocker := paths[0] + ".tmp" // the entry's write goes through it
	require.NoError(t, os.Mkdir(blocker, 0o700))

	res := requireCacheCycle(t, p)
	t.Logf("note: %s", res.CacheNote)
	assert.True(t, res.NoChanges)
	assert.Contains(t, res.CacheNote, "couldn't be saved refreshed")
	assert.Contains(t, res.CacheNote, "the next cycle lists it again")
	_, err = p.manifestCache.Load(cacheKeyFor(p), 0)
	assert.True(t, errors.Is(err, manifestcache.ErrExpired), "the entry is still expired: %v", err)

	require.NoError(t, os.Remove(blocker))
	requireCacheCycle(t, p)
	_, err = p.manifestCache.Load(cacheKeyFor(p), 0)
	assert.NoError(t, err, "the next cycle refreshes it")
}

// TestRunOneSync_ARefreshFarBelowTheAnchorKeepsItAfterSmallSteps pins
// #1757's round-1 review, M34: a refresh resets the anchor only when its
// count is within the cap of the anchor, not of the last count. 10, then 6
// (within the cap of 10), then 3 (not, so the count stays 6), then a
// refresh at 3: 3 is within the cap of 6, but not of the anchor, 10.
func TestRunOneSync_ARefreshFarBelowTheAnchorKeepsItAfterSmallSteps(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	removeFiles(t, src, 0, 4)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Empty(t, heartbeatWarning(res))
	removeFiles(t, src, 4, 7)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Contains(t, heartbeatWarning(res), "found 3 files, 7 fewer than the 10")

	expireEntry(t, p)
	res = requireCacheCycle(t, p)
	assert.True(t, res.NoChanges, "the entry is refreshed")
	assert.Contains(t, heartbeatWarning(res), "found 3 files, 7 fewer than the 10", "the drop still warns")
	last, ok, err := p.manifestCache.LoadLastScan(cacheKeyFor(p))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 10, last.Anchor, "a refresh over the cap below the anchor doesn't reset it")
}
