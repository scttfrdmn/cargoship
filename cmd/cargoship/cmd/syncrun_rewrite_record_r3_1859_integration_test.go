//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// etagOf returns the ETag S3 reports for key, without its quotes.
func etagOf(t *testing.T, e *uploadEmulator, key string) string {
	t.Helper()
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	return strings.Trim(aws.ToString(head.ETag), `"`)
}

// TestRunOneSync_AManifestPutOverARecordedCompactionIsAFullVersion pins
// #2005's review round 3, the reviewer's repro. A `dataset prune` compacted
// v2, a version a balance rewrote and the writer recorded, and a cycle after
// it built on the compaction (#2005 review F2), but kept the manifest it had
// recorded first, the balance's. The compaction's backup is a copy of that
// manifest, of its size, and stays, so it vouched for any manifest put at
// v2's key after: v2's manifest from before the balance, put back, was built
// on, and the dataset no longer restored (the chunk the balance vacated is
// gone). A compaction the writer judges is recorded as listed, the new first
// sight, so a manifest put over it isn't one recorded, and the backup isn't
// of the size of the one that is.
//
// Round 4 (#1859 issuecomment-7509350629): the cadences mixed. An expiry
// records the balance with the entry's stamp of v2's manifest from before
// it, a cycle within the entry's age records the compaction, and at the
// next expiry, the stamp, the backup of its size and a manifest that isn't
// the one stamped judged the put-back a compaction, by the stamp. The
// record's mark of the compaction is newer, so it is checked first.
func TestRunOneSync_AManifestPutOverARecordedCompactionIsAFullVersion(t *testing.T) {
	for _, c := range []struct {
		name    string
		expired [3]bool // which of the three cycles re-validate an expired entry
	}{
		{"within the entry's age", [3]bool{}},
		{"at the expiry", [3]bool{true, true, true}},
		{"an expiry, a cycle within the entry's age, an expiry", [3]bool{true, false, true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v2, before := balancedSecondVersion(t, e)
			n := 0
			cycle := func() *syncRunResult {
				t.Helper()
				if c.expired[n] {
					expireEntry(t, p)
				}
				n++
				res, err := runOneSync(context.Background(), p)
				require.NoError(t, err)
				return res
			}
			res := cycle()
			require.Equal(t, deltaSourceCache, res.DeltaSource, "the balance rewrote v2: it is built on")
			require.Equal(t, []string{v2}, rewritesOf(t, p))

			pruneWriter(t, e, p, 1)
			key := p.prefix + "/uploads/" + v2 + "/" + manifest.ManifestFileNameGZ
			require.Contains(t, e.keysUnder(t, p.prefix, v2), key+preCompactBackupSuffix, "the prune compacted v2")
			res = cycle()
			assertBuiltOnCompacted(t, e, p, res, v2)
			rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
			require.NoError(t, err)
			require.Len(t, rs, 1)
			assert.Equal(t, etagOf(t, e, key), strings.Trim(rs[0].Manifests[key], `"`),
				"the compaction is recorded as the new first sight")

			e.putObject(t, key, string(before))
			res = cycle()
			w := heartbeatWarning(res)
			t.Logf("warning: %s; note: %s", w, res.CacheNote)
			assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the manifest put back isn't the compaction recorded")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// TestRunOneSync_AnInterruptedPrunesBackupVouchesForAPutBack pins a residual
// of #2005's review round 3, as ghost-ship.md states it. A `dataset prune`
// stopped after it stored a version's backup and before it wrote the
// compaction leaves the backup beside the manifest the writer recorded, and
// a listing doesn't tell that from a compaction. A manifest then put at the
// version's key, a copy of v2's from before the balance here, is taken for a
// compaction of the one recorded: the cycle builds on it, and records it.
// This pins what the writer does today, not what it should: the dataset as
// stored doesn't restore.
func TestRunOneSync_AnInterruptedPrunesBackupVouchesForAPutBack(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v2, before := balancedSecondVersion(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the balance rewrote v2: it is built on")
	require.Equal(t, []string{v2}, rewritesOf(t, p))

	key := p.prefix + "/uploads/" + v2 + "/" + manifest.ManifestFileNameGZ
	_, err = e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), CopySource: aws.String(e.bucket + "/" + key),
		Key: aws.String(key + preCompactBackupSuffix)})
	require.NoError(t, err)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)

	e.putObject(t, key, string(before))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.Equal(t, deltaSourceCache, res.DeltaSource, "the put-back is taken for a compaction")
	assert.True(t, res.NoChanges)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "no full version")
}

