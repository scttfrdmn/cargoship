//go:build integration

package cmd

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// balancedWriter is a write-only writer whose first version, v1, two 5.5 MB
// files packed into one chunk over four shards, `balance --execute` then
// rewrote: the cached chunk is vacated and chunk-rebalance-N chunks hold
// the files.
func balancedWriter(t *testing.T, e *uploadEmulator) (p syncRunParams, src, v1 string, want map[string]string) {
	t.Helper()
	ctx := context.Background()
	want = map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src = writeSourceTree(t, want)
	p = fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 = first.Result.UploadID
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
	require.NotEmpty(t, balanceChunks(t, e, p.prefix, v1))
	return p, src, v1, want
}

// balanceChunks returns the chunk-rebalance-N keys stored under upload id.
func balanceChunks(t *testing.T, e *uploadEmulator, prefix, id string) []string {
	t.Helper()
	var out []string
	for _, k := range e.keysUnder(t, prefix, id) {
		if strings.HasPrefix(path.Base(k), "chunk-rebalance-") {
			out = append(out, k)
		}
	}
	return out
}

// deleteKeys removes keys from the emulator's bucket.
func deleteKeys(t *testing.T, e *uploadEmulator, keys ...string) {
	t.Helper()
	for _, k := range keys {
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
	}
}

// rewritesRecordPath is where the manifest cache keeps the listing of the
// versions a writer found rewritten: beside the source's one cache entry.
func rewritesRecordPath(t *testing.T, p syncRunParams) string {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "one cache entry")
	return strings.TrimSuffix(entries[0], ".json") + ".rewrites"
}

// assertFullVersion checks that the newest version stored under p.prefix is
// a full version chained to nothing, and that the dataset restores.
func assertFullVersion(t *testing.T, e *uploadEmulator, p syncRunParams, n int, want map[string]string) {
	t.Helper()
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, n)
	assert.Empty(t, vs[n-1].PreviousManifestID, "the new version must not chain to the version that lost data")
	assert.Equal(t, manifest.SyncTypeFull, vs[n-1].SyncType)
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_RewrittenAncestorThatLosesDataGivesAFullVersion pins
// #1758's round-4 review. A cycle that found v1 rewritten by a balance built
// on it, and the next change chained v2 to it. The writer can't read v1's
// rebalanced manifest, so what it listed of v1 is all it knows of v1's data.
// When v1's balance chunks were then lost, the cycle after built on v2,
// whose own data is whole, and recorded v1's files as stored: they didn't
// restore. A cycle that finds an object of that listing gone uploads a full
// version.
func TestRunOneSync_RewrittenAncestorThatLosesDataGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	want["b.dat"] = "cargoship-test b, version two\n"
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	require.Equal(t, v1, vs[1].PreviousManifestID, "v2 builds on the balanced v1")

	// v1's balance chunks, which hold a.dat, are lost.
	deleteKeys(t, e, balanceChunks(t, e, p.prefix, v1)...)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "a.dat, which v1 held when this writer listed it, is gone")
	assert.Contains(t, res.ParentWarning, v1)
	assert.Contains(t, res.ParentWarning, "chunk-rebalance-", "it names an object that is gone")
	// #1802: v2 builds on v1, so a delete of v1 is refused, and the warning
	// says so rather than to finish one.
	assert.Contains(t, res.ParentWarning, "refuses while versions build on upload "+v1+", and names them")
	assert.NotContains(t, res.ParentWarning, "finish it with")
	assertFullVersion(t, e, p, 3, want)

	// The full version builds on nothing, so the listing is done with.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning)
	_, err = os.Stat(rewritesRecordPath(t, p))
	assert.ErrorIs(t, err, os.ErrNotExist, "a full version clears the record")
}

