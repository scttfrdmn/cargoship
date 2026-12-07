//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// expiredWriter is a write-only writer that doesn't track deletes and whose
// manifest cache entry has expired (#1757). It backed up a.txt, b.txt and
// c.txt as v1 and a changed a.txt as v2. b.txt was then deleted locally, and
// the next cycle recorded nothing, as a writer without track_deletes does.
// want is what the dataset holds: b.txt among it.
func expiredWriter(t *testing.T, e *uploadEmulator) (p syncRunParams, src string, want map[string]string) {
	t.Helper()
	ctx := context.Background()
	want = map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n", "c.txt": "cargoship-test c\n"}
	src = writeSourceTree(t, want)
	p = fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	want["a.txt"] = "cargoship-test a, v2\n"
	touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "without track_deletes the delete isn't recorded")
	require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	return p, src, want
}

// expireToAFullVersion expires p's manifest cache entry and loses one data
// object the entry names, of a file still in the source when there is one,
// so the next cycle can't re-validate the entry and uploads the full version
// every expiry uploaded before #1757. Tests of that full version use it.
func expireToAFullVersion(t *testing.T, e *uploadEmulator, p syncRunParams) {
	t.Helper()
	entry, err := p.manifestCache.Load(cacheKeyFor(p), 100*365*24*time.Hour)
	require.NoError(t, err)
	at := manifest.NewObjectKeys(entry, p.prefix)
	var lose string
	for _, f := range entry.Files {
		if f.S3Key == "" {
			continue
		}
		if lose == "" {
			lose = at.Key(f.S3Key)
		}
		if _, err := os.Stat(f.Path); err == nil {
			lose = at.Key(f.S3Key)
			break
		}
	}
	require.NotEmpty(t, lose, "the entry names a data object")
	e.deleteKeys(t, lose)
	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
}

// storedKeyOf returns the one data object under upload id's root whose key
// names file.
func storedKeyOf(t *testing.T, e *uploadEmulator, prefix, id, file string) string {
	t.Helper()
	var found []string
	for _, k := range dataKeysOf(e.keysUnder(t, prefix, id)) {
		if strings.Contains(k, file) {
			found = append(found, k)
		}
	}
	require.Len(t, found, 1, "the object of %s under %s", file, id)
	return found[0]
}

// TestRunOneSync_AnExpiredEntryIsRevalidated pins #1757. A write-only writer
// uploaded a full version whenever its manifest cache entry expired, every
// 30 days. Without track_deletes, that version left out every file deleted
// locally since the last one, and once `dataset prune` removed the versions
// before it, the backup no longer held them, though the writer was
// configured not to record deletes. The cycle now lists what the entry names
// instead. When every object, and the manifest of every version it chains
// through, is still stored, it refreshes the entry and keeps chaining.
func TestRunOneSync_AnExpiredEntryIsRevalidated(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, want := expiredWriter(t, e)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.True(t, res.NoChanges, "every object the entry names is stored: it is refreshed, not replaced by a full version")
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.Empty(t, heartbeatWarning(res))
	vs := deletionTestVersions(t, e, p.prefix)
	assert.Len(t, vs, 2, "no full version")
	_, err = p.manifestCache.Load(cacheKeyFor(p), 0)
	assert.NoError(t, err, "the entry is refreshed")
	assertDatasetRestores(t, e, p.prefix, want)

	e.pruneKeepLast(t, p.prefix, vs[0].DatasetID, "1")
	assertDatasetRestores(t, e, p.prefix, want) // b.txt among it

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges, "the refreshed entry is used")
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
}

