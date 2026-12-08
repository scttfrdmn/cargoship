//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rewriteManifest1796 rewrites upload id's plaintext manifest as a `cargoship
// dataset prune` that compacts it would: other bytes, so another ETag, naming
// the same objects.
func rewriteManifest1796(t *testing.T, e *uploadEmulator, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	m.Hostname = "cargoship-test-1796-rewritten-after-the-read"
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}

// TestCheckIncrementalParentData_ARewriteAfterTheReadIsCaughtAtTheWrite pins
// #1796 item 1. The version an `upload --incremental` builds on is listed,
// then its stored manifest is read and judged (#1746), and when the listing
// doesn't hold what it names, as after a `cargoship balance --execute`
// between the two, it is listed again, and that listing is the snapshot the
// write is checked against (#1761 review round 3). A rewrite of the manifest
// between the read and the second listing was in that snapshot, so the
// write didn't see it, and the version was recorded on a manifest the check
// never judged. The snapshot now holds the ETag of the manifest object read,
// so the write sees the rewrite, as #1562 has it see one after the judgment.
func TestCheckIncrementalParentData_ARewriteAfterTheReadIsCaughtAtTheWrite(t *testing.T) {
	t.Run("the upload is refused at the write", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "incr-relist-rewrite-1796"
		var before []types.Object
		src, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		sl.afterRead = func() { rewriteManifest1796(t, e, prefix, v1) }
		endpointFor1625(t, sl.url)

		touchFile(t, src, "f000.dat", "cargoship-test 1796 f000, version two\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
		require.Positive(t, sl.stale.Load(), "the version was never listed before its manifest was read:\n%s", out)
		require.Positive(t, sl.passed.Load(), "the version was never listed again:\n%s", out)
		require.Positive(t, sl.rewrites.Load(), "the manifest was never rewritten:\n%s", out)
		require.Error(t, err, "the manifest judged isn't the one stored:\n%s", out)
		t.Log(err)
		assert.ErrorContains(t, err, "upload "+v1+", --prev-manifest) was rewritten (as a dataset prune compacts a version)")
		assert.ErrorContains(t, err, "so it was not recorded")
	})

	t.Run("a manifest unchanged since the read keeps the second listing", func(t *testing.T) {
		ctx := context.Background()
		e := newUploadEmulator(t)
		const prefix = "incr-relist-unchanged-1796"
		var before []types.Object
		_, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		local, err := manifest.LoadManifestFromFile(prev)
		require.NoError(t, err)
		after := rootKeys(listRoot(t, e, prefix, v1))
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(sl.url),
			Credentials: e.s3.Options().Credentials}, func(o *s3.Options) { o.UsePathStyle = true })
		listed, err := incrementalParent(ctx, io.Discard, client, e.bucket, prefix, v1, parentRole{})
		require.NoError(t, err)

		store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
		require.NoError(t, checkIncrementalParentData(ctx, io.Discard, listed, parentRole{}, local,
			storedVersion(store, v1, false)))
		require.Positive(t, sl.passed.Load(), "the version was never listed again")
		assert.Equal(t, after, listed.objects, "the second listing, as it is")
		assert.NoError(t, listed.verify(ctx), "the check at the write passes")
	})

	// #1796 review: a read answered without an ETag, by a proxy or an
	// S3-compatible store, left the second listing's ETag in place, so a
	// rewrite between the read and that listing was adopted, as before #1796.
	t.Run("a read that reports no ETag is refused", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "incr-relist-no-etag-1796"
		var before []types.Object
		src, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		sl.readETag = func(string) string { return "" }
		sl.afterRead = func() { rewriteManifest1796(t, e, prefix, v1) }
		endpointFor1625(t, sl.url)

		touchFile(t, src, "f000.dat", "cargoship-test 1796 f000, version two\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
		require.Positive(t, sl.stale.Load(), "the version was never listed before its manifest was read:\n%s", out)
		require.Positive(t, sl.passed.Load(), "the version was never listed again:\n%s", out)
		require.Positive(t, sl.rewrites.Load(), "the manifest was never rewritten:\n%s", out)
		require.Error(t, err, "a rewrite after the read can't be told without the read's ETag:\n%s", out)
		t.Log(err)
		assert.ErrorContains(t, err, "no ETag was reported for s3://"+e.bucket+"/"+manifest.UploadsPrefix(prefix)+v1+"/"+
			manifest.ManifestFileNameGZ+", the manifest of the version this upload builds on (upload "+v1)
	})

	// #1796 review: an ETag the read reports without the quotes the listing
	// gives it is the same object, as manifest.ObjectStamp.SameObject
	// compares them. The snapshot held the read's, so the check at the
	// write refused every adopted second listing as a rewrite.
	t.Run("a read that reports the ETag without its quotes keeps the second listing", func(t *testing.T) {
		ctx := context.Background()
		e := newUploadEmulator(t)
		const prefix = "incr-relist-quotes-1796"
		var before []types.Object
		_, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		local, err := manifest.LoadManifestFromFile(prev)
		require.NoError(t, err)
		after := rootKeys(listRoot(t, e, prefix, v1))
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		var stored atomic.Value
		sl.readETag = func(etag string) string {
			stored.Store(etag)
			return strings.Trim(etag, `"`)
		}
		client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(sl.url),
			Credentials: e.s3.Options().Credentials}, func(o *s3.Options) { o.UsePathStyle = true })
		listed, err := incrementalParent(ctx, io.Discard, client, e.bucket, prefix, v1, parentRole{})
		require.NoError(t, err)

		store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
		require.NoError(t, checkIncrementalParentData(ctx, io.Discard, listed, parentRole{}, local,
			storedVersion(store, v1, false)))
		etag, _ := stored.Load().(string)
		require.True(t, strings.HasPrefix(etag, `"`), "the manifest was never read, or its ETag wasn't quoted: %q", etag)
		require.Positive(t, sl.passed.Load(), "the version was never listed again")
		assert.Equal(t, after, listed.objects, "the second listing, as it is")
		assert.NoError(t, listed.verify(ctx), "the check at the write passes")
	})
}

