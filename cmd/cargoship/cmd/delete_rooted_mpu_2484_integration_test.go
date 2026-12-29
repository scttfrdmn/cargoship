//go:build integration

package cmd

import (
	"bytes"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// rootedMPUEndpoint2484 points the CLI at a proxy in front of the emulator
// that dates every object, multipart upload and part a listing returns
// 2026-01-01, as staleMultipart does, so nothing under the upload is being
// written still. With denyObjects, it answers each ListObjectsV2 of a prefix
// that starts with "/" with AccessDenied, and with denyUploads, each
// ListMultipartUploads of one (rootedMPUEndpoint2511).
func rootedMPUEndpoint2484(t *testing.T, denyObjects, denyUploads bool) {
	t.Helper()
	rootedMPUEndpoint2511(t, deny2511{objects: denyObjects, uploads: denyUploads})
}

// deny2511 is what rootedMPUEndpoint2511 refuses under the rooted prefix /x/
// (#2484, #2511 review).
type deny2511 struct {
	objects bool // each ListObjectsV2 of a prefix that starts with "/"
	uploads bool // each ListMultipartUploads of one; with first, the first only
	parts   bool // each ListParts of a key under //x/ (s3:ListMultipartUploadParts)
	abort   bool // each AbortMultipartUpload of one
	first   bool
	// then is the error code each ListMultipartUploads of a rooted prefix
	// after the first gets, with first; "" passes them.
	then string
	// slash refuses each ListMultipartUploads under /x//, where a sync
	// before v0.44.0 stored an upload to s3://b//x/ (#2545). uploads
	// without first refuses those too; with first, those are passed
	// otherwise, and only those under /x/uploads/ are counted.
	slash bool
}

// rootedMPUEndpoint2511 is rootedMPUEndpoint2484's proxy, refusing what d
// says, as a policy whose object actions are granted on b/x/* refuses them
// on b//x/: s3:ListMultipartUploadParts and s3:AbortMultipartUpload are
// granted per object key (#2511 review, I2, I3).
func rootedMPUEndpoint2511(t *testing.T, d deny2511) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	const old = "2026-01-01T00:00:00.000Z"
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		q := resp.Request.URL.Query()
		if !q.Has("list-type") && !q.Has("uploads") && (resp.Request.Method != http.MethodGet || !q.Has("uploadId")) {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		body = lastModifiedRE.ReplaceAll(body, []byte("<LastModified>"+old+"</LastModified>"))
		body = initiatedRE.ReplaceAll(body, []byte("<Initiated>"+old+"</Initiated>"))
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	var uploadsListed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		rooted := r.Method == http.MethodGet && strings.HasPrefix(q.Get("prefix"), "/")
		path := r.URL.EscapedPath()
		rootedKey := strings.Contains(path, "//x/") || strings.Contains(path, "/%2Fx/")
		code := ""
		switch {
		case rooted && d.objects && q.Has("list-type"):
			code = "AccessDenied"
		case rooted && q.Has("uploads") && strings.HasPrefix(q.Get("prefix"), "/x//"):
			if d.slash || (d.uploads && !d.first) {
				code = "AccessDenied"
			}
		case rooted && q.Has("uploads"):
			n := uploadsListed.Add(1)
			switch {
			case d.uploads && (!d.first || n == 1):
				code = "AccessDenied"
			case d.first && n > 1:
				code = d.then
			}
		case rootedKey && d.parts && r.Method == http.MethodGet && q.Has("uploadId"):
			code = "AccessDenied"
		case rootedKey && d.abort && r.Method == http.MethodDelete && q.Has("uploadId"):
			code = "AccessDenied"
		}
		if code != "" {
			status := http.StatusForbidden
			if code != "AccessDenied" {
				status = http.StatusBadRequest
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>` +
				code + `</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// rootedMPU2484 is the key of the multipart upload a run of a release before
// v0.44.0 for s3://b//x left open while it stored a chunk of upload id.
func rootedMPU2484(id string) string { return "/x/uploads/" + id + "/shard-3/chunk-in-flight.tar.zst" }

// openRootedMPU2484 opens rootedMPU2484, and checks that the emulator keeps
// it apart from x/uploads/<id>/, as S3 does.
func (e *uploadEmulator) openRootedMPU2484(t *testing.T, id string) {
	t.Helper()
	e.openMultipart(t, rootedMPU2484(id))
	require.Equal(t, []string{rootedMPU2484(id)}, e.openMultipartKeys(t, "/x/uploads/"+id))
	require.Empty(t, e.openMultipartKeys(t, "x/uploads/"+id), "the emulator lists /%s under x/ too", rootedMPU2484(id))
}

// TestDelete_AbortsAMultipartUploadOpenUnderTheRootedRoot pins #2484. A run
// of a release before v0.44.0 for s3://b//x that stopped while storing a
// chunk left its multipart upload open under /x/uploads/<id>/, billed. delete
// listed the multipart uploads under x/uploads/<id>/ only, so it never
// aborted that one, nor named it in a dry run: for an upload with no
// manifest, whose probe of /x/uploads/<id>/ looked for objects and found
// none, for one with nothing else stored, which it said wasn't stored, and
// for one whose manifest records "/x" and was moved to x/uploads/<id>/.
func TestDelete_AbortsAMultipartUploadOpenUnderTheRootedRoot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(e *uploadEmulator, t *testing.T, id string)
	}{
		{"an upload with no manifest", func(e *uploadEmulator, t *testing.T, id string) { e.orphanUpload(t, "x", id) }},
		{"an upload with nothing else stored", func(e *uploadEmulator, t *testing.T, id string) {
			e.orphanUpload(t, "x", id)
			e.deleteKeys(t, e.keys(t, "x/uploads/"+id)...)
		}},
		{"a moved upload whose manifest records /x", func(e *uploadEmulator, t *testing.T, id string) { e.unrootUpload(t, "x", id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2484 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			tc.shape(e, t, id)
			e.openRootedMPU2484(t, id)
			rootedMPUEndpoint2484(t, false, false)
			url := "s3://" + e.bucket + "/x/uploads/" + id

			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "would abort 1 multipart upload(s)", "the dry run counts it")
			assert.Contains(t, out, "s3://"+e.bucket+"/"+rootedMPU2484(id), "and names it")
			assert.Len(t, e.openMultipartKeys(t, "/x/uploads/"+id), 1, "a dry run aborts nothing")

			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deletion complete!")
			assert.Empty(t, e.openMultipartKeys(t, "/x/uploads/"+id), "delete left the multipart upload open, billed")
			assert.Empty(t, e.keys(t, "x/uploads/"+id))
		})
	}
}

// TestDelete_AnUploadWithNoManifestWhoseRootedMultipartListingFails is the
// other side of TestDelete_AbortsAMultipartUploadOpenUnderTheRootedRoot (#2484):
// when S3 refuses the listing of the multipart uploads under
// /x/uploads/<id>/, delete says so, as it says of a refused listing of the
// objects there, and goes on, for a dataset every version of which this
// build wrote. Under one with an older version it refuses, naming the root
// and the permission. A refused listing of the objects there still has the
// multipart uploads listed, and aborted.
//
// #2988 review, round 4: what it says is a note, not a warning, as no
// release that made an ID like this one (16 hex digits) stores or opens
// anything of an upload there; the one this test opens there is one opened
// by hand, which the note names, and which stays open. An upload whose ID a
// release before v0.51.0 may have made is refused, as such a release may
// have left one open there.
func TestDelete_AnUploadWithNoManifestWhoseRootedMultipartListingFails(t *testing.T) {
	for _, tc := range []struct {
		name         string
		old          bool // a version of the dataset is format 2.2
		legacy       bool // the upload's ID is one a release before v0.51.0 made
		denyObjects  bool
		denyUploads  bool
		nothingElse  bool // nothing is stored under x/uploads/<id>/
		wantRefused  bool
		wantNote     string
		wantNotFound bool
	}{
		{name: "the objects' listing refused", denyObjects: true, wantNote: "   Rooted roots:     s3://"},
		{name: "the multipart uploads' listing refused", denyUploads: true,
			wantNote: "   Rooted roots:     the multipart uploads open under s3://"},
		{name: "the multipart uploads' listing refused, a version before format 2.3", old: true, denyUploads: true,
			wantRefused: true},
		{name: "the multipart uploads' listing refused, an ID a release before v0.51.0 made", legacy: true,
			denyUploads: true, wantRefused: true},
		{name: "the multipart uploads' listing refused, nothing else stored", denyUploads: true, nothingElse: true,
			wantNotFound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2484 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			v1 := e.newUploadID(t, "x")
			if tc.old {
				e.formatBefore2141(t, "x", v1)
			}
			touchFile(t, src, "b.txt", "cargoship-test 2484 b\n", time.Now().Add(-time.Hour))
			_, err = e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x", v1)
			e.orphanUpload(t, "x", id)
			if tc.legacy {
				e.copyUploadAs(t, "x", id, legacyUploadID2988)
				e.deleteKeys(t, e.keysUnder(t, "x", id)...)
				id = legacyUploadID2988
			}
			if tc.nothingElse {
				e.deleteKeys(t, e.keys(t, "x/uploads/"+id)...)
			}
			e.openRootedMPU2484(t, id)
			rootedMPUEndpoint2484(t, tc.denyObjects, tc.denyUploads)
			before := e.bucketState(t, "x")
			root := "s3://" + e.bucket + "//x/uploads/" + id + "/"

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--yes")
			t.Log(out)
			switch {
			case tc.wantRefused:
				require.Error(t, err, "it went on without looking for multipart uploads under %s:\n%s", root, out)
				t.Log(err)
				assert.Contains(t, err.Error(), "multipart uploads of it are open under "+root)
				assert.Contains(t, err.Error(), "s3:ListBucketMultipartUploads")
				assert.Contains(t, err.Error(), "Nothing was deleted")
				if tc.legacy {
					assert.Contains(t, err.Error(), "as its ID, "+id+", may be one a release before v0.51.0 made")
				}
				assert.Equal(t, before, e.bucketState(t, "x"))
				assert.Len(t, e.openMultipartKeys(t, "/x/uploads/"+id), 1)
			case tc.wantNotFound:
				require.Error(t, err, out)
				t.Log(err)
				assert.Contains(t, err.Error(), "no manifest is stored for upload "+id)
				// #2545: and under /x//uploads/<id>/, where a sync before
				// v0.44.0 to s3://b//x/ stored one, whose listing is refused too.
				assert.Contains(t, err.Error(), "whether a multipart upload of it is open under "+root+
					", where a release before v0.52.0 stored an upload to s3://"+e.bucket+"//x, and s3://"+e.bucket+
					"//x//uploads/"+id+"/, where a release before v0.52.0 stored an upload to s3://"+e.bucket+"//x/, can't "+
					"be told")
			default:
				require.NoError(t, err, out)
				assert.Contains(t, out, "Deletion complete!")
				assert.Empty(t, e.keys(t, "x/uploads/"+id))
				assert.Contains(t, out, tc.wantNote+e.bucket+"//x/uploads/"+id+"/", "it says what it couldn't look at")
				assert.Contains(t, out, "its ID has the shape each release since v0.51.0 makes")
				for _, line := range strings.Split(out, "\n") {
					if strings.Contains(line, "⚠️") {
						assert.Contains(t, line, "Will delete", "a note, not a warning, so the budget release advice "+
							"goes on:\n%s", out)
					}
				}
				if tc.denyUploads {
					assert.Contains(t, out, "None of upload "+id+" is open there, unless one was opened by hand, or the "+
						"upload's ID was given by hand to a release before v0.51.0")
					assert.Len(t, e.openMultipartKeys(t, "/x/uploads/"+id), 1, "the one opened there by hand stays open")
				} else {
					assert.Empty(t, e.openMultipartKeys(t, "/x/uploads/"+id), "the multipart uploads there were listed, "+
						"and the one open there is aborted")
				}
			}
		})
	}
}
