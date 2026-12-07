//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// manifestKeyOf is the key of upload id's final manifest under prefix.
func manifestKeyOf(prefix, id string) string {
	return prefix + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ
}

// objectBody returns the bytes stored at key.
func (e *uploadEmulator) objectBody(t *testing.T, key string) []byte {
	t.Helper()
	out, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	return b
}

// requireFullExpiry runs the cycle after an expiry that can't re-validate its
// entry, and returns its heartbeat warning.
func requireFullExpiry(t *testing.T, p syncRunParams) string {
	t.Helper()
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s; note: %s", w, res.CacheNote)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the entry can't be trusted, so the cycle uploads a full version")
	assert.False(t, res.NoChanges)
	return w
}

// TestRunOneSync_AnExpiredEntryOverAManifestReplacedInPlaceGivesAFullVersion
// pins #1830 (R1, R1b). A writer that can't read its manifests judged an
// expired entry from a listing by keys alone, so a manifest of its chain
// overwritten with other bytes, or with a copy of another version's
// manifest, passed: the entry was refreshed with no word, and the dataset
// didn't restore. Before #1797 the full version every expiry uploaded healed
// it. The entry now records each manifest's size and ETag as S3 reported
// them when the writer stored it, and a listing that differs gets the full
// version, which says why.
func TestRunOneSync_AnExpiredEntryOverAManifestReplacedInPlaceGivesAFullVersion(t *testing.T) {
	for _, c := range []struct {
		name    string
		at      int // which version, oldest first, is replaced
		replace func(t *testing.T, e *uploadEmulator, prefix string, vs []*manifest.Manifest) string
	}{
		{"v1 overwritten with garbage (R1)", 0, func(t *testing.T, e *uploadEmulator, prefix string, vs []*manifest.Manifest) string {
			return "cargoship-test garbage"
		}},
		{"v1 overwritten with other bytes of its size", 0, func(t *testing.T, e *uploadEmulator, prefix string, vs []*manifest.Manifest) string {
			b := e.objectBody(t, manifestKeyOf(prefix, vs[0].UploadID))
			b[len(b)-1] ^= 0xff
			return string(b)
		}},
		{"v1 replaced by a copy of v2's (R1b)", 0, func(t *testing.T, e *uploadEmulator, prefix string, vs []*manifest.Manifest) string {
			return string(e.objectBody(t, manifestKeyOf(prefix, vs[1].UploadID)))
		}},
		{"HEAD replaced by a copy of v1's (R1b)", 2, func(t *testing.T, e *uploadEmulator, prefix string, vs []*manifest.Manifest) string {
			return string(e.objectBody(t, manifestKeyOf(prefix, vs[0].UploadID)))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, vs := chainOfThree(t, e)
			replaced := vs[c.at].UploadID
			e.putObject(t, manifestKeyOf(p.prefix, replaced), c.replace(t, e, p.prefix, vs))

			w := requireFullExpiry(t, p)
			assert.Contains(t, w, "the manifest of upload "+replaced+", which a restore of it reads, has been replaced")
		})
	}
}

// TestRunOneSync_AnInterruptedCompactionsMarkerIsntTrusted pins #1830 (R3).
// A writer that can't read its manifests took a version's
// .pre-compact.bak for a compaction, and so needed none of the manifests
// before it. A prune interrupted after it backed up v2's manifest, but
// before it rewrote it, leaves v2 still chained to v1, and v1's manifest
// lost: the entry was refreshed, and a restore failed with "fetch ancestor
// … NoSuchKey". The marker is now trusted only when v2's manifest is no
// longer the one the writer recorded, and the backup is its size.
func TestRunOneSync_AnInterruptedCompactionsMarkerIsntTrusted(t *testing.T) {
	e := newUploadEmulator(t)
	p, vs := chainOfThree(t, e)
	v2 := manifestKeyOf(p.prefix, vs[1].UploadID)
	e.putObject(t, v2+preCompactBackupSuffix, string(e.objectBody(t, v2)))
	e.deleteKeys(t, manifestKeyOf(p.prefix, vs[0].UploadID))

	w := requireFullExpiry(t, p)
	assert.Contains(t, w, "the manifest of upload "+vs[0].UploadID+", which a restore of it reads, is gone")

	// Nor is a backup that isn't of the manifest the writer recorded, beside
	// one written over.
	e = newUploadEmulator(t)
	p, vs = chainOfThree(t, e)
	v2 = manifestKeyOf(p.prefix, vs[1].UploadID)
	e.putObject(t, v2, "cargoship-test garbage")
	e.putObject(t, v2+preCompactBackupSuffix, "cargoship-test another backup")
	w = requireFullExpiry(t, p)
	assert.Contains(t, w, "the manifest of upload "+vs[1].UploadID+", which a restore of it reads, has been replaced")
}

