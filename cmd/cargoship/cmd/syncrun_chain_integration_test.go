//go:build integration

package cmd

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRunOneSync_BrokenChainIsNotHiddenByTheCache pins #1024. The agent fell
// back to its local manifest cache on ANY S3 error, so once v1 was gone the
// third cycle diffed against the cache, wrote an increment on an
// unrestorable chain, and reported OK. The cache is for a write-only agent
// that can't read S3; a readable S3 with a broken chain must not diff
// against it.
//
// #3167: nor does the cycle stop, every cycle, until an operator runs sync
// --force. v1's manifest is gone, as a listing of its root shows
// (judgeBrokenChain), so the cycle uploads a full version that continues the
// dataset and builds on nothing, with the warning, as it does whichever way
// the read of a gone version failed.
func TestRunOneSync_BrokenChainIsNotHiddenByTheCache(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{
		s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		manifestCache: store,
	}

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	v1 := res.Result.UploadID

	touchFile(t, src, "a.txt", "cargoship-test a, version two\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceS3, res.DeltaSource)
	require.Equal(t, v1, res.PrevUploadID)

	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(p.prefix + "/uploads/" + v1 + "/" + manifest.ManifestFileNameGZ)})
	require.NoError(t, err)

	touchFile(t, src, "a.txt", "cargoship-test a, version three\n", time.Now().Add(-30*time.Minute))
	before := len(finalManifestKeysUnder(t, e, p.prefix))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.NotEqual(t, deltaSourceCache, res.DeltaSource, "a readable S3 with a broken chain isn't diffed against the cache")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "nothing is written on top of a broken chain")
	assert.Empty(t, res.PrevUploadID)
	assert.Contains(t, res.ParentWarning, "chains through upload "+v1+", whose manifest is no longer in")
	assert.Len(t, finalManifestKeysUnder(t, e, p.prefix), before+1, "the full version is stored")
}

func finalManifestKeysUnder(t *testing.T, e *uploadEmulator, prefix string) []string {
	t.Helper()
	var out []string
	for _, k := range e.keys(t, prefix) {
		if filepath.Base(k) == manifest.ManifestFileNameGZ {
			out = append(out, k)
		}
	}
	return out
}
