//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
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

// stripMore2026 is what else a stripAndRewrite2026 takes the ETag out of:
// the answer to a GET (read) or a HEAD (head) of path, a manifest's. Requests
// that store an object under uploads, a prefix's uploads/ path, are counted.
type stripMore2026 struct {
	path, uploads string
	read, head    bool
}

// stripAndRewrite2026 is a proxy in front of upstream whose listings give no
// ETags, as an S3-compatible store's may while its reads give one, as
// newETagStripper2014's do, and more (stripMore2026). It runs rewrite once,
// after upstream answers the first request when holds for, before that
// answer reaches the client. stripped counts the listings it took ETags out
// of, rewrites the runs of rewrite, and stores the PUTs and multipart
// uploads under more.uploads.
type stripAndRewrite2026 struct {
	url                        string
	stripped, rewrites, stores atomic.Int32
}

func newStripAndRewrite2026(t *testing.T, upstream string, when func(*http.Request) bool,
	rewrite func(context.Context) error, more stripMore2026) *stripAndRewrite2026 {
	t.Helper()
	target, err := url.Parse(upstream)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	sr := &stripAndRewrite2026{}
	proxy.ModifyResponse = func(r *http.Response) error {
		req := r.Request
		switch {
		case more.uploads != "" && strings.HasPrefix(req.URL.Path, more.uploads) &&
			(req.Method == http.MethodPut || req.Method == http.MethodPost && req.URL.Query().Has("uploads")):
			sr.stores.Add(1)
		case req.URL.Path == more.path && (more.read && req.Method == http.MethodGet ||
			more.head && req.Method == http.MethodHead):
			r.Header.Del("ETag")
		}
		if req.Method == http.MethodGet && req.URL.Query().Get("list-type") == "2" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return err
			}
			_ = r.Body.Close()
			if listedETag2014.Match(body) {
				sr.stripped.Add(1)
				body = listedETag2014.ReplaceAll(body, nil)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		}
		if rewrite != nil && when(req) && sr.rewrites.CompareAndSwap(0, 1) {
			if err := rewrite(context.Background()); err != nil {
				t.Errorf("rewrite after %s %s: %v", req.Method, req.URL.Path, err)
			}
		}
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	sr.url = srv.URL
	return sr
}

// manifestPath2026 is the path a request for upload id's plaintext manifest
// under prefix has.
func manifestPath2026(e *uploadEmulator, prefix, id string) string {
	return "/" + e.bucket + "/" + manifest.UploadsPrefix(prefix) + id + "/" + manifest.ManifestFileNameGZ
}

// afterRootListed2026 holds for a request for upload id's plaintext manifest
// under prefix, with method, once the upload's uploads/<id>/ was listed: for
// a sync, the snapshot's listing, after which #2014's HEAD of the manifest
// comes (holdUnlisted), and for an incremental upload, the snapshot's
// listing, before the manifest is read.
func afterRootListed2026(e *uploadEmulator, prefix, id, method string) func(*http.Request) bool {
	return nthAfterRootListed2026(e, prefix, id, method, 1)
}

// nthAfterRootListed2026 is afterRootListed2026 holding for the nth such
// request only.
func nthAfterRootListed2026(e *uploadEmulator, prefix, id, method string, n int32) func(*http.Request) bool {
	root := manifest.UploadsPrefix(prefix) + id + "/"
	path := manifestPath2026(e, prefix, id)
	var listed atomic.Bool
	var seen atomic.Int32
	return func(req *http.Request) bool {
		if req.Method == http.MethodGet && req.URL.Query().Get("prefix") == root {
			listed.Store(true)
			return false
		}
		return req.Method == method && req.URL.Path == path && listed.Load() && seen.Add(1) == n
	}
}

// How headCounter2026 answers the write's HEAD of the manifest, the second
// after the snapshot's listing.
const (
	writeHeadNoETag2026 = "no ETag"
	writeHeadGone2026   = "gone"
)

