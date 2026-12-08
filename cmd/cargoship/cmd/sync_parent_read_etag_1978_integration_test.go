//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// readRewriter1978 is a proxy in front of the emulator for the reads of
// upload id's plaintext manifest, manifest.json.gz under its uploads/<id>/.
// The first read is answered with the bytes and the ETag stored when it
// arrived, only once afterRead, when set, ran, so it runs after the read and
// before anything the reader does next (#1978). etag, when set, is the ETag
// header each read is answered with, given the one stored: "" sends none,
// as a proxy or an S3-compatible store may. reads counts the reads,
// rewrites the runs of afterRead, and stored is the ETag stored at the last
// read.
type readRewriter1978 struct {
	url             string
	reads, rewrites atomic.Int32
	stored          atomic.Value
}

func newReadRewriter1978(t *testing.T, e *uploadEmulator, prefix, id string, afterRead func(context.Context) error,
	etag func(stored string) string) *readRewriter1978 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	path := "/" + e.bucket + "/" + manifest.UploadsPrefix(prefix) + id + "/" + manifest.ManifestFileNameGZ
	rr := &readRewriter1978{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			proxy.ServeHTTP(w, r)
			return
		}
		rr.reads.Add(1)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, r)
		if afterRead != nil && rr.rewrites.CompareAndSwap(0, 1) {
			if err := afterRead(context.Background()); err != nil {
				t.Errorf("after the read of %s: %v", path, err)
			}
		}
		for k, vs := range rec.Header() {
			w.Header()[k] = vs
		}
		stored := w.Header().Get("ETag")
		rr.stored.Store(stored)
		if etag != nil {
			w.Header().Del("ETag")
			if v := etag(stored); v != "" {
				w.Header().Set("ETag", v)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(srv.Close)
	rr.url = srv.URL
	return rr
}

// rewriteAfterTheRead1978 rewrites upload id's plaintext manifest as a
// `cargoship dataset prune` that compacts it would: other bytes, so another
// ETag, naming the same objects.
func rewriteAfterTheRead1978(e *uploadEmulator, prefix, id string) func(context.Context) error {
	return func(ctx context.Context) error {
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
		if err != nil {
			return err
		}
		m.Hostname = "cargoship-test-1978-rewritten-after-the-read"
		return m.UploadToS3(ctx, e.s3, true)
	}
}

// storeEarlierAfterTheRead1978 stores an object under an encrypted
// manifest's name beside upload id's plaintext manifest: a key a read tries
// before it (manifest.ManifestReadOrder), which a reader resolves the
// version by from then on (#1967).
func storeEarlierAfterTheRead1978(e *uploadEmulator, prefix, id string) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key:  aws.String(manifest.UploadsPrefix(prefix) + id + "/" + manifest.EncryptedManifestFileNameGZ),
			Body: bytes.NewReader([]byte("cargoship-test 1978 stored after the read"))})
		return err
	}
}

// parentReader1978 is a way of syncing a source that builds on the version
// it reads from S3: `cargoship sync`, or a ghostship cycle of a writer that
// may read its manifests. first stores v1 straight to the emulator; again
// syncs once more through the endpoint u.
type parentReader1978 struct {
	name  string
	first func(t *testing.T, e *uploadEmulator, src string) (prefix string, again func(u string) error)
}

var parentReaders1978 = []parentReader1978{
	{"cargoship sync", func(t *testing.T, e *uploadEmulator, src string) (string, func(string) error) {
		const prefix = "sync-read-etag-1978"
		require.NoError(t, e.sync(t, src, prefix))
		return prefix, func(u string) error {
			endpointFor1625(t, u)
			return e.sync(t, src, prefix)
		}
	}},
	{"a ghostship cycle", func(t *testing.T, e *uploadEmulator, src string) (string, func(string) error) {
		p := fleetCycleParams(t, e, src, e.s3)
		_, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		return p.prefix, func(u string) error {
			p.s3Client = s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(u),
				Credentials: e.s3.Options().Credentials}, func(o *s3.Options) { o.UsePathStyle = true })
			res, err := runOneSync(context.Background(), p)
			if err == nil {
				require.Equal(t, deltaSourceS3, res.DeltaSource, "the cycle builds on the version it read")
			}
			return err
		}
	}},
}

