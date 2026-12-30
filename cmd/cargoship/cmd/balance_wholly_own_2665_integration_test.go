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

// TestBalance_AnUploadNoMergeWroteIsItsOwn pins the review of #2665, round
// 3, finding 2, and #3010. An upload that no merge wrote, imbalanced over
// four shards, as a release before v0.31.0 recorded it (no dataset), whose
// chunk is keyed outside uploads/<id>/, in a layout EntryOwners doesn't
// recognize: balance --execute and --dry-run refused it as they refuse a
// compacted version with such an entry, one whose upload can't be told.
// Only a merge of a chain lists another upload's entries, so every entry of
// this one is its own, and the analysis counts it. But no release stores a
// chunk outside its upload's root, and a manifest rewritten by anyone who
// may write under the prefix can name another dataset's object so, which a
// balance moved files out of and deleted (#3010): --execute and --dry-run
// refuse it, naming the chunk, and nothing is read or written.
func TestBalance_AnUploadNoMergeWroteIsItsOwn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-wholly-own-2665"
	want := map[string]string{"a.dat": randomText(t, 16<<10), "b.dat": randomText(t, 16<<10)}
	id, m, moved := uploadNoMergeWrote(t, e, prefix, want)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	before := e.keys(t, prefix)

	out, err := runOut(t, NewBalanceCmd(), url, "--format", "json", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, `"UnattributedEntries": 0`, "the analysis takes every entry for the upload's own")

	for _, args := range [][]string{{"--dry-run", "--threshold", "1.01"}, {"--execute", "--yes", "--threshold", "1.01"}} {
		out, err := e.balance(t, prefix, id, nil, args...)
		said := out
		if err != nil {
			said += err.Error()
		}
		require.Error(t, err, "%v: %s", args, out)
		assert.NotContains(t, said, "can't tell which upload stored", "%v: its entries are its own", args)
		for _, to := range moved {
			assert.Contains(t, said, "s3://"+e.bucket+"/"+manifest.ResolveObjectKey(m.Prefix, m.Bucket, to)+
				": outside this upload's root, in no upload root", "%v names the chunk", args)
		}
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing is written or deleted", args)
	}
	restoresAll(t, url, want)
}