// headCounter2026 is a proxy in front of upstream that counts, in heads, the
// HEADs of upload id's plaintext manifest once the upload's uploads/<id>/
// was listed: #2014's at a sync's snapshot, and #2026's at the write. strip
// takes the ETags out of every listing. atWrite, when set, is how the
// HEAD numbered writeHead of those, the write's, is answered: without an
// ETag, or as gone.
type headCounter2026 struct {
	url   string
	heads atomic.Int32
}

func newHeadCounter2026(t *testing.T, upstream string, e *uploadEmulator, prefix, id string, strip bool,
	atWrite string, writeHead int32) *headCounter2026 {
	t.Helper()
	target, err := url.Parse(upstream)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	root := manifest.UploadsPrefix(prefix) + id + "/"
	path := manifestPath2026(e, prefix, id)
	hc := &headCounter2026{}
	var listed atomic.Bool
	proxy.ModifyResponse = func(r *http.Response) error {
		req := r.Request
		switch {
		case req.Method == http.MethodGet && req.URL.Query().Get("list-type") == "2":
			if req.URL.Query().Get("prefix") == root {
				listed.Store(true)
			}
			if !strip {
				return nil
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return err
			}
			_ = r.Body.Close()
			body = listedETag2014.ReplaceAll(body, nil)
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		case req.Method == http.MethodHead && req.URL.Path == path && listed.Load():
			if hc.heads.Add(1) != writeHead {
				return nil
			}
			switch atWrite {
			case writeHeadNoETag2026:
				r.Header.Del("ETag")
			case writeHeadGone2026:
				r.StatusCode, r.Status = http.StatusNotFound, "404 Not Found"
				r.Header.Del("ETag")
				r.Header.Set("Content-Length", "0")
				r.ContentLength = 0
			}
		}
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	hc.url = srv.URL
	return hc
}

// writeHeadReaders2026 are the runs whose check at the write
// TestSync_TheWritesHeadOfAnUnlistedManifest pins: #1978's readers, and an
// `upload --incremental`. baseHeads is how many HEADs of the manifest a run
// makes after the snapshot's listing on any store: none for a sync, and for
// an incremental upload the one that finds the manifest of the version it
// builds on. snapshotHeads is how many more it makes before the write's on
// a store whose listings give no ETags: a sync's #2014 HEAD, and an
// incremental upload's after its read (holdIncrementalRead, #2026 review M).
// unchanged is what a refusal for a write's HEAD that gives no ETag says of
// the manifest, when the run says it (#2026 review nit).
var writeHeadReaders2026 = []struct {
	parentReader1978
	baseHeads, snapshotHeads int32
	unchanged                string
}{
	{parentReaders1978[0], 0, 1, ""},
	{parentReaders1978[1], 0, 1, ""},
	{parentReader1978{"upload --incremental", func(t *testing.T, e *uploadEmulator, src string) (string, func(string) error) {
		const prefix = "incr-write-head-2026"
		_, err := e.upload(t, src, prefix, "--direct-upload=false")
		require.NoError(t, err)
		prev := e.prevManifestFile(t, prefix, e.newUploadID(t, prefix))
		return prefix, func(u string) error {
			endpointFor1625(t, u)
			out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
			if err != nil {
				return fmt.Errorf("%w\n%s", err, out)
			}
			return nil
		}
	}}, 1, 1, "it can't be shown unchanged"},
}

// TestSync_TheWritesHeadOfAnUnlistedManifest pins how the check at the
// write reads a manifest its listing gives no ETag for (#2026). It is one
// HEAD, on such a store only: a store whose listings give ETags gets none
// after the snapshot's listing, and one whose listings don't gets this one,
// after a sync's #2014 HEAD, or an incremental upload's after its read
// (#2026 review M). A HEAD at the write that gives no ETag, where the read
// gave one, can't show the manifest unchanged, and an incremental upload
// says so, not that it can't be shown to be there (#2026 review nit). One
// that finds it gone is a delete. Either refuses the write.
func TestSync_TheWritesHeadOfAnUnlistedManifest(t *testing.T) {
	for _, r := range writeHeadReaders2026 {
		t.Run(r.name, func(t *testing.T) {
			write := r.baseHeads + r.snapshotHeads + 1
			for _, tc := range []struct {
				name    string
				strip   bool
				atWrite string
				heads   int32
				refusal string // "" for none
			}{
				{name: "listings that give ETags", heads: r.baseHeads},
				{name: "listings that give none", strip: true, heads: write},
				{name: "a write's HEAD that gives no ETag", strip: true, atWrite: writeHeadNoETag2026, heads: write,
					refusal: "gave none either, so a rewrite of it since it was read can't be detected (#2026)"},
				{name: "a manifest gone by the write's HEAD", strip: true, atWrite: writeHeadGone2026, heads: write,
					refusal: "was deleted"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					e := newUploadEmulator(t)
					src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2026 a\n",
						"b.txt": "cargoship-test 2026 b\n"})
					prefix, again := r.first(t, e, src)
					vs := deletionTestVersions(t, e, prefix)
					require.Len(t, vs, 1)
					v1 := vs[0].UploadID
					hc := newHeadCounter2026(t, substrateURL, e, prefix, v1, tc.strip, tc.atWrite, write)

					touchFile(t, src, "a.txt", "cargoship-test 2026 a, version two\n", time.Now().Add(-time.Hour))
					err := again(hc.url)
					assert.Equal(t, tc.heads, hc.heads.Load(), "HEADs of the manifest after the snapshot's listing")
					vs = deletionTestVersions(t, e, prefix)
					if tc.refusal == "" {
						require.NoError(t, err)
						require.Len(t, vs, 2)
						assert.Equal(t, v1, vs[1].PreviousManifestID, "it builds on v1")
						return
					}
					require.Error(t, err)
					t.Log(err)
					assert.ErrorContains(t, err, tc.refusal)
					assert.ErrorContains(t, err, "upload "+v1)
					assert.NotContains(t, err.Error(), "can't be shown to be there", "the listing showed it there")
					if tc.atWrite == writeHeadNoETag2026 && r.unchanged != "" {
						assert.ErrorContains(t, err, r.unchanged)
					}
					assert.Len(t, vs, 1, "the new version wasn't recorded")
				})
			}
		})
	}
}

