//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// unconfirmedWriter is a write-only writer of a.txt and b.txt that stored
// its first version, v1, through c (a write-only role when nil).
func unconfirmedWriter(t *testing.T, e *uploadEmulator, c *s3.Client) (p syncRunParams, src string, want map[string]string,
	v1 string) {
	t.Helper()
	want = map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"}
	src = writeSourceTree(t, want)
	if c == nil {
		c = fleetRoleS3(e.s3, "writers/w1", nil)
	}
	p = fleetCycleParams(t, e, src, c)
	p.trackDeletes = true
	first, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	return p, src, want, first.Result.UploadID
}

// changeA changes a.txt in src, and in want.
func changeA(t *testing.T, src string, want map[string]string) {
	t.Helper()
	want["a.txt"] = "cargoship-test a, changed\n"
	touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))
}

// loseVersion runs a cycle of p whose final manifest write S3 stores while
// the response to it is lost, through a write-only role over the
// lost-manifest proxy, which wrap wraps when it is set. It returns the
// version's upload ID and manifest key.
func loseVersion(t *testing.T, e *uploadEmulator, p syncRunParams, wrap func(*s3.Client) *s3.Client,
	known ...string) (id, key string) {
	t.Helper()
	lp := newLostManifestProxy(t, e, p.prefix, false, known...)
	lost := p
	lost.s3Client = writeOnlyOver(e, lp.url, p.prefix)
	if wrap != nil {
		lost.s3Client = wrap(lost.s3Client)
	}
	_, err := runOneSync(context.Background(), lost)
	key, _, stored, _ := lp.counts()
	require.True(t, stored, "the proxy must have stored the version's manifest")
	require.ErrorContains(t, err, "may or may not be stored")
	id = newUploadIn(p.prefix, key, known...)
	require.NotEmpty(t, id)
	return id, key
}

// hasPending reports whether p's writer records a version it couldn't
// confirm it stored.
func hasPending(t *testing.T, p syncRunParams) bool {
	t.Helper()
	_, _, ok, err := p.manifestCache.LoadPending(cacheKeyFor(p))
	require.NoError(t, err)
	return ok
}

// notBuiltOn is the start of the warning of a cycle that doesn't build on
// upload id, the version the last one couldn't confirm it stored, for the
// object another writer stored at its key.
func notBuiltOn(id string) string {
	return "upload " + id + ", the version the last cycle couldn't confirm it stored, isn't built on"
}

// TestRunOneSync_AFailedCycleKeepsAnUnconfirmedVersionsWarning pins #1952
// review G2. The cycle that found another object at the key of the version
// the last one couldn't confirm it stored removed the record first, so when
// it failed, its warning went with it, and the next cycle stored a second
// version of the change and said nothing. The record now stays until a cycle
// stores a version with the warning, and a failed cycle's heartbeat carries
// it too.
func TestRunOneSync_AFailedCycleKeepsAnUnconfirmedVersionsWarning(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, want, v1 := unconfirmedWriter(t, e, nil)
	changeA(t, src, want)
	v2, key := loseVersion(t, e, p, nil, v1)
	e.putObject(t, key, "cargoship-test 1952 another object")

	away := src + ".away"
	require.NoError(t, os.Rename(src, away))
	res, err := runOneSync(ctx, p)
	require.Error(t, err, "the watch path is gone")
	ss := &fleet.SourceStatus{}
	recordCycleFailure(ss, res, err)
	t.Logf("last error: %s; warning: %s", ss.LastError, ss.Warning)
	assert.Contains(t, ss.Warning, notBuiltOn(v2), "the failed cycle's heartbeat warns")
	require.True(t, hasPending(t, p), "no version carried the warning, so the record stays")

	require.NoError(t, os.Rename(away, src))
	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("warning: %s", heartbeatWarning(next))
	require.False(t, next.NoChanges)
	assert.Equal(t, v1, next.PrevUploadID)
	assert.Contains(t, heartbeatWarning(next), notBuiltOn(v2), "the cycle that stores the second version warns")
	assert.False(t, hasPending(t, p), "a version that carries the warning is stored, so the record goes")

	again, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, again.NoChanges)
	assert.Empty(t, heartbeatWarning(again))
}

