//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// listedETag2014 is an object's ETag in a ListObjectsV2 response.
var listedETag2014 = regexp.MustCompile(`<ETag>[^<]*</ETag>`)

// How newETagStripper2014 answers a HEAD of the manifest.
const (
	headNoETag2014 = "no ETag"
	headGone2014   = "gone"
)

// newETagStripper2014 is a proxy in front of upstream whose listings give no
// ETags, as an S3-compatible store's may while its reads give one (#2014
// review L1). stripped counts the listings it took ETags out of. head is
// how a HEAD of path, the manifest's, is answered: as stored for "",
// without an ETag for headNoETag2014, as a store that reports none, and as
// gone for headGone2014 once the upload's own root was listed, as when the
// manifest is removed after the snapshot's listing.
func newETagStripper2014(t *testing.T, upstream, path, head string) (u string, stripped *atomic.Int32) {
	t.Helper()
	target, err := url.Parse(upstream)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	stripped = new(atomic.Int32)
	key := path[strings.Index(path[1:], "/")+2:]
	root := key[:strings.LastIndex(key, "/")+1]
	var rootListed atomic.Bool
	proxy.ModifyResponse = func(r *http.Response) error {
		switch req := r.Request; {
		case req.Method == http.MethodHead && req.URL.Path == path && head == headNoETag2014:
			r.Header.Del("ETag")
		case req.Method == http.MethodHead && req.URL.Path == path && head == headGone2014 && rootListed.Load():
			r.StatusCode, r.Status = http.StatusNotFound, "404 Not Found"
			r.Header.Del("ETag")
			r.Header.Set("Content-Length", "0")
			r.ContentLength = 0
		case req.Method == http.MethodGet && req.URL.Query().Get("list-type") == "2":
			if req.URL.Query().Get("prefix") == root {
				rootListed.Store(true)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return err
			}
			_ = r.Body.Close()
			if listedETag2014.Match(body) {
				stripped.Add(1)
				body = listedETag2014.ReplaceAll(body, nil)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		}
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv.URL, stripped
}

// TestSync_AParentListedWithoutETagsIsReadAgainByAHead pins #2014's review
// L1. On a store whose listings give no ETags while its reads give one, the
// snapshot held the read's ETag for the manifest read and the check at the
// write compared it with the listing's "", so every sync was refused as a
// rewrite and "run sync again" never succeeded. The manifest's key is read
// again by a HEAD when its listing gives no ETag: the read's ETag builds on
// the version, another is the rewrite #1978 refuses, and none is a store
// that reports no ETags, refused as one, never as a rewrite. A manifest
// gone by the HEAD is held as read, which the check at the write refuses.
func TestSync_AParentListedWithoutETagsIsReadAgainByAHead(t *testing.T) {
	for _, r := range parentReaders1978 {
		t.Run(r.name, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				afterRead func(e *uploadEmulator, prefix, id string) func(context.Context) error
				head      string // how a HEAD of the manifest is answered
				readETag  func(stored string) string
				refusal   string // "" for none
			}{
				{name: "nothing changed after the read"},
				{name: "a rewrite of the manifest read", afterRead: rewriteAfterTheRead1978,
					refusal: "was rewritten (as a dataset prune compacts a version) while the sync ran"},
				// #1796 review: an ETag without its quotes is the same object.
				{name: "a read that reports the ETag without its quotes", readETag: func(stored string) string {
					return strings.Trim(stored, `"`)
				}},
				{name: "a store that reports no ETags", head: headNoETag2014, refusal: "the store reports no ETags"},
				{name: "a manifest gone by the HEAD", head: headGone2014,
					refusal: "was rewritten (as a dataset prune compacts a version) while the sync ran"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					e := newUploadEmulator(t)
					src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2014 a\n",
						"b.txt": "cargoship-test 2014 b\n"})
					prefix, again := r.first(t, e, src)
					vs := deletionTestVersions(t, e, prefix)
					require.Len(t, vs, 1)
					v1 := vs[0].UploadID
					var afterRead func(context.Context) error
					if tc.afterRead != nil {
						afterRead = tc.afterRead(e, prefix, v1)
					}
					rr := newReadRewriter1978(t, e, prefix, v1, afterRead, tc.readETag)
					path := "/" + e.bucket + "/" + manifest.UploadsPrefix(prefix) + v1 + "/" + manifest.ManifestFileNameGZ
					u, stripped := newETagStripper2014(t, rr.url, path, tc.head)

					touchFile(t, src, "a.txt", "cargoship-test 2014 a, version two\n", time.Now().Add(-time.Hour))
					err := again(u)
					require.Positive(t, rr.reads.Load(), "v1's manifest was never read")
					require.Positive(t, stripped.Load(), "the store's listings gave no ETags")
					if tc.afterRead != nil {
						require.Positive(t, rr.rewrites.Load(), "nothing changed after the read")
					}
					vs = deletionTestVersions(t, e, prefix)
					if tc.refusal == "" {
						require.NoError(t, err, "a listing without ETags is no rewrite")
						require.Len(t, vs, 2)
						assert.Equal(t, v1, vs[1].PreviousManifestID, "it builds on v1")
						return
					}
					require.Error(t, err, "the version it builds on can't be judged")
					t.Log(err)
					assert.ErrorContains(t, err, tc.refusal)
					assert.ErrorContains(t, err, "upload "+v1)
					if tc.head == headNoETag2014 {
						assert.NotContains(t, err.Error(), "rewritten", "nothing was rewritten")
					}
					assert.Len(t, vs, 1, "the new version wasn't recorded")
				})
			}
		})
	}
}
