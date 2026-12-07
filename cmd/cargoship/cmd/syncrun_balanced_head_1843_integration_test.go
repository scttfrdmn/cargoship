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

// TestRewrittenOrLost_TheHeadHasNoUnnamedOwnChunk pins #1843's review round
// 3 (R18): an expired entry is the dataset as of its head, so it names every
// chunk the head stored, and an object under the head's root it doesn't
// name is judged as checkCachedParent judges one under the parent's: none
// is the head's own. A balance of the head vacated chunk-0 and stored
// chunk-rebalance-5, and beside them is chunk-3, which no balance numbers so
// and the entry doesn't name. It was taken for one of the head's own chunks,
// so the head was found balanced; as for the parent, it is lost data. The
// objects are stored by hand, as in
// TestRewrittenOrLost_AVersionsOwnChunkTheEntryDoesntNameIsNoLoss.
func TestRewrittenOrLost_TheHeadHasNoUnnamedOwnChunk(t *testing.T) {
	const head = "20261207-00000000000000c3"
	prefix := "writers/w1"
	root := prefix + "/uploads/" + head + "/"
	for _, c := range []struct {
		name string
		// stored says whether chunk-0, which the entry names, is still
		// stored: a balance that moves files out of a chunk it keeps leaves
		// it, so only the head's manifest says it was rewritten
		// (balancedReplacements).
		stored bool
	}{
		{"its data objects are gone (rewrittenOrLost)", false},
		{"its manifest was replaced (balancedReplacements)", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			keys := []string{manifest.ManifestFileNameGZ, "shard-1/chunk-rebalance-5.tar.zst", "shard-0/chunk-3.tar.zst"}
			if c.stored {
				keys = append(keys, "shard-0/chunk-0.tar.zst")
			}
			for _, k := range keys {
				_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(root + k),
					Body: strings.NewReader("x")})
				require.NoError(t, err)
			}
			entry := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: head, Bucket: e.bucket, Prefix: prefix,
				Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
				Chunks: []manifest.ChunkEntry{{ID: 0, ShardID: 0, S3Key: "uploads/" + head + "/shard-0/chunk-0.tar.zst"}},
				Files:  []manifest.FileEntry{{Path: "a.dat", ChunkID: 0, S3Key: "uploads/" + head + "/shard-0/chunk-0.tar.zst"}}}
			p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix}

			if !c.stored {
				missing := []string{root + "shard-0/chunk-0.tar.zst"}
				lost, unjudged, found, err := rewrittenOrLost(ctx, p, entry, missing, nil)
				require.NoError(t, err)
				assert.Equal(t, missing, lost, "chunk-3 isn't one of the head's own chunks")
				assert.Empty(t, unjudged)
				assert.Empty(t, found)
				return
			}
			still, found, err := balancedReplacements(ctx, p, entry, []string{head}, nil)
			require.NoError(t, err)
			assert.Equal(t, []string{head}, still, "chunk-3 isn't one of the head's own chunks")
			assert.Empty(t, found)
		})
	}
}