// TestUpload_ARebalanceBeforeTheReadOnAStoreListingNoETagsIsNoRewrite pins
// #2026 item 1. The version an `upload --incremental` builds on is listed,
// then its manifest is read and judged, and listed again when a balance
// between the two left it naming chunks the first listing doesn't hold
// (#1761 review round 3). On a store whose listings give no ETags while its
// reads give one, the snapshot held the read's ETag against the second
// listing's "", so the check at the write refused the version as rewritten,
// though the manifest read was the one stored. The second listing's key is
// read again by a HEAD, as #2014 has a sync's (holdUnlisted).
func TestUpload_ARebalanceBeforeTheReadOnAStoreListingNoETagsIsNoRewrite(t *testing.T) {
	t.Run("the upload records the version", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "incr-unlisted-etag-2026"
		var before []types.Object
		src, want, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		u, stripped := newETagStripper2014(t, sl.url, manifestPath2026(e, prefix, v1), "")
		endpointFor1625(t, u)

		body := "cargoship-test 2026 f000, version two\n"
		touchFile(t, src, "f000.dat", body, time.Now().Add(-time.Hour))
		want["f000.dat"] = body
		out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
		require.Positive(t, sl.stale.Load(), "the version was never listed before its manifest was read:\n%s", out)
		require.Positive(t, sl.passed.Load(), "the version was never listed again:\n%s", out)
		require.Positive(t, stripped.Load(), "the store's listings gave no ETags:\n%s", out)
		require.NoError(t, err, "the manifest read is the one stored:\n%s", out)
		v2 := e.newUploadID(t, prefix, v1)
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v2)
		require.NoError(t, err, "the version is recorded")
		assert.Equal(t, v1, m.PreviousManifestID, "on the rebalanced version")
		restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2, want)
	})

	t.Run("the check at the write passes", func(t *testing.T) {
		ctx := context.Background()
		e := newUploadEmulator(t)
		const prefix = "incr-unlisted-etag-check-2026"
		var before []types.Object
		_, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		local, err := manifest.LoadManifestFromFile(prev)
		require.NoError(t, err)
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		u, stripped := newETagStripper2014(t, sl.url, manifestPath2026(e, prefix, v1), "")
		client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(u),
			Credentials: e.s3.Options().Credentials}, func(o *s3.Options) { o.UsePathStyle = true })
		listed, err := incrementalParent(ctx, io.Discard, client, e.bucket, prefix, v1, parentRole{})
		require.NoError(t, err)

		store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
		require.NoError(t, checkIncrementalParentData(ctx, io.Discard, listed, parentRole{}, local,
			storedVersion(store, v1, false)))
		require.Positive(t, sl.passed.Load(), "the version was never listed again")
		require.Positive(t, stripped.Load(), "the store's listings gave no ETags")
		assert.NoError(t, listed.verify(ctx), "the manifest read is the one stored")
	})
}

