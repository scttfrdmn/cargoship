//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_AManifestRewrittenBeforeTheCutsHEADIsRefused pins #2083's
// merge review, L1. On a store whose listings give no ETags, where the role
// may HEAD its manifests, the chain check HEADs the compacted manifest it
// cuts the chain at for the ETag of the stamp the cut records (merge form A,
// item 2). The backup was stored over the compaction between the chain
// check's listing and that HEAD: the stamp paired the HEAD's ETag, the
// backup's, with the listing's size, the compaction's, and the cycles after
// held the backup to it by that ETag. The cut, the next cycle and the expiry
// all passed with no warning, and the dataset didn't restore ("fetch
// ancestor … NoSuchKey"). The HEAD's size shows the rewrite: the cycle fails,
// as a rewrite of the parent before its snapshot's HEAD fails it, and the
// next one, which finds no compaction, uploads a full version.
func TestRunOneSync_AManifestRewrittenBeforeTheCutsHEADIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, want, v3, key := compactedHead2074(t, e, false)
	cur, bak := e.object(t, key), e.object(t, key+preCompactBackupSuffix)
	require.NotEqual(t, len(cur), len(bak), "the backup isn't of the compaction's size")
	l := newChainListing()
	require.NoError(t, listVersionManifests(ctx, e.s3, e.bucket, p.prefix, v3, l))
	require.False(t, l.modified[key].IsZero(), "the chain check's listing records when each manifest was last modified")

	// The parent's snapshot HEADs v3's manifest first (headManifests), then
	// the chain check HEADs it for the cut.
	var heads atomic.Int32
	putBack := middleware.InitializeMiddlewareFunc("putBackAtTheCutsHEAD2083", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if h, ok := in.Parameters.(*s3.HeadObjectInput); ok && aws.ToString(h.Key) == key && heads.Add(1) == 2 {
			if _, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
				Body: bytes.NewReader(bak)}); err != nil {
				return middleware.InitializeOutput{}, middleware.Metadata{}, fmt.Errorf("store the backup: %w", err)
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	role := etaglessRole2070(e, true)
	p.s3Client = s3.New(role.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(putBack, middleware.After)
		})
	})
	res, err := runOneSync(ctx, p)
	require.GreaterOrEqual(t, heads.Load(), int32(2), "the cycle HEADed v3's manifest for its snapshot, then for the cut")
	if err == nil {
		t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	}
	require.Error(t, err, "the backup was stored over the compaction between the chain check's listing and its HEAD")
	t.Log(err)
	assert.Contains(t, err.Error(), "(upload "+v3+") was rewritten")
	assert.Contains(t, err.Error(), fmt.Sprintf("found %d bytes, not the %d listed", len(bak), len(cur)))
	assert.Empty(t, entryRecorded2078(t, p).Compacted, "no cut was recorded")

	p.s3Client = role
	n := len(deletionTestVersions(t, e, p.prefix))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the backup builds on the versions the prune removed")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
	if t.Failed() {
		t.FailNow()
	}
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_ACutCompactionOnAStoreThatStopsGivingETags pins what #2083
// says of a store that gave ETags at the cut and stops giving them after, as
// when a proxy is put in front of S3 (merge review, probes B and C). The
// stamp holds the ETag the cut's listing gave, and the listings give "" now.
// Where the role may HEAD its manifests, the snapshot's HEAD gives the head's
// ETag (syncParent.manifestETag), so a manifest of the compaction's size
// written over it is a full version on the next cycle. Where it may not, the
// manifest is held to the stamp on size within the entry's age, so one of
// the compaction's size isn't seen. The expiry can't tell it from the stamp
// either, and uploads the full version that says the store gives no ETags,
// which restores.
func TestRunOneSync_ACutCompactionOnAStoreThatStopsGivingETags(t *testing.T) {
	for _, head := range []bool{true, false} {
		t.Run(map[bool]string{true: "HEAD allowed", false: "HEAD denied"}[head], func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, want, v3, key := cutHead2078(t, e)
			require.Equal(t, etagOf(t, e, key), strings.Trim(entryRecorded2078(t, p).Stamps[v3].ETag, `"`),
				"the cut's listing gave the compaction's ETag")
			cur := e.object(t, key)
			put := regzipped2075(t, e.object(t, key+preCompactBackupSuffix), len(cur))
			e.putObject(t, key, string(put))
			p.s3Client = etaglessRole2070(e, head)

			n := len(deletionTestVersions(t, e, p.prefix))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("warning: %s; note: %s", w, res.CacheNote)
			if head {
				assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "a HEAD tells the put-back from the compaction")
				assert.Contains(t, w, cutCompactionWarning2078)
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
				if t.Failed() {
					t.FailNow()
				}
				assertDatasetRestores(t, e, p.prefix, want)
				return
			}
			assert.True(t, res.NoChanges, "within the entry's age, the manifest is held to the stamp on size")
			assert.Empty(t, w)
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no full version yet")
			expireEntry(t, p)
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			requireUntoldExpiry(t, e, p, res, v3, want)
		})
	}
}