// TestSync_AParentRewrittenAfterItsReadIsRefused pins #1978. `cargoship
// sync`, and a ghostship cycle that may read its manifests, read the
// manifest of the version they build on, then list that version's objects
// for the snapshot the write is checked against (#1506). A rewrite of the
// manifest between the read and the listing, as a `cargoship balance
// --execute` or a `dataset prune` makes, was in the snapshot, so the check at
// the write didn't see it, and the new version was recorded on a manifest
// nothing judged. The snapshot holds the ETag of the object read now, as
// #1796 has the incremental upload's.
func TestSync_AParentRewrittenAfterItsReadIsRefused(t *testing.T) {
	for _, r := range parentReaders1978 {
		t.Run(r.name, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				afterRead func(e *uploadEmulator, prefix, id string) func(context.Context) error
				etag      func(stored string) string
				refusal   string // "" for none
			}{
				{name: "a rewrite of the manifest read", afterRead: rewriteAfterTheRead1978,
					refusal: "was rewritten (as a dataset prune compacts a version) while the sync ran"},
				// #1971 review, for this read: a final manifest stored at a
				// key a read tries first is what the version is read by now.
				{name: "a manifest stored at a key a read tries first", afterRead: storeEarlierAfterTheRead1978,
					refusal: "was rewritten (as a dataset prune compacts a version) while the sync ran"},
				// #1796 review, for this read: without the read's ETag a
				// rewrite after it can't be told.
				{name: "a read that reports no ETag", etag: func(string) string { return "" },
					refusal: "no ETag was reported for s3://"},
				// #1796 review: an ETag without its quotes is the same object.
				{name: "a read that reports the ETag without its quotes", etag: func(stored string) string {
					return strings.Trim(stored, `"`)
				}},
				{name: "nothing changed after the read"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					e := newUploadEmulator(t)
					src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1978 a\n",
						"b.txt": "cargoship-test 1978 b\n"})
					prefix, again := r.first(t, e, src)
					vs := deletionTestVersions(t, e, prefix)
					require.Len(t, vs, 1)
					v1 := vs[0].UploadID
					var afterRead func(context.Context) error
					if tc.afterRead != nil {
						afterRead = tc.afterRead(e, prefix, v1)
					}
					rr := newReadRewriter1978(t, e, prefix, v1, afterRead, tc.etag)

					touchFile(t, src, "a.txt", "cargoship-test 1978 a, version two\n", time.Now().Add(-time.Hour))
					err := again(rr.url)
					require.Positive(t, rr.reads.Load(), "v1's manifest was never read")
					if tc.afterRead != nil {
						require.Positive(t, rr.rewrites.Load(), "nothing changed after the read")
					}
					stored, _ := rr.stored.Load().(string)
					require.True(t, strings.HasPrefix(stored, `"`), "the stored ETag is quoted: %q", stored)
					vs = deletionTestVersions(t, e, prefix)
					if tc.refusal == "" {
						require.NoError(t, err)
						require.Len(t, vs, 2)
						assert.Equal(t, v1, vs[1].PreviousManifestID, "it builds on v1")
						return
					}
					require.Error(t, err, "the version it builds on isn't the one judged")
					t.Log(err)
					assert.ErrorContains(t, err, tc.refusal)
					assert.ErrorContains(t, err, "upload "+v1)
					assert.Len(t, vs, 1, "the new version wasn't recorded")
				})
			}
		})
	}
}

// TestSync_TheNoETagRefusalNamesTheRead pins the wording of #1978's refusal
// of a read that reports no ETag: the object read, the version, and what to
// do about it.
func TestSync_TheNoETagRefusalNamesTheRead(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1978 a\n"})
	prefix, again := parentReaders1978[0].first(t, e, src)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	v1 := vs[0].UploadID
	rr := newReadRewriter1978(t, e, prefix, v1, nil, func(string) string { return "" })
	touchFile(t, src, "a.txt", "cargoship-test 1978 a, version two\n", time.Now().Add(-time.Hour))
	err := again(rr.url)
	require.Error(t, err)
	t.Log(err)
	assert.ErrorContains(t, err, fmt.Sprintf("no ETag was reported for s3://%s/%s%s/%s, the manifest of upload %s, "+
		"the version this sync builds on, when it was read", e.bucket, manifest.UploadsPrefix(prefix), v1,
		manifest.ManifestFileNameGZ, v1))
	assert.ErrorContains(t, err, "(#1978)")
}

// TestListAllManifestsWithSources_ReportsTheObjectEachWasReadFrom pins the
// read #1978's snapshot takes its ETag from: the manifest object whose bytes
// the lister parsed, the encrypted one for a version with an encrypted
// manifest, and the plaintext one otherwise.
func TestListAllManifestsWithSources_ReportsTheObjectEachWasReadFrom(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1978 a\n"})
	const prefix = "list-sources-1978"
	_, err := e.upload(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	_, err = e.upload(t, src, prefix)
	require.NoError(t, err)
	vs, reads, err := manifest.ListAllManifestsWithSources(ctx, e.s3, e.kms, e.bucket, prefix)
	require.NoError(t, err)
	require.Len(t, vs, 2)
	require.Len(t, reads, 2)
	var forms []bool
	for _, m := range vs {
		read := reads[m.UploadID]
		forms = append(forms, read.Encrypted)
		name := manifest.ManifestFileNameGZ
		if read.Encrypted {
			name = manifest.EncryptedManifestFileNameGZ
		}
		want := manifest.UploadsPrefix(prefix) + m.UploadID + "/" + name
		assert.Equal(t, e.bucket, read.Bucket)
		assert.Equal(t, want, read.Key)
		head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(want)})
		require.NoError(t, err)
		assert.Equal(t, aws.ToString(head.ETag), read.ETag)
	}
	assert.ElementsMatch(t, []bool{true, false}, forms, "one of each form")

	plain, err := manifest.ListAllManifestsWithDecryption(ctx, e.s3, e.kms, e.bucket, prefix)
	require.NoError(t, err)
	assert.ElementsMatch(t, vs, plain, "the same manifests as ListAllManifestsWithDecryption")
}