// TestSync_ACompactionAfterTheSnapshotOnAStoreListingNoETagsIsRefused pins
// #2026 item 2. The check at the write lists the parent's objects again and
// compares them with the snapshot. On a store whose listings give no ETags,
// a rewrite of the parent's manifest in place after the snapshot, as a
// `dataset prune` compaction makes, lists as it did, so the version was
// recorded on a manifest nothing judged, as in v0.51.1. The check at the
// write now reads the manifest's key by a HEAD, on such a store only, and
// compares it with the ETag of the manifest read: for `sync` and a ghostship
// cycle that reads its manifests after #2014's HEAD of it, and for an
// `upload --incremental` after its read.
func TestSync_ACompactionAfterTheSnapshotOnAStoreListingNoETagsIsRefused(t *testing.T) {
	for _, r := range parentReaders1978 {
		t.Run(r.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2026 a\n",
				"b.txt": "cargoship-test 2026 b\n"})
			prefix, again := r.first(t, e, src)
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 1)
			v1 := vs[0].UploadID
			sr := newStripAndRewrite2026(t, substrateURL, afterRootListed2026(e, prefix, v1, http.MethodHead),
				rewriteAfterTheRead1978(e, prefix, v1), stripMore2026{})

			touchFile(t, src, "a.txt", "cargoship-test 2026 a, version two\n", time.Now().Add(-time.Hour))
			err := again(sr.url)
			require.Positive(t, sr.stripped.Load(), "the store's listings gave no ETags")
			require.Positive(t, sr.rewrites.Load(), "the manifest was never read again by a HEAD")
			require.Error(t, err, "the manifest judged isn't the one stored")
			t.Log(err)
			assert.ErrorContains(t, err, "was rewritten (as a dataset prune compacts a version) while the sync ran")
			assert.ErrorContains(t, err, "upload "+v1)
			assert.Len(t, deletionTestVersions(t, e, prefix), 1, "the new version wasn't recorded")
		})
	}

	// #2026 review M: an incremental upload HEADs the manifest after its
	// read, which sees a rewrite after the read, and again at the write,
	// which sees one after that HEAD. The first is the HEAD after the one
	// that finds the manifest of the version it builds on.
	for _, tc := range []struct {
		name   string
		method string
		n      int32
	}{
		{"upload --incremental, a rewrite after its read", http.MethodGet, 1},
		{"upload --incremental, a rewrite after the HEAD that holds its read", http.MethodHead, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "incr-unlisted-compacted-2026"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2026 a\n",
				"b.txt": "cargoship-test 2026 b\n"})
			_, err := e.upload(t, src, prefix, "--direct-upload=false")
			require.NoError(t, err)
			v1 := e.newUploadID(t, prefix)
			prev := e.prevManifestFile(t, prefix, v1)
			sr := newStripAndRewrite2026(t, substrateURL, nthAfterRootListed2026(e, prefix, v1, tc.method, tc.n),
				rewriteAfterTheRead1978(e, prefix, v1), stripMore2026{})
			endpointFor1625(t, sr.url)

			touchFile(t, src, "a.txt", "cargoship-test 2026 a, version two\n", time.Now().Add(-time.Hour))
			out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
			require.Positive(t, sr.stripped.Load(), "the store's listings gave no ETags:\n%s", out)
			require.Positive(t, sr.rewrites.Load(), "the manifest was never rewritten:\n%s", out)
			require.Error(t, err, "the manifest judged isn't the one stored:\n%s", out)
			t.Log(err)
			assert.ErrorContains(t, err, "upload "+v1+", --prev-manifest) was rewritten (as a dataset prune compacts a version)")
			assert.ErrorContains(t, err, "so it was not recorded")
		})
	}
}