// TestRunOneSync_RewrittenParentThatLosesDataGivesAFullVersion: the same
// for the cached parent itself (#1758 round 4). A cycle built on v1 as
// rewritten, and changed nothing, so the next cycle finds v1 again. A balance
// chunk it listed is gone since, but what is left still has a balance's
// shape, so without the listing the cycle built on v1 again.
func TestRunOneSync_RewrittenParentThatLosesDataGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1, want := balancedWriter(t, e)

	dry := p
	dry.dryRun = true
	_, err := runOneSync(ctx, dry)
	require.NoError(t, err)
	_, err = os.Stat(rewritesRecordPath(t, p))
	assert.ErrorIs(t, err, os.ErrNotExist, "a dry run records nothing")

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	_, err = os.Stat(rewritesRecordPath(t, p))
	assert.NoError(t, err, "the listing of the rewritten version is recorded")

	// What is left after the loss must still have a balance's shape, or
	// #1638's check alone catches it: another balance chunk is stored, or a
	// stray under a balance's name, numbered above the version's chunks and
	// in one of its shards, is.
	chunks := balanceChunks(t, e, p.prefix, v1)
	t.Logf("balance chunks: %v", chunks)
	lost := chunks[0]
	if len(chunks) == 1 {
		ext := ".tar"
		if strings.HasSuffix(lost, ".tar.zst") {
			ext = ".tar.zst"
		}
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(path.Dir(lost) + "/chunk-rebalance-99" + ext), Body: strings.NewReader("x")})
		require.NoError(t, err)
	}
	deleteKeys(t, e, lost)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "a balance chunk this writer listed is gone")
	assert.Contains(t, res.ParentWarning, v1)
	assert.Contains(t, res.ParentWarning, path.Base(lost), "it names the object that is gone")
	// #1802: no version builds on the parent, so its delete isn't refused.
	assert.Contains(t, res.ParentWarning, "was interrupted, finish it with `cargoship delete ")
	assert.NotContains(t, res.ParentWarning, "--allow-dependents")
	assertFullVersion(t, e, p, 2, want)
}

// TestRunOneSync_UnusableRewriteRecordGivesAFullVersion: a record of the
// listings that can't be read can't vouch for the versions this writer
// found rewritten, so the cycle uploads a full version, and says why
// (#1758 round 4). #1802: the full version clears the record, so the next
// cycle is back to normal, not another full version. #3170 review, round
// 4, rule C: a damaged one too, a cache's record, which the full version
// S3's stamp confirms stored holds the place of (ClearRewrites), and the
// cycle's heartbeat says so, once. Round 3 kept it, so every cycle uploaded
// every file again as a full version, until it was removed by hand.
func TestRunOneSync_UnusableRewriteRecordGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, _, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)

	record := rewritesRecordPath(t, p)
	require.NoError(t, os.WriteFile(record, []byte("{not json"), 0o600))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges)
	assert.Contains(t, res.ParentWarning, "can't be used")
	assertFullVersion(t, e, p, 2, want)

	assert.Equal(t, 1, strings.Count(res.CacheReplaced, "removed the manifest cache's record of the versions found "+
		"rewritten, "+record+", which was damaged"), "the record is cleared, and the heartbeat says so, once")
	assert.NotContains(t, res.ParentWarning, "couldn't be cleared")
	assert.NoFileExists(t, record, "the full version clears it")
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges, "the next cycle builds on the full version")
	assert.Empty(t, res.ParentWarning, "and says nothing of the record again")
	require.NoError(t, os.WriteFile(filepath.Join(p.sourcePath, "new-3170.txt"), []byte("cargoship-test 3170\n"), 0o600))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, manifest.SyncTypeIncremental, res.SyncType, "and a change is an incremental version on it")
}

// TestRunOneSync_LostChunkBesideAStrayBalanceNameIsNotARewrite pins the
// reviewer's example in #1758's round-4 review: chunk-0, the version's one
// chunk, is lost, and shard-9/chunk-rebalance-0.tar is stored beside it. A
// balance numbers its chunks above every chunk of the version, and puts
// them in the version's own shards, so that object isn't one: the data is
// lost, and the cycle uploads a full version.
func TestRunOneSync_LostChunkBesideAStrayBalanceNameIsNotARewrite(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	stored, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	require.Len(t, stored.Chunks, 1)
	require.Equal(t, 0, stored.Chunks[0].ID)

	dropUploadData(t, e, p.prefix, v1, path.Base(stored.Chunks[0].S3Key))
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadsPrefix(p.prefix) + v1 + "/shard-9/chunk-rebalance-0.tar"), Body: strings.NewReader("x")})
	require.NoError(t, err)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "the cached chunk is gone")
	assert.Contains(t, res.ParentWarning, "missing")
	assert.NotContains(t, res.ParentWarning, "rewritten")
	assertFullVersion(t, e, p, 2, want)
}