// TestRunOneSync_ANoChangeCycleWarnsOfAnUnconfirmedVersion pins #1952
// review M5 and its nit: a cycle with no changes that doesn't build on the
// version the last one couldn't confirm it stored put its warning in the
// cache note only, which the heartbeat doesn't carry, and dropped the record,
// so the cycle that later stored the change said nothing. It is the
// heartbeat's warning now, and the record stays: that cycle stores nothing.
func TestRunOneSync_ANoChangeCycleWarnsOfAnUnconfirmedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, want, v1 := unconfirmedWriter(t, e, nil)
	fi, err := os.Stat(filepath.Join(src, "a.txt"))
	require.NoError(t, err)
	changeA(t, src, want)
	v2, key := loseVersion(t, e, p, nil, v1)
	e.putObject(t, key, "cargoship-test 1952 another object")
	touchFile(t, src, "a.txt", "cargoship-test a\n", fi.ModTime()) // the source is as v1 stored it again

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	require.True(t, res.NoChanges)
	assert.Contains(t, heartbeatWarning(res), notBuiltOn(v2))
	require.True(t, hasPending(t, p), "the cycle stored nothing, so the record stays")

	changeA(t, src, want)
	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, next.NoChanges)
	assert.Equal(t, v1, next.PrevUploadID)
	assert.Contains(t, heartbeatWarning(next), notBuiltOn(v2))
	assert.False(t, hasPending(t, p))
}

// TestRunOneSync_AStaleUnconfirmedRecordIsntSettledOverANewerVersion pins
// #1952 review M2: a record is settled only against the entry it was
// recorded beside. A first version whose response was lost is recorded with
// no entry; a forced full version saved since is the entry, and the record's
// version, stored all the same, isn't saved over it.
func TestRunOneSync_AStaleUnconfirmedRecordIsntSettledOverANewerVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	r, _ := loseVersion(t, e, p, nil)
	require.True(t, hasPending(t, p))

	forced := p
	forced.force = true
	f, err := runOneSync(ctx, forced)
	require.NoError(t, err)
	require.NotNil(t, f.Result)

	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("note: %s; warning: %s", next.CacheNote, heartbeatWarning(next))
	assert.True(t, next.NoChanges)
	assert.Equal(t, f.Result.UploadID, next.PrevUploadID, "the record is of the entry before the forced version: stale")
	assert.NotEqual(t, r, next.PrevUploadID)
	assert.False(t, hasPending(t, p), "a stale record goes")
}

// TestRunOneSync_ACycleThatReadsS3DropsTheUnconfirmedRecord pins #1952
// review M3: a cycle that reads its manifests sees the version in S3, so it
// only removes the record, and builds on what S3 holds.
func TestRunOneSync_ACycleThatReadsS3DropsTheUnconfirmedRecord(t *testing.T) {
	e := newUploadEmulator(t)
	p, src, want, v1 := unconfirmedWriter(t, e, nil)
	changeA(t, src, want)
	v2, _ := loseVersion(t, e, p, nil, v1)

	reader := p
	reader.s3Client = e.s3 // the role may read its manifests now
	next, err := runOneSync(context.Background(), reader)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceS3, next.DeltaSource)
	assert.True(t, next.NoChanges)
	assert.Equal(t, v2, next.PrevUploadID)
	assert.False(t, hasPending(t, p))
}

