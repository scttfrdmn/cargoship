//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_AnExpiryAfterABalanceThatKeptEveryChunkIsOneFullVersion
// pins #1859 on #1843's review round 3 (I1) repro. v1 stored a.dat to d.dat
// in shard-0/chunk-0, and v2 changed all four, so the entry, the dataset as
// of v2, names none of v1's objects: the merged chain keeps only the chunks a
// file it keeps is in. A balance of v1 then moved three files and kept
// chunk-0, so every object the entry names is stored, and only v1's manifest,
// which isn't the one the writer recorded, says anything changed. #1843
// round 2 took that, beside the balance's chunk-rebalance-*, for a balance,
// and refreshed. An interrupted balance's chunk beside a manifest written
// over outside CargoShip lists the same (#1859 case 2), so it is replaced:
// the expiry uploads one full version, whose warning says a balance leaves
// that too, and the next expiry refreshes.
func TestRunOneSync_AnExpiryAfterABalanceThatKeptEveryChunkIsOneFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{}
	for _, name := range []string{"a.dat", "b.dat", "c.dat", "d.dat"} {
		want[name] = randomText(t, 5<<20+1<<19)
	}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	for name := range want {
		want[name] = randomText(t, 5<<20+1<<19)
		touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
	}
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)

	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.NotEmpty(t, balanceChunks(t, e, p.prefix, v1), "the balance stored chunks of its own:\n%s", out)
	require.Contains(t, e.keysUnder(t, p.prefix, v1), p.prefix+"/uploads/"+v1+"/shard-0/chunk-0.tar.zst",
		"the balance kept v1's chunk:\n%s", out)
	assertDatasetRestores(t, e, p.prefix, want)
	expireEntry(t, p)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	requireFullVersionOver(t, e, p, res, v1, want)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 3, "one full version")

	expireEntry(t, p)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.Empty(t, heartbeatWarning(res))
	assert.Equal(t, deltaSourceCache, res.DeltaSource, "the full version's entry is refreshed")
	assert.True(t, res.NoChanges)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 3, "only one full version")
}

// TestRewrittenOrLost_AVersionsOwnChunkTheEntryDoesntNameIsNoLoss pins
// #1843's review round 3 on rewrittenOrLost (#1757 round 2). v1 stored
// chunk-0 and chunk-1,
// v2 replaced every file of chunk-0, and a balance of v1 vacated chunk-1, so
// the entry names chunk-1, which is gone, and not chunk-0, which is stored
// beside the balance's chunk. A ghostship cycle at a test's sizes packs a
// version into one chunk, so the objects are stored by hand.
func TestRewrittenOrLost_AVersionsOwnChunkTheEntryDoesntNameIsNoLoss(t *testing.T) {
	const v1, v2 = "20261207-00000000000000a1", "20261207-00000000000000b2"
	e := newUploadEmulator(t)
	ctx := context.Background()
	prefix := "writers/w1"
	root := prefix + "/uploads/" + v1 + "/"
	for _, k := range []string{manifest.ManifestFileNameGZ, "shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-2.tar.zst"} {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(root + k),
			Body: strings.NewReader("x")})
		require.NoError(t, err)
	}
	entry := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: v2, Bucket: e.bucket, Prefix: prefix,
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{
			{ID: 0, ShardID: 0, S3Key: "uploads/" + v2 + "/shard-0/chunk-0.tar.zst"},
			{ID: 1, ShardID: 1, S3Key: "uploads/" + v1 + "/shard-1/chunk-1.tar.zst"},
		},
		Files: []manifest.FileEntry{
			{Path: "a.dat", ChunkID: 0, S3Key: "uploads/" + v2 + "/shard-0/chunk-0.tar.zst"},
			{Path: "b.dat", ChunkID: 1, S3Key: "uploads/" + v1 + "/shard-1/chunk-1.tar.zst"},
		}}
	missing := []string{root + "shard-1/chunk-1.tar.zst"}
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix}

	lost, unjudged, found, err := rewrittenOrLost(ctx, p, entry, missing, nil)
	require.NoError(t, err)
	assert.Empty(t, lost, "v1's own chunk-0 is no evidence: a balance rewrote it")
	assert.Empty(t, unjudged)
	require.Len(t, found, 1)
	assert.Equal(t, v1, found[0].uploadID)

	// A record of v1 that doesn't list chunk-0 says it was stored since.
	recorded := map[string][]string{v1: {root + "shard-1/chunk-rebalance-2.tar.zst"}}
	lost, _, found, err = rewrittenOrLost(ctx, p, entry, missing, recorded)
	require.NoError(t, err)
	assert.Equal(t, missing, lost)
	assert.Empty(t, found)
}