// TestStoredVersion_ReportsTheETagOfTheObjectItParsed pins the read #1796's
// snapshot takes its ETag from: the manifest object whose bytes the read
// parsed, the encrypted one for a version with an encrypted manifest, whichever
// form it tries first, and the plaintext one otherwise. readVersion, which
// every other caller uses, reports none.
func TestStoredVersion_ReportsTheETagOfTheObjectItParsed(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1796 a\n"})
	const prefix = "stored-version-etag-1796"
	_, err := e.upload(t, src, prefix+"/enc", "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	_, err = e.upload(t, src, prefix+"/plain")
	require.NoError(t, err)
	store := func(prefix string) syncManifestStore {
		return syncManifestStore{s3: e.s3, kms: e.kms, bucket: e.bucket, prefix: prefix}
	}
	etagOf := func(key string) string {
		t.Helper()
		head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		require.NoError(t, err)
		return aws.ToString(head.ETag)
	}
	for _, tc := range []struct {
		name, prefix, name1 string
		encrypted, first    bool
	}{
		{"an encrypted manifest, read encrypted first", prefix + "/enc", manifest.EncryptedManifestFileNameGZ, true, true},
		{"an encrypted manifest, read plaintext first", prefix + "/enc", manifest.EncryptedManifestFileNameGZ, true, false},
		{"a plaintext manifest, read encrypted first", prefix + "/plain", manifest.ManifestFileNameGZ, false, true},
		{"a plaintext manifest, read plaintext first", prefix + "/plain", manifest.ManifestFileNameGZ, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uploadIDFromKeys(t, tc.prefix, e.keys(t, tc.prefix))
			want := manifest.UploadsPrefix(tc.prefix) + id + "/" + tc.name1
			_, src, err := storedVersion(store(tc.prefix), id, tc.first)(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.encrypted, src.Encrypted)
			assert.Equal(t, want, src.Key)
			assert.Equal(t, etagOf(want), src.ETag)

			_, plain, err := store(tc.prefix).readVersion(ctx, id, tc.first)
			require.NoError(t, err)
			assert.Empty(t, plain.ETag, "readVersion's callers see no change")
		})
	}

	// #1796 review: read encrypted first, a plaintext manifest is read in
	// readVersionWith's own fallback when S3 refuses the encrypted form, as
	// it refuses a GET of a key that isn't there to a role without
	// s3:ListBucket. No case above reaches it: the emulator answers 404, and
	// the restore's read gives way to the plaintext form itself.
	t.Run("a plaintext manifest, read encrypted first, the encrypted form refused", func(t *testing.T) {
		const plain = prefix + "/plain"
		id := uploadIDFromKeys(t, plain, e.keys(t, plain))
		want := manifest.UploadsPrefix(plain) + id + "/" + manifest.ManifestFileNameGZ
		refused := atomic.Int32{}
		client := refusingEncryptedReads1796(t, e, &refused)
		_, src, err := storedVersion(syncManifestStore{s3: client, kms: e.kms, bucket: e.bucket, prefix: plain}, id, true)(ctx)
		require.NoError(t, err)
		require.Positive(t, refused.Load(), "S3 never refused the encrypted form")
		assert.False(t, src.Encrypted)
		assert.Equal(t, want, src.Key)
		assert.Equal(t, etagOf(want), src.ETag)
	})
}

// refusingEncryptedReads1796 is an S3 client of the emulator through a proxy
// that answers each read of an encrypted manifest with 403 AccessDenied, as
// S3 answers a GET of a key that isn't there to a role without
// s3:ListBucket, and counts each in refused.
func refusingEncryptedReads1796(t *testing.T, e *uploadEmulator, refused *atomic.Int32) *s3.Client {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			(name == manifest.EncryptedManifestFileNameGZ || name == manifest.EncryptedManifestFileName) {
			refused.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
				`<Message>cargoship-test 1796 review</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(srv.URL),
		Credentials: e.s3.Options().Credentials}, func(o *s3.Options) { o.UsePathStyle = true })
}