// dropEntryStamps removes the stamps from p's manifest cache entry, as a
// write that didn't report its object leaves them out.
func dropEntryStamps(t *testing.T, p syncRunParams) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	raw, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var entry map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &entry))
	require.Contains(t, entry, "stamps", "the entry records its manifests' stamps")
	delete(entry, "stamps")
	out, err := json.Marshal(entry)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths[0], out, 0o600))
}

// TestRunOneSync_AnExpiredEntryWithoutStampsGivesAFullVersion (#1830): an
// entry that records its chain but not its manifests' stamps can't be
// judged by a writer that can't read its manifests. Its full version
// records them, so the next expiry is refreshed.
func TestRunOneSync_AnExpiredEntryWithoutStampsGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	p, _ := chainOfThree(t, e)
	dropEntryStamps(t, p)

	w := requireFullExpiry(t, p)
	assert.Contains(t, w, "records no size and ETag of the manifest of")

	expireEntry(t, p)
	res := requireCacheCycle(t, p)
	assert.True(t, res.NoChanges, "the full version recorded its stamp")
	assert.Empty(t, heartbeatWarning(res))
}

// TestRunOneSync_ARefreshRecordsWhatItListedOfACompaction (#1830): a refresh
// over a compacted version records the compacted manifest it listed, so the
// next expiry doesn't take the compaction's rewrite for a replacement.
func TestRunOneSync_ARefreshRecordsWhatItListedOfACompaction(t *testing.T) {
	for _, r := range expiryRoles {
		t.Run(r.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, vs := chainOfThree(t, e)
			p.s3Client = r.role(e)
			requireCacheCycle(t, p) // the expiry, refreshed
			e.pruneKeepLast(t, p.prefix, vs[0].DatasetID, "2")
			for range 2 {
				expireEntry(t, p)
				res := requireCacheCycle(t, p)
				t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
				assert.True(t, res.NoChanges)
				assert.Empty(t, heartbeatWarning(res))
			}
			assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "no full version")

			// What it recorded is the compacted manifest, so one written over
			// that shows, though the compaction's backup is still there.
			if r.marker {
				vs = deletionTestVersions(t, e, p.prefix)
				e.putObject(t, manifestKeyOf(p.prefix, vs[0].UploadID), "cargoship-test garbage")
				expireEntry(t, p)
				w := requireFullExpiry(t, p)
				assert.Contains(t, w, "the manifest of upload "+vs[0].UploadID+", which a restore of it reads, has been replaced")
			}
		})
	}
}

// TestRunOneSync_AReadersRefreshRecordsTheStampsItListed (#1830): a writer
// that reads its manifests walks an entry without stamps, and its refresh
// records what it listed, so a later expiry judged from a listing, as when
// the role can no longer read them, is refreshed too.
func TestRunOneSync_AReadersRefreshRecordsTheStampsItListed(t *testing.T) {
	e := newUploadEmulator(t)
	p, _ := chainOfThree(t, e)
	denied := p.s3Client
	p.s3Client = manifestReadRole(e.s3, "writers/w1")
	dropEntryStamps(t, p)
	requireCacheCycle(t, p) // refreshed from the walk

	p.s3Client = denied
	expireEntry(t, p)
	res := requireCacheCycle(t, p)
	assert.True(t, res.NoChanges)
	assert.Empty(t, heartbeatWarning(res))
}

// TestRunOneSync_ADeletionOnlyVersionRecordsItsStamp (#1830): the version a
// cycle whose only change was deletions writes is in the chain the next
// expiry judges, so its stamp is recorded too.
func TestRunOneSync_ADeletionOnlyVersionRecordsItsStamp(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.trackDeletes = true
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	res := requireCacheCycle(t, p)
	require.False(t, res.NoChanges)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	require.Empty(t, vs[1].Files, "the test needs a deletion-only version")

	expireEntry(t, p)
	res = requireCacheCycle(t, p)
	assert.True(t, res.NoChanges)
	assert.Empty(t, heartbeatWarning(res))
}

// TestRunOneSync_AnExpiryAfterABalanceAndAPruneSaysWhatItCantTell pins
// #1830's wording. A balance of v1 replaced the chunk the entry names, and a
// prune then compacted v2 and removed v1's manifest. Nothing is lost, but
// the expiry said "1 of the … data objects it names is no longer in …", as
// of lost data. The writer can't tell a balance's rewrite from a loss once
// the manifest is gone, so the full version stands, and the warning says so.
func TestRunOneSync_AnExpiryAfterABalanceAndAPruneSaysWhatItCantTell(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	// Over direct mode's 5 MB average, so both versions are chunked, and the
	// prune can compact them.
	want := map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	want["c.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	require.False(t, requireCacheCycle(t, p).NoChanges)
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	e.pruneKeepLast(t, p.prefix, vs[0].DatasetID, "1")
	expireEntry(t, p)

	w := requireFullExpiry(t, p)
	assert.Contains(t, w, "no longer in")
	assert.Contains(t, w, "the manifest of upload "+v1+", which held them, is gone too")
	assert.Contains(t, w, "cargoship balance --execute")
	assertDatasetRestores(t, e, p.prefix, want)
}
