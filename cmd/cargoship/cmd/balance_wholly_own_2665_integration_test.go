//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// uploadNoMergeWrote uploads want under prefix, two files over four shards
// in one chunk, as a release before v0.31.0 recorded it (no dataset), and
// moves that chunk outside uploads/<id>/, to a layout EntryOwners doesn't
// recognize, with the manifest naming it there. It returns the upload's ID,
// its manifest and the keys moved, from each one's old key.
func uploadNoMergeWrote(t *testing.T, e *uploadEmulator, prefix string, want map[string]string) (string, *manifest.Manifest, map[string]string) {
	t.Helper()
	ctx := context.Background()
	_, err := e.upload(t, writeSourceTree(t, want), prefix, "--direct-upload=false", "--shard-count", "4")
	require.NoError(t, err)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))

	m := e.manifestOf(t, prefix, id)
	require.Len(t, m.Chunks, 1, "2 files over 4 shards is one chunk, which the balance vacates")
	m.DatasetID, m.VersionOrdinal = "", 0 // no dataset, as before v0.31.0
	under := "uploads/" + id + "/"
	moved := map[string]string{}
	for i := range m.Chunks {
		c := &m.Chunks[i]
		rest, ok := strings.CutPrefix(c.S3Key, under)
		require.True(t, ok, "the upload keys its chunk under its root: %s", c.S3Key)
		moved[c.S3Key] = "legacy/" + id + "/" + rest
		c.S3Key = moved[c.S3Key]
	}
	for i := range m.Files {
		f := &m.Files[i]
		to, ok := moved[f.S3Key]
		require.True(t, ok, "%s is in the chunk: %s", f.Path, f.S3Key)
		f.S3Key = to
	}
	for from, to := range moved {
		at := manifest.ResolveObjectKey(m.Prefix, m.Bucket, to)
		_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(at),
			CopySource: aws.String(e.bucket + "/" + manifest.ResolveObjectKey(m.Prefix, m.Bucket, from))})
		require.NoError(t, err)
		deleteKeys(t, e, manifest.ResolveObjectKey(m.Prefix, m.Bucket, from))
	}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, want)
	return id, m, moved
}

// TestBalance_BalancesAnUploadNoMergeWrote pins the review of #2665, round
// 3, finding 2. An upload that no merge wrote, imbalanced over four shards,
// as a release before v0.31.0 recorded it (no dataset), whose chunk is
// keyed outside uploads/<id>/, in a layout EntryOwners doesn't recognize:
// balance --execute and --dry-run refused it, as they refuse a compacted
// version with such an entry, with no flag past it. Only a merge of a chain
// lists another upload's entries, so every entry of this one is its own: it
// balances, and its files move to new chunks under uploads/<id>/, or stay in
// the chunk they were in, which is deleted once vacated (#2659).
func TestBalance_BalancesAnUploadNoMergeWrote(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-wholly-own-2665"
	want := map[string]string{"a.dat": randomText(t, 16<<10), "b.dat": randomText(t, 16<<10)}
	id, m, moved := uploadNoMergeWrote(t, e, prefix, want)
	under := "uploads/" + id + "/"
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	out, err := e.balance(t, prefix, id, nil, "--dry-run", "--threshold", "1.01")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "refus", "the dry run plans the balance")

	out, err = e.balance(t, prefix, id, nil, "--execute", "--yes", "--threshold", "1.01")
	require.NoError(t, err, out)
	requireMovedFiles(t, out)

	after := e.manifestOf(t, prefix, id)
	named := map[string]bool{}
	for _, f := range after.Files {
		named[f.S3Key] = true
		if strings.HasPrefix(f.S3Key, "legacy/") {
			continue // it stayed in the chunk it was in
		}
		assert.True(t, strings.HasPrefix(f.S3Key, under+"shard-") && strings.Contains(f.S3Key, "/chunk-rebalance-"),
			"%s moved to a new chunk under the upload's root: %s", f.Path, f.S3Key)
	}
	keys := e.keys(t, prefix)
	for to := range named {
		assert.Contains(t, keys, manifest.ResolveObjectKey(after.Prefix, after.Bucket, to), "the chunk %s is stored", to)
	}
	for _, to := range moved {
		if !named[to] {
			assert.NotContains(t, keys, manifest.ResolveObjectKey(m.Prefix, m.Bucket, to), "the chunk %s it vacated is deleted", to)
		}
	}
	r := manifest.NewValidator(after).Validate()
	assert.True(t, r.Valid, "%v", r.Errors)
	restoresAll(t, url, want)
}
