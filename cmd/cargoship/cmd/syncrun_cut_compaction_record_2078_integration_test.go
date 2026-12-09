//go:build integration

package cmd

import (
	"context"
	"encoding/json"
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

// entryRecorded2078 returns what p's manifest cache entry records.
func entryRecorded2078(t *testing.T, p syncRunParams) manifestcache.Recorded {
	t.Helper()
	_, rec, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	require.NoError(t, err)
	return rec
}

// dropEntryCompacted2078 removes the version compacted from p's manifest
// cache entry, as a build before #2078 saving it again drops it. The digest
// covers the manifest alone, so the entry stays valid.
func dropEntryCompacted2078(t *testing.T, p syncRunParams) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	raw, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var entry map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &entry))
	require.Contains(t, entry, "compacted")
	delete(entry, "compacted")
	out, err := json.Marshal(entry)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths[0], out, 0o600))
	require.Empty(t, entryRecorded2078(t, p).Compacted)
}

// requireCompactionStamped2078 asserts that p's entry records v3 as the
// version its chain ends at compacted, with the compaction, the object at
// key, as its stamp.
func requireCompactionStamped2078(t *testing.T, e *uploadEmulator, p syncRunParams, v3, key string) {
	t.Helper()
	rec := entryRecorded2078(t, p)
	require.Equal(t, v3, rec.Compacted, "the entry records the version the chain ends at compacted")
	require.Equal(t, v3, rec.Chain[len(rec.Chain)-1])
	st := rec.Stamps[v3]
	assert.Equal(t, key, st.Key)
	assert.Equal(t, int64(len(e.object(t, key))), st.Size, "the stamp is the compaction's, not the manifest backed up")
	assert.Equal(t, etagOf(t, e, key), strings.Trim(st.ETag, `"`), "the stamp is the compaction's")
}