// storeMultipart2083 is putMultipart2051 for a middleware, which returns its
// error: it stores body at key as a one-part multipart upload, so its ETag
// isn't the body's MD5.
func storeMultipart2083(ctx context.Context, e *uploadEmulator, key string, body []byte) error {
	cmu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("create the multipart upload: %w", err)
	}
	up, err := e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		UploadId: cmu.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(body)})
	if err != nil {
		return fmt.Errorf("upload the part: %w", err)
	}
	if _, err := e.s3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key), UploadId: cmu.UploadId, MultipartUpload: &types.CompletedMultipartUpload{
			Parts: []types.CompletedPart{{ETag: up.ETag, PartNumber: aws.Int32(1)}}}}); err != nil {
		return fmt.Errorf("complete the multipart upload: %w", err)
	}
	return nil
}

// TestRunOneSync_AManifestRewrittenBeforeAnExpirysHEADIsRefused pins the
// expiry's form of #2083's merge review, L1. On a store whose listings give
// no ETags, where the role may HEAD its manifests, an expiry with no cycle
// since a `dataset prune` compacted v3, the head, lists the writer's
// uploads/ roots (listExpired), then HEADs v3's manifest for the ETag it
// compares the entry's stamp with (headStamped, #2075). The backup was
// stored over the compaction between the two as a multipart write, so its
// ETag is new, as an SSE-KMS put-back's is. The listing gave the
// compaction's size, so the backup wasn't told for a copy of it (#2057):
// the HEAD's ETag, not the one stamped, judged the compaction, and the
// refresh recorded the backup's ETag with the compaction's size. The cycles
// after held the backup to it by that ETag, and the dataset didn't restore
// ("fetch ancestor … NoSuchKey"). The HEAD's size shows the rewrite: the
// cycle fails, and the next one, whose listing gives the backup's size,
// uploads a full version.
func TestRunOneSync_AManifestRewrittenBeforeAnExpirysHEADIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, want, v3, key := compactedHead2074(t, e, false)
	cur, bak := e.object(t, key), e.object(t, key+preCompactBackupSuffix)
	require.NotEqual(t, len(cur), len(bak), "the backup isn't of the compaction's size")
	expireEntry(t, p)
	_, before, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	require.NoError(t, err)

	// headStamped's is the cycle's first HEAD of v3's manifest: re-validation
	// runs before the cycle builds on the entry.
	var heads atomic.Int32
	var stored error
	putBack := middleware.InitializeMiddlewareFunc("putBackAtTheExpirysHEAD2083", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if h, ok := in.Parameters.(*s3.HeadObjectInput); ok && aws.ToString(h.Key) == key && heads.Add(1) == 1 {
			stored = storeMultipart2083(ctx, e, key, bak)
		}
		return next.HandleInitialize(ctx, in)
	})
	role := etaglessRole2070(e, true)
	p.s3Client = s3.New(role.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(putBack, middleware.After)
		})
	})
	res, err := runOneSync(ctx, p)
	require.GreaterOrEqual(t, heads.Load(), int32(1), "the expiry HEADed v3's manifest")
	require.NoError(t, stored)
	require.Equal(t, bak, e.object(t, key), "the backup is stored over the compaction")
	require.NotEqual(t, etagOf(t, e, key+preCompactBackupSuffix), etagOf(t, e, key), "the put-back's ETag is new")
	if err == nil {
		t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	}
	require.Error(t, err, "the backup was stored over the compaction between the expiry's listing and its HEAD")
	t.Log(err)
	assert.Contains(t, err.Error(), "check the expired manifest cache entry")
	assert.Contains(t, err.Error(), "(upload "+v3+") was rewritten")
	assert.Contains(t, err.Error(), fmt.Sprintf("found %d bytes, not the %d listed", len(bak), len(cur)))
	_, after, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	require.NoError(t, err)
	assert.Equal(t, before.Stamps[v3], after.Stamps[v3], "the entry wasn't refreshed")

	p.s3Client = role
	n := len(deletionTestVersions(t, e, p.prefix))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s; note: %s", w, res.CacheNote)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the backup builds on the versions the prune removed")
	assert.Contains(t, w, "the manifest of upload "+v3+", which a restore of it reads, has been replaced since this "+
		"writer recorded it")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
	if t.Failed() {
		t.FailNow()
	}
	assertDatasetRestores(t, e, p.prefix, want)
}