// denyListingOf is c, with S3 denying a listing of key.
func denyListingOf(c *s3.Client, key string) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("denyListing", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && aws.ToString(l.Prefix) == key {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// TestRunOneSync_ADeniedListingOfAnUnconfirmedVersionWarns pins #1952
// review M4: a listing of the version's key that S3 denies doesn't fail the
// cycle. It builds on the version before, and warns.
func TestRunOneSync_ADeniedListingOfAnUnconfirmedVersionWarns(t *testing.T) {
	e := newUploadEmulator(t)
	p, src, want, v1 := unconfirmedWriter(t, e, nil)
	changeA(t, src, want)
	v2, key := loseVersion(t, e, p, nil, v1)

	denied := p
	denied.s3Client = denyListingOf(p.s3Client, key)
	next, err := runOneSync(context.Background(), denied)
	require.NoError(t, err, "a denied listing doesn't fail the cycle")
	t.Logf("warning: %s", heartbeatWarning(next))
	assert.Equal(t, v1, next.PrevUploadID)
	assert.Contains(t, heartbeatWarning(next), "upload "+v2+", the version the last cycle couldn't confirm it stored, "+
		"can't be looked for: listing s3://"+e.bucket+"/"+key+" was denied")
}

// TestRunOneSync_AnUnconfirmedVersionOnAnotherParentIsntBuiltOn pins #1952
// review M6: a stored version whose manifest builds on another version than
// the entry's isn't saved on the entry.
func TestRunOneSync_AnUnconfirmedVersionOnAnotherParentIsntBuiltOn(t *testing.T) {
	e := newUploadEmulator(t)
	p, src, want, v1 := unconfirmedWriter(t, e, nil)
	changeA(t, src, want)
	loseVersion(t, e, p, nil, v1)
	k := cacheKeyFor(p)
	pend, m, ok, err := p.manifestCache.LoadPending(k)
	require.NoError(t, err)
	require.True(t, ok)
	m.PreviousManifestID = "an-upload-the-entry-isnt"
	require.NoError(t, p.manifestCache.SavePending(k, pend, m))

	next, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	t.Logf("warning: %s", heartbeatWarning(next))
	assert.False(t, next.NoChanges)
	assert.Equal(t, v1, next.PrevUploadID)
	assert.Contains(t, heartbeatWarning(next), "is stored, but it doesn't build on the version this writer's manifest "+
		"cache records")
}

// TestRunOneSync_AnUnreadableEntryKeepsTheUnconfirmedRecord pins #1952
// review G5: a cycle that can't read the entry can't tell whether the record
// is stale, so it keeps it, and a cycle once the entry reads builds on the
// version.
func TestRunOneSync_AnUnreadableEntryKeepsTheUnconfirmedRecord(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, want, v1 := unconfirmedWriter(t, e, nil)
	changeA(t, src, want)
	v2, _ := loseVersion(t, e, p, nil, v1)

	path := p.manifestCache.EntryPath(cacheKeyFor(p))
	entry, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	away := src + ".away"
	require.NoError(t, os.Rename(src, away)) // so the cycle saves no entry over it
	_, err = runOneSync(ctx, p)
	require.Error(t, err)
	assert.True(t, hasPending(t, p), "the entry couldn't be read, so the record isn't known to be stale")

	require.NoError(t, os.WriteFile(path, entry, 0o600))
	require.NoError(t, os.Rename(away, src))
	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, next.NoChanges)
	assert.Equal(t, v2, next.PrevUploadID)
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestSettlePendingVersion_AFullVersionClearsTheRewriteRecord pins #1952
// review G6: a full version builds on no earlier one, so the settle that
// saves one a cycle couldn't confirm as the entry clears the record of
// versions found rewritten, as a cycle that stores one does
// (cacheEffective). The cycle's check of the version it builds on prunes the
// record too, later (checkCachedParent), so it is pinned at the settle: a
// cycle that fails between them doesn't leave it.
func TestSettlePendingVersion_AFullVersionClearsTheRewriteRecord(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	r, _ := loseVersion(t, e, p, nil)
	k := cacheKeyFor(p)
	require.NoError(t, p.manifestCache.SaveRewrites(k, []manifestcache.Rewrite{{UploadID: "an-upload-of-another-chain",
		At: time.Now(), Objects: []string{p.prefix + "/uploads/an-upload-of-another-chain/chunk-0001.tar.zst"}}}))

	prev, settle, err := settlePendingVersion(ctx, p, previousManifestResolution{source: deltaSourceNone})
	require.NoError(t, err)
	require.Empty(t, settle.warning)
	require.NotNil(t, prev.manifest)
	assert.Equal(t, r, prev.manifest.UploadID)
	rs, err := p.manifestCache.LoadRewrites(k)
	require.NoError(t, err)
	assert.Empty(t, rs, "the record is of versions out of the full version's chain")

	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, next.NoChanges)
	assert.Equal(t, r, next.PrevUploadID)
}

// TestRunOneSync_AnUnconfirmedVersionSettledAfterExpiryIsRevalidated pins
// #1952 review's nit on #1757: a version settled on an entry that had
// expired was saved as a fresh entry, so nothing it names was listed for
// another trust window. It is re-validated as the expired entry would have
// been.
func TestRunOneSync_AnUnconfirmedVersionSettledAfterExpiryIsRevalidated(t *testing.T) {
	setup := func(t *testing.T) (*uploadEmulator, syncRunParams, map[string]string, string, string) {
		t.Helper()
		e := newUploadEmulator(t)
		p, src, want, v1 := unconfirmedWriter(t, e, nil)
		changeA(t, src, want)
		v2, _ := loseVersion(t, e, p, nil, v1)
		expireEntry(t, p)
		return e, p, want, v1, v2
	}
	t.Run("everything it names is stored", func(t *testing.T) {
		e, p, want, _, v2 := setup(t)
		next, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		t.Logf("note: %s; warning: %s", next.CacheNote, heartbeatWarning(next))
		assert.True(t, next.NoChanges)
		assert.Equal(t, v2, next.PrevUploadID)
		assert.Contains(t, next.CacheNote, "the manifest cache entry for upload "+v2+" had expired")
		assert.Contains(t, next.CacheNote, "so it was refreshed")
		assertDatasetRestores(t, e, p.prefix, want)
	})
	loseData := func(t *testing.T, e *uploadEmulator, p syncRunParams, v1 string) {
		t.Helper()
		var data []string
		for _, k := range e.keysUnder(t, p.prefix, v1) {
			if !slices.Contains(manifest.ManifestReadOrder(p.prefix, v1), k) {
				data = append(data, k)
			}
		}
		require.NotEmpty(t, data)
		e.deleteKeys(t, data...)
	}
	requireFull := func(t *testing.T, next *syncRunResult, v2 string) {
		t.Helper()
		t.Logf("warning: %s", heartbeatWarning(next))
		assert.False(t, next.NoChanges, "the cycle stores a full version")
		assert.Equal(t, manifest.SyncTypeFull, next.SyncType)
		assert.NotEqual(t, v2, next.PrevUploadID)
	}
	t.Run("a version it reads lost its data", func(t *testing.T) {
		e, p, _, v1, v2 := setup(t)
		loseData(t, e, p, v1)
		next, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		requireFull(t, next, v2)
	})
	t.Run("a version it reads lost its data, and the cycle failed", func(t *testing.T) {
		// The entry saved for the version is as old as the one it was
		// saved on, so the next cycle lists it again.
		e, p, _, v1, v2 := setup(t)
		loseData(t, e, p, v1)
		away := p.sourcePath + ".away"
		require.NoError(t, os.Rename(p.sourcePath, away))
		_, err := runOneSync(context.Background(), p)
		require.Error(t, err)
		require.NoError(t, os.Rename(away, p.sourcePath))
		next, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		requireFull(t, next, v2)
	})
}

// TestRunOneSync_AnUnconfirmedFirstVersionNotBuiltOnIsASecondDataset pins
// #1952 review's nit on the warning for a first, full version: with no
// version before it, the cycle that doesn't build on it uploads a full
// version of a second dataset, which the warning says.
func TestRunOneSync_AnUnconfirmedFirstVersionNotBuiltOnIsASecondDataset(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	r, key := loseVersion(t, e, p, nil)
	e.putObject(t, key, "cargoship-test 1952 another object")

	next, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	t.Logf("warning: %s", heartbeatWarning(next))
	assert.False(t, next.NoChanges)
	assert.Contains(t, heartbeatWarning(next), notBuiltOn(r))
	assert.Contains(t, heartbeatWarning(next), "a second dataset")
}

// bucketKMSReported is c, with S3 reporting SSE-KMS on its writes, as it
// does for a bucket whose default encryption is SSE-KMS.
func bucketKMSReported(c *s3.Client) *s3.Client {
	report := middleware.InitializeMiddlewareFunc("bucketKMS", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		switch o := out.Result.(type) {
		case *s3.PutObjectOutput:
			o.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		case *s3.UploadPartOutput:
			o.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		case *s3.CompleteMultipartUploadOutput:
			o.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		}
		return out, md, err
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(report, middleware.After)
		})
	})
}

