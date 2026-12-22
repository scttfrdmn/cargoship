//go:build integration

package cmd

import (
	"context"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_RefusesAnIncrementalThatListsItsAncestorsChunk pins the review
// of #2665, round 4, finding 5. v1 stored a.dat, and v2, an incremental
// version over the same two shards, g.dat and h.dat. v2 also lists a.dat in
// v1's chunk, as an incremental version can list a file in its ancestor's
// chunk, and that chunk is keyed outside uploads/<id>/, as a layout this
// release doesn't attribute keys one. A balance took the manifest for one no
// merge wrote, so every entry for its own: it counted a.dat as v2's, could
// move it, writing it again under v2's root, and delete v1's chunk once it
// was vacated, which #2659 is to close. A version with a previous one may
// list that one's entries, so --execute and the dry run refuse, before
// anything is read or written.
func TestBalance_RefusesAnIncrementalThatListsItsAncestorsChunk(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "balance-incremental-ancestor-2665"
	// a.dat is the smallest file, so the plan, which moves the smallest
	// files of an overloaded shard first, moves it.
	want := map[string]string{"a.dat": randomText(t, 1<<19)}
	src := writeSourceTree(t, want)
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "2"))
	want["g.dat"], want["h.dat"] = randomText(t, 1<<20), randomText(t, 1<<20)
	touchFile(t, src, "g.dat", want["g.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "h.dat", want["h.dat"], time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "2"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0].UploadID, vs[1].UploadID
	require.Equal(t, v1, vs[1].PreviousManifestID, "v2 is an incremental version of v1")

	// v1's chunk moves outside uploads/<id>/, and both manifests name it
	// there.
	m1 := e.manifestOf(t, prefix, v1)
	under := "uploads/" + v1 + "/"
	moved := map[string]string{}
	for i := range m1.Chunks {
		c := &m1.Chunks[i]
		if rest, ok := strings.CutPrefix(c.S3Key, under); ok {
			moved[c.S3Key] = "legacy/" + v1 + "/" + rest
			c.S3Key = moved[c.S3Key]
		}
	}
	require.Len(t, moved, 1, "v1 stored one chunk")
	var a manifest.FileEntry
	for i := range m1.Files {
		f := &m1.Files[i]
		if to, ok := moved[f.S3Key]; ok {
			f.S3Key = to
		}
		if path.Base(f.Path) == "a.dat" {
			a = *f
		}
	}
	require.True(t, strings.HasPrefix(a.S3Key, "legacy/"), "a.dat is in v1's chunk: %s", a.S3Key)
	var legacy string
	for from, to := range moved {
		legacy = manifest.ResolveObjectKey(m1.Prefix, m1.Bucket, to)
		_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(legacy),
			CopySource: aws.String(e.bucket + "/" + manifest.ResolveObjectKey(m1.Prefix, m1.Bucket, from))})
		require.NoError(t, err)
		deleteKeys(t, e, manifest.ResolveObjectKey(m1.Prefix, m1.Bucket, from))
	}
	require.NoError(t, m1.UploadToS3(ctx, e.s3, true))

	// v2 lists a.dat in v1's chunk, with its own files, all in shard 0.
	m2 := e.manifestOf(t, prefix, v2)
	a.ShardID = 0
	m2.Files = append(m2.Files, a)
	for _, c := range m1.Chunks {
		if c.S3Key == a.S3Key {
			m2.Chunks = append(m2.Chunks, c)
		}
	}
	for i := range m2.Files {
		m2.Files[i].ShardID = 0
	}
	m2.RecomputeShardStats()
	require.NoError(t, m2.UploadToS3(ctx, e.s3, true))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	restoresAll(t, url, want)

	for _, args := range [][]string{{"--execute", "--yes"}, {"--dry-run"}} {
		out, err := e.balance(t, prefix, v2, nil, append(args, "--threshold", "1.01")...)
		_, gone := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(legacy)})
		assert.NoError(t, gone, "%v: v1's chunk is where it was:\n%s", args, out)
		after := e.manifestOf(t, prefix, v2)
		for _, f := range after.Files {
			if path.Base(f.Path) == "a.dat" {
				assert.Equal(t, a, f, "%v: a.dat's entry is as it was", args)
			}
		}
		for _, k := range e.keysUnder(t, prefix, v2) {
			assert.NotContains(t, k, "chunk-rebalance", "%v wrote nothing", args)
		}
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Contains(t, err.Error(), "refusing to rebalance: ")
		assert.Contains(t, err.Error(), "legacy/"+v1+"/")
		assert.Contains(t, err.Error(), "nothing was read or written")
	}
	restoresAll(t, url, want)
}