// TestUpload_AnIncrementalThatCantHoldItsReadIsRefusedBeforeStoring pins
// #2026 review M and L1. On a store whose listings give no ETags, an
// `upload --incremental` holds the manifest it read by a HEAD after the
// read. A read that gave no ETag either left nothing to compare: a
// compaction after it was missed, and the version recorded on the rewritten
// manifest. A store whose HEADs give none, while its reads do, failed at the
// write, after the upload stored everything, and so on every run. Both are
// refused before anything is stored now, as a sync refuses them.
func TestUpload_AnIncrementalThatCantHoldItsReadIsRefusedBeforeStoring(t *testing.T) {
	for _, tc := range []struct {
		name       string
		read, head bool
		refusal    string
	}{
		{name: "a read with no ETag", read: true, refusal: "when it was read to check that its data objects are " +
			"stored, and the listing of its objects gave none either, so a rewrite of it after the read can't be " +
			"told (#2026), and this run stored nothing"},
		{name: "HEADs with no ETag", head: true, refusal: "the store reports no ETags: neither the listing of the " +
			"objects of the version this upload builds on (upload "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "incr-unheld-read-2026"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2026 a\n",
				"b.txt": "cargoship-test 2026 b\n"})
			_, err := e.upload(t, src, prefix, "--direct-upload=false")
			require.NoError(t, err)
			v1 := e.newUploadID(t, prefix)
			prev := e.prevManifestFile(t, prefix, v1)
			path := manifestPath2026(e, prefix, v1)
			sr := newStripAndRewrite2026(t, substrateURL, afterRootListed2026(e, prefix, v1, http.MethodGet),
				rewriteAfterTheRead1978(e, prefix, v1), stripMore2026{path: path,
					uploads: "/" + e.bucket + "/" + manifest.UploadsPrefix(prefix), read: tc.read, head: tc.head})
			endpointFor1625(t, sr.url)

			touchFile(t, src, "a.txt", "cargoship-test 2026 a, version two\n", time.Now().Add(-time.Hour))
			out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
			require.Positive(t, sr.stripped.Load(), "the store's listings gave no ETags:\n%s", out)
			require.Error(t, err, "the manifest judged can't be shown to be the one stored:\n%s", out)
			t.Log(err)
			assert.ErrorContains(t, err, tc.refusal)
			assert.ErrorContains(t, err, "upload "+v1)
			assert.Zero(t, sr.stores.Load(), "nothing is stored before the refusal")
			assert.Len(t, deletionTestVersions(t, e, prefix), 1, "the new version wasn't recorded")
		})
	}
}