// TestRunOneSync_ACutRecordsTheCompactionAndItsStamp pins what #2078
// records. The cycle that cuts the chain at a compaction, and the expiry that
// judges one, record the version as the one the chain ends at compacted
// (Entry.Compacted), with the compaction's stamp. Save keeps it while the
// chain ends there, and a full version clears it. A cycle holds a
// compaction below the head to its stamp with one listing of its root, and
// the head with the listing of it every cycle makes.
func TestRunOneSync_ACutRecordsTheCompactionAndItsStamp(t *testing.T) {
	for _, c := range []struct {
		name   string
		below  bool
		expiry bool // the expiry, not a cycle within the entry's age, cut the chain
		lists  int  // the listings of v3's roots a cycle within the entry's age makes
	}{
		{"the head", false, false, 0},
		{"the head, cut by the expiry", false, true, 0},
		{"below the head", true, false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			var p syncRunParams
			var want map[string]string
			var v3, key string
			switch {
			case c.below:
				p, want, v3, key = cutBelowHead2078(t, e, false)
			case c.expiry:
				p, want, v3, key = compactedHead2074(t, e, false)
				expireEntry(t, p)
				res := requireCacheCycle(t, p)
				require.True(t, res.NoChanges)
				require.Equal(t, []string{v3}, entryChain(t, p))
			default:
				p, want, v3, key = cutHead2078(t, e)
			}
			requireCompactionStamped2078(t, e, p, v3, key)

			r := &rootListings{n: make(map[string]int)}
			base := p.s3Client
			p.s3Client = countRootListings(base, r)
			res := requireCacheCycle(t, p)
			require.True(t, res.NoChanges)
			assert.Equal(t, c.lists, r.of(v3), "the listings of v3's roots a cycle makes")

			want["d.dat"] = randomText(t, 5<<20+1<<19)
			touchFile(t, p.sourcePath, "d.dat", want["d.dat"], time.Now().Add(-time.Hour))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			require.Equal(t, manifest.SyncTypeIncremental, res.SyncType)
			requireCompactionStamped2078(t, e, p, v3, key)

			e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.Equal(t, manifest.SyncTypeFull, res.SyncType)
			assert.Contains(t, heartbeatWarning(res), cutCompactionWarning2078)
			assert.Empty(t, entryRecorded2078(t, p).Compacted, "a full version clears it")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// TestRunOneSync_AnEntryThatDoesntRecordTheCompactionIsCheckedAsBefore pins
// #2078 for an entry that doesn't record the version its chain ends at
// compacted, as one a build before #2078 saved again drops it: it gets the
// checks it did before, no more and no fewer. A put-back over the
// compaction isn't seen within the entry's age, and the cycle lists none of
// the compacted version's roots, as before #2078. Its expiry holds the
// manifest to the compaction's stamp, which the cut recorded, and uploads a
// full version, where with the stamp before the prune it refreshed.
func TestRunOneSync_AnEntryThatDoesntRecordTheCompactionIsCheckedAsBefore(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, want, v3, key := cutBelowHead2078(t, e, false)
	dropEntryCompacted2078(t, p)
	e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))

	r := &rootListings{n: make(map[string]int)}
	base := p.s3Client
	p.s3Client = countRootListings(base, r)
	res := requireCacheCycle(t, p)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.True(t, res.NoChanges, "within the entry's age, as before #2078")
	assert.Zero(t, r.of(v3), "no listing of the compacted version")

	p.s3Client = base
	n := len(deletionTestVersions(t, e, p.prefix))
	expireEntry(t, p)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	requireFullVersionOver(t, e, p, res, v3, want)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
}

// TestRunOneSync_ACutCompactionOnAStoreWhoseListingsGiveNoETags pins #2078 on
// a store whose listings give no ETags (#2070). Where the role can't HEAD
// its manifests, the cut records the stamp the listing gives, with no ETag,
// so each cycle after holds the compaction to its size: the cycles build on
// it, and a put-back of the backup, of another size, is a full version. One
// of the compaction's size can't be told from it there, as #2075 has it for
// an expiry.
//
// Where the role may HEAD them (#2079), the cut records the ETag a HEAD
// gives, and each cycle holds the head to it by the ETag the snapshot's HEAD
// gives (syncParent.manifestETag), not by size: the listing's "" can't be
// compared with the stamp's, so a put-back of the backup at the
// compaction's size was held to it on size, and the cycle built on a dataset
// that didn't restore.
func TestRunOneSync_ACutCompactionOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	for _, c := range []struct {
		name     string
		head     bool // the role may HEAD its manifests, from the cycle after the prune on
		putBack  bool
		sameSize bool // the backup is put back at the compaction's size
	}{
		{"nothing put back", false, false, false},
		{"put back", false, true, false},
		{"HEAD allowed, nothing put back", true, false, false},
		{"HEAD allowed, put back at the compaction's size", true, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v3, key := compactedHead2074(t, e, !c.head)
			if c.head {
				p.s3Client = etaglessRole2070(e, true)
			}
			res := requireCacheCycle(t, p)
			require.True(t, res.NoChanges)
			require.Empty(t, heartbeatWarning(res))
			require.Equal(t, []string{v3}, entryChain(t, p))
			rec := entryRecorded2078(t, p)
			require.Equal(t, v3, rec.Compacted)
			if c.head {
				require.Equal(t, etagOf(t, e, key), strings.Trim(rec.Stamps[v3].ETag, `"`), "the cut records a HEAD's ETag")
			} else {
				require.Empty(t, rec.Stamps[v3].ETag, "the listing gave none")
			}
			if c.putBack {
				put := e.object(t, key+preCompactBackupSuffix)
				if c.sameSize {
					put = regzipped2075(t, put, len(e.object(t, key)))
				}
				e.putObject(t, key, string(put))
			}
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
			if c.putBack {
				assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the put-back builds on the versions the prune removed")
				assert.Contains(t, heartbeatWarning(res), cutCompactionWarning2078)
			} else {
				assert.True(t, res.NoChanges, "no ETag to compare isn't another object")
				assert.Empty(t, heartbeatWarning(res))
			}
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}