// fillRewrites saves a record of rewritten versions for p of an upload the
// dataset doesn't read, sized to within 300 bytes of what manifestcache reads
// a record up to, 16 MiB: a record of one more version can't be saved.
func fillRewrites(t *testing.T, p syncRunParams) {
	t.Helper()
	const limit = 16 << 20 // manifestcache's maxRewritesBytes
	const id = "20261101-00000000000000ff"
	k := cacheKeyFor(p)
	pad := strings.Repeat("x", 960)
	keyN := func(i int, pad string) string {
		return fmt.Sprintf("%s/uploads/%s/shard-0/chunk-%07d-%s.tar.zst", p.prefix, id, i, pad)
	}
	var objects []string
	for i := range limit / (len(keyN(0, pad)) + 3) {
		objects = append(objects, keyN(i, pad))
	}
	save := func() int64 {
		t.Helper()
		r := manifestcache.Rewrite{UploadID: id, At: time.Now(), Objects: objects}
		require.NoError(t, p.manifestCache.SaveRewrites(k, []manifestcache.Rewrite{r}))
		fi, err := os.Stat(p.manifestCache.RewritesPath(k))
		require.NoError(t, err)
		return fi.Size()
	}
	for objects = objects[:len(objects)-1]; ; {
		size := save()
		left := limit - size
		require.GreaterOrEqual(t, left, int64(0))
		if left < 300 {
			return
		}
		// One more key, of the length that leaves 100 to 300 bytes.
		n := int(left) - 200 - len(keyN(len(objects), "")) - 3
		require.Positive(t, n)
		objects = append(objects, keyN(len(objects), strings.Repeat("y", n)))
	}
}

// TestRevalidateExpired_ARecordThatCantBeSavedLeavesTheEntryExpired pins
// #2005's review F3's failed save (round 3, Low): an expiry that can't save
// its record of a version it found rewritten doesn't refresh the entry, so
// the next cycle lists it again, rather than trusting it for another 30 days
// with no record of the version. The record is filled to near the size it is
// read up to, so the version's record can't be added.
func TestRevalidateExpired_ARecordThatCantBeSavedLeavesTheEntryExpired(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1 := writeOnlyPackedWriter(t, e)
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
	expireEntry(t, p)
	fillRewrites(t, p)

	store := syncManifestStore{s3: p.s3Client, kms: p.enc.kmsClient, bucket: p.bucket, prefix: p.prefix}
	prev := resolvePreviousManifest(p, func() (*manifest.Manifest, error) {
		pred, err := resolveSyncPredecessor(ctx, store, p.sourcePath)
		return pred.dataset, err
	})
	require.NoError(t, prev.err)
	require.NotNil(t, prev.expired, "the entry expired")
	prev, chk, err := revalidateExpired(ctx, p, store, prev)
	require.NoError(t, err)
	require.Len(t, prev.rewritten, 1, "%+v", chk)
	t.Logf("note: %s", prev.note)
	assert.Contains(t, prev.note, "the versions it found rewritten couldn't be recorded")
	assert.Contains(t, prev.note, "so it wasn't saved refreshed, and the next cycle lists it again")

	_, err = p.manifestCache.Load(cacheKeyFor(p), 0)
	assert.True(t, errors.Is(err, manifestcache.ErrExpired), "the entry isn't refreshed: %v", err)
	rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	require.NoError(t, err)
	require.Len(t, rs, 1, "the record is as it was")
	assert.NotEqual(t, v1, rs[0].UploadID)
}