// TestRunOneSync_AnExpiredEntryMissingAnObjectNamesWhatTheFullVersionDrops:
// when an object the entry names is gone, the cycle uploads a full version,
// as it did at every expiry, and its heartbeat warning names the object and
// each file the full version leaves out of the dataset (#1757).
func TestRunOneSync_AnExpiredEntryMissingAnObjectNamesWhatTheFullVersionDrops(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, want := expiredWriter(t, e)
	v1 := deletionTestVersions(t, e, p.prefix)[0].UploadID
	lost := storedKeyOf(t, e, p.prefix, v1, "c.txt")
	e.deleteKeys(t, lost)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s", w)
	assert.False(t, res.NoChanges)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, w, lost, "the warning names the missing object")
	assert.Contains(t, w, "b.txt", "and the file the full version leaves out")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 3)
	delete(want, "b.txt")
	assertDatasetRestores(t, e, p.prefix, want) // c.txt uploaded again
}

// TestRunOneSync_AnExpiredEntryWhoseChainLostAManifestGivesAFullVersion: a
// version the entry chains through whose manifest is gone breaks the chain,
// though every object the dataset reads is still stored, so the cycle
// uploads a full version and its warning names the version (#1757). v1 is
// two versions below HEAD, so only the chain the entry records names it.
func TestRunOneSync_AnExpiredEntryWhoseChainLostAManifestGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, _ := expiredWriter(t, e)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "c.txt", "cargoship-test c, v3\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	vs := deletionTestVersions(t, e, p.prefix)
	v1 := vs[0].UploadID
	require.NotEmpty(t, vs[len(vs)-1].PreviousManifestID, "HEAD chains to the version before it")
	require.NotEqual(t, v1, vs[len(vs)-1].PreviousManifestID, "v1 is below the version before HEAD")
	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	e.deleteKeys(t, p.prefix+"/uploads/"+v1+"/"+manifest.ManifestFileNameGZ)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s", w)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the dataset as cached doesn't restore")
	assert.Contains(t, w, v1, "the warning names the version whose manifest is gone")
	assert.Contains(t, w, "b.txt", "and the file the full version leaves out")
}

// TestRunOneSync_AnExpiredEntryWithADeniedListingKeepsTheFullVersion: a role
// that may not list its prefix can't re-validate the entry, so the cycle
// uploads a full version, as before #1757, and its warning names the files
// that version leaves out.
func TestRunOneSync_AnExpiredEntryWithADeniedListingKeepsTheFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, _ := expiredWriter(t, e)
	p.s3Client = fleetRoleS3(e.s3, "writers/elsewhere", nil)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s", w)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, w, "denied")
	assert.Contains(t, w, "b.txt", "the warning names the file the full version leaves out")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 3)
}

// TestRunOneSync_ARefreshResetsTheAnchor: a refresh vouches for the dataset
// as a full version does, so it resets the anchor of the writer's LastScan
// to its scan (#1639's rule, for #1757's refresh). 10, then 6 (within the
// cap), then a refresh at 6: a drop to 3 is then within the cap of 6, though
// not of 10.
func TestRunOneSync_ARefreshResetsTheAnchor(t *testing.T) {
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

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges, "the entry is refreshed")
	last, ok, err := p.manifestCache.LoadLastScan(cacheKeyFor(p))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 6, last.Anchor, "the refresh resets the anchor to its scan")

	removeFiles(t, src, 4, 7)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Empty(t, heartbeatWarning(res), "3 is within the cap of 6")
}

// TestRunOneSync_ARefreshKeepsTheAnchorOfADrop: a refresh whose scan is
// further below the anchor than the cap, as a half-mounted share's is,
// keeps the anchor and warns, so the full version a later cycle may need is
// still checked against it (#1757).
func TestRunOneSync_ARefreshKeepsTheAnchorOfADrop(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	removeFiles(t, src, 0, 7)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Contains(t, heartbeatWarning(res), "found 3 files, 7 fewer than the 10")

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err, "every object is stored, so nothing is dropped and there is no full version to refuse")
	assert.True(t, res.NoChanges)
	assert.Contains(t, heartbeatWarning(res), "found 3 files, 7 fewer than the 10", "the drop still warns")
	last, ok, err := p.manifestCache.LoadLastScan(cacheKeyFor(p))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 10, last.Anchor, "a scan over the cap below the anchor doesn't reset it")
}