// storeAsOnePart stores the object at key again, as one part of a multipart
// upload: the same bytes, under an ETag that isn't their MD5, as S3 gives
// an object under a KMS key.
func (e *uploadEmulator) storeAsOnePart(t *testing.T, key string) {
	t.Helper()
	ctx := context.Background()
	body := e.object(t, key)
	mpu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key)})
	require.NoError(t, err)
	part, err := e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		UploadId: mpu.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	_, err = e.s3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key), UploadId: mpu.UploadId, MultipartUpload: &types.CompletedMultipartUpload{
			Parts: []types.CompletedPart{{ETag: part.ETag, PartNumber: aws.Int32(1)}}}})
	require.NoError(t, err)
	listed, ok, err := listedStamp(ctx, e.s3, e.bucket, key)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(len(body)), listed.Size)
	require.NotEqual(t, (&manifest.SentObject{Key: key, Body: body}).Expected().ETag, listed.ETag)
}

// TestRunOneSync_AnUnconfirmedVersionUnderBucketKMSIsBuiltOn pins #1952
// review G3. Under a bucket whose default encryption is SSE-KMS, an object's
// ETag isn't the MD5 of its bytes, and the writer recorded a KMS key only
// when its config named one, so the manifest its cycle sent, listed, was
// taken for another object. The writer now records SSE-KMS when S3 reports
// it on the cycle's writes, or on those of the cycle that stored the entry,
// for a cycle that writes only its manifest. With no such report, the cycle
// still doesn't build on it, and warns.
func TestRunOneSync_AnUnconfirmedVersionUnderBucketKMSIsBuiltOn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wrap   func(*s3.Client) *s3.Client
		change func(t *testing.T, src string, want map[string]string)
	}{
		{name: "a pipeline version", wrap: bucketKMSReported, change: changeA},
		{name: "a deletion-only version", wrap: bucketKMSReported, change: func(t *testing.T, src string,
			want map[string]string) {
			require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
			delete(want, "b.txt")
		}},
		{name: "no report of SSE-KMS", change: changeA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			c := fleetRoleS3(e.s3, "writers/w1", nil)
			if tc.wrap != nil {
				c = tc.wrap(c)
			}
			p, src, want, v1 := unconfirmedWriter(t, e, c)
			tc.change(t, src, want)
			v2, key := loseVersion(t, e, p, tc.wrap, v1)
			e.storeAsOnePart(t, key)

			next, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			t.Logf("warning: %s", heartbeatWarning(next))
			if tc.wrap == nil {
				assert.False(t, next.NoChanges)
				assert.Equal(t, v1, next.PrevUploadID)
				assert.Contains(t, heartbeatWarning(next), notBuiltOn(v2), "never a silent second version")
				return
			}
			assert.True(t, next.NoChanges)
			assert.Equal(t, v2, next.PrevUploadID)
			assert.Empty(t, heartbeatWarning(next))
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}
