//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_AnExpiryAfterABalanceThatLeftTheCachedChunksIsRefreshed pins
// #1843's review round 2. A balance rewrites the manifest of the version it
// balances, so the listing no longer shows the object the entry records. It
// was judged a balance's rewrite only when a data object the entry names was
// gone, as a balance that vacates a chunk and deletes it leaves it. One that
// moves files out of a chunk it keeps, or whose delete of a vacated chunk
// failed, leaves every object the entry names, so the version was judged
// replaced: the cycle uploaded a full version, warning that its manifest
// "has been replaced". It is now judged as balanced or not in both cases:
// by the chunk-rebalance chunks under the version's root the entry doesn't
// name.
func TestRunOneSync_AnExpiryAfterABalanceThatLeftTheCachedChunksIsRefreshed(t *testing.T) {
	for _, c := range []struct {
		name  string
		files int
		// keep puts the chunks the balance vacated back, as a delete of them
		// that failed leaves them.
		keep bool
	}{
		{"the balance moved files out of a chunk it kept", 4, false},
		{"the balance's delete of a vacated chunk failed", 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{}
			for i := range c.files {
				want[string(rune('a'+i))+".dat"] = randomText(t, 5<<20+1<<19)
			}
			src := writeSourceTree(t, want)
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
			p.shardCount = 4
			first, err := runOneSync(ctx, p)
			require.NoError(t, err)
			v1 := first.Result.UploadID
			before := map[string][]byte{}
			for _, k := range e.keysUnder(t, p.prefix, v1) {
				if !isManifestObjectKey(k) {
					before[k] = e.objectBody(t, k)
				}
			}
			out, err := e.balance(t, p.prefix, v1, nil, "--execute")
			require.NoError(t, err, out)
			t.Log(out)
			require.NotEmpty(t, balanceChunks(t, e, p.prefix, v1), "the balance stored chunks of its own")
			if c.keep {
				require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated a chunk:\n%s", out)
				for k, body := range before {
					e.putObject(t, k, string(body))
				}
			}
			after := map[string]bool{}
			for _, k := range e.keysUnder(t, p.prefix, v1) {
				after[k] = true
			}
			for k := range before {
				require.True(t, after[k], "every object the entry names is still stored: %s", k)
			}
			assertDatasetRestores(t, e, p.prefix, want)
			expireEntry(t, p)

			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
			assert.Empty(t, heartbeatWarning(res))
			assert.Equal(t, deltaSourceCache, res.DeltaSource, "a balance rewrote the version: the entry is refreshed")
			assert.True(t, res.NoChanges)
			assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")
			assert.Equal(t, []string{v1}, recordedRewrites(t, p), "the rewrite is recorded, as one found by its missing objects is")
		})
	}
}

// TestRunOneSync_AnExpiredManifestTheWalkReadIsAsItStands pins #1843's review
// round 2 (N3): a version whose manifest the walk read before S3 denied it a
// later one is judged by what it read, so a manifest rewritten in place since
// the entry recorded it, which reads, isn't taken for a replacement.
func TestRunOneSync_AnExpiredManifestTheWalkReadIsAsItStands(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, vs := chainOfThree(t, e)
	head := vs[2]
	manifests := manifestObjectsOnly(p.prefix)
	p.s3Client = fleetRoleS3(e.s3, "writers/w1", func(key string) bool { // the head's manifest, and no other
		return manifests(key) && strings.HasPrefix(key, p.prefix+"/uploads/"+head.UploadID+"/")
	})
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, head.UploadID)
	require.NoError(t, err)
	m.Hostname += "-rewritten" // other bytes, which still read as the version
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	_, err = manifest.DownloadFromS3(ctx, p.s3Client, e.bucket, p.prefix, vs[1].UploadID)
	require.True(t, isAccessDenied(err), "the walk is denied the version before the head: %v", err)

	res := requireCacheCycle(t, p)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.True(t, res.NoChanges, "the walk read the head as it stands")
	assert.Empty(t, heartbeatWarning(res))
}

// TestRunOneSync_ARefreshRecordsTheManifestAtTheRecordedKey pins #1843's
// review round 2 (N3): a version with two final manifests listed, as a stray
// manifest.json beside its manifest.json.gz, is recorded at the key the
// entry records, so a later overwrite of that manifest still shows.
func TestRunOneSync_ARefreshRecordsTheManifestAtTheRecordedKey(t *testing.T) {
	e := newUploadEmulator(t)
	p, vs := chainOfThree(t, e)
	v1 := vs[0].UploadID
	e.putObject(t, p.prefix+"/uploads/"+v1+"/"+manifest.ManifestFileName, "cargoship-test a stray manifest.json")
	res := requireCacheCycle(t, p)
	require.True(t, res.NoChanges, "the expiry is refreshed")
	require.Empty(t, heartbeatWarning(res))

	e.putObject(t, manifestKeyOf(p.prefix, v1), "cargoship-test garbage")
	expireEntry(t, p)
	w := requireFullExpiry(t, p)
	assert.Contains(t, w, "the manifest of upload "+v1+", which a restore of it reads, has been replaced")
}
