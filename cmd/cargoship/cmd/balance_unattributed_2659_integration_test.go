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

// TestBalance_RefusesACompactedVersionWithAnEntryItCantAttribute pins the
// review of #2665, finding A. v1 stored a.dat, and v2, over the same two
// shards, g.dat and h.dat, each in its shard 0; dataset prune compacted v2,
// which lists a.dat with v1's chunk, and that chunk is keyed outside
// uploads/<id>/, as a layout this release doesn't attribute keys one. A
// balance took the entry to be v2's own (manifest.EntryOwners): it moved
// a.dat, writing it again under v2's root, and deleted v1's chunk once it
// was vacated, which #2659 was to close. It can't tell whose the entry is,
// so --execute and the dry run refuse, before anything is read or written.
func TestBalance_RefusesACompactedVersionWithAnEntryItCantAttribute(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "balance-unattributed-2659"
	want := map[string]string{"a.dat": randomText(t, 1<<20)}
	src := writeSourceTree(t, want)
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "2"))
	want["g.dat"], want["h.dat"] = randomText(t, 6<<20), randomText(t, 6<<20)
	touchFile(t, src, "g.dat", want["g.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "h.dat", want["h.dat"], time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "2"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0].UploadID, vs[1].UploadID
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+v2)

	// v1's chunk moves outside uploads/<id>/, and v2's manifest names it there.
	m := e.manifestOf(t, prefix, v2)
	under := "uploads/" + v1 + "/"
	moved := map[string]string{}
	for i := range m.Chunks {
		c := &m.Chunks[i]
		if rest, ok := strings.CutPrefix(c.S3Key, under); ok {
			moved[c.S3Key] = "legacy/" + v1 + "/" + rest
			c.S3Key = moved[c.S3Key]
		}
	}
	require.Len(t, moved, 1, "v2 lists v1's chunk")
	var a manifest.FileEntry
	for i := range m.Files {
		f := &m.Files[i]
		if to, ok := moved[f.S3Key]; ok {
			f.S3Key = to
		}
		if path.Base(f.Path) == "a.dat" {
			a = *f
		}
	}
	require.True(t, strings.HasPrefix(a.S3Key, "legacy/"), "a.dat is in v1's chunk: %s", a.S3Key)
	var shared bool
	for _, f := range m.Files {
		shared = shared || (path.Base(f.Path) != "a.dat" && f.ShardID == a.ShardID)
	}
	require.True(t, shared, "the test needs a.dat in the shard ID of v2's files")
	var legacy string
	for from, to := range moved {
		legacy = manifest.ResolveObjectKey(m.Prefix, m.Bucket, to)
		_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(legacy),
			CopySource: aws.String(e.bucket + "/" + manifest.ResolveObjectKey(m.Prefix, m.Bucket, from))})
		require.NoError(t, err)
		deleteKeys(t, e, manifest.ResolveObjectKey(m.Prefix, m.Bucket, from))
	}
	// The review of #2665, round 6: first as a prune before v0.55.0 stored
	// it, which records nothing of the compaction.
	require.NotNil(t, m.Compaction, "this build's compaction records itself")
	record := m.Compaction
	m.Compaction = nil
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	restoresAll(t, url, want)

	bak := prefix + "/uploads/" + v2 + "/" + manifest.ManifestFileNameGZ + manifest.CompactionBackupSuffix
	for _, tc := range []struct {
		args []string
		told string
	}{
		// The review of #2665, round 4: told by the backup prune keeps.
		{[]string{"--execute", "--yes"}, "dataset prune compacted " + v2 + " (its backup is s3://"},
		{[]string{"--dry-run"}, "dataset prune compacted " + v2 + " (its backup is s3://"},
		// Round 6: by what it records, with its backup gone, as prune's
		// advice before v0.55.0 said to delete it.
		{[]string{"--execute", "--yes"}, "dataset prune compacted " + v2 + " (its manifest records it"},
		{[]string{"--dry-run"}, "dataset prune compacted " + v2 + " (its manifest records it"},
	} {
		args := tc.args
		if strings.Contains(tc.told, "records it") && e.manifestOf(t, prefix, v2).Compaction == nil {
			m.Compaction = record
			require.NoError(t, m.UploadToS3(ctx, e.s3, true))
			deleteKeys(t, e, bak)
		}
		out, err := e.balance(t, prefix, v2, nil, append(args, "--threshold", "1.5")...)
		assert.Contains(t, out, tc.told)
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
