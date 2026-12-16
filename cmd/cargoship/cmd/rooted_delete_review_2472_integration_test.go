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
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// agedRootedListEndpoint2472 is rootedListEndpoint2141 that also gives every
// object a listing returns an old LastModified, as staleListing does, so an
// upload with no manifest is one no run is still storing (#1563). With deny,
// it answers each ListObjectsV2 of a prefix that starts with "/" with
// AccessDenied, as S3 answers a role whose policy covers only p/*, and
// counts them.
func agedRootedListEndpoint2472(t *testing.T, deny bool) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if !resp.Request.URL.Query().Has("list-type") {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		body = lastModifiedRE.ReplaceAll(body, []byte("<LastModified>2026-01-01T00:00:00.000Z</LastModified>"))
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); deny && q.Has("list-type") && strings.HasPrefix(q.Get("prefix"), "/") {
			n.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return &n
}

// TestDelete_AnUploadWithNoManifestAndObjectsUnderTheRootedRootIsRefused
// pins I1 of the #2472 review. An upload with no manifest of any kind is
// found by listing its uploads/<id>/ (#1563), and #2472 refused one with
// objects under /x/uploads/<id>/ too, where a run of a release before
// v0.44.0 for s3://b//x left them. It looked there only for --prefix /x: by
// either spelling of the URL, which the parser reads as x, or --prefix x, it
// deleted x/uploads/<id>/, printed "Deletion complete!", and left the
// objects under /x/uploads/<id>/ billed, that run's plaintext partial
// manifest among them. With objects only under /x/uploads/<id>/, it said
// nothing else was stored. It looks there from the prefix given, and
// refuses, naming the root and the guide, and deletes nothing.
func TestDelete_AnUploadWithNoManifestAndObjectsUnderTheRootedRootIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   func(bucket, id string) []string
		rooted bool // its objects are only under /x/uploads/<id>/
	}{
		{name: "by s3://b/x", args: func(b, id string) []string { return []string{"s3://" + b + "/x/uploads/" + id} }},
		{name: "by s3://b//x", args: func(b, id string) []string { return []string{"s3://" + b + "//x/uploads/" + id} }},
		{name: "by --prefix x", args: func(b, id string) []string {
			return []string{"--bucket", b, "--prefix", "x", "--upload-id", id}
		}},
		{name: "by --prefix /x", args: func(b, id string) []string {
			return []string{"--bucket", b, "--prefix", "/x", "--upload-id", id}
		}},
		{name: "with its objects only under /x/", rooted: true,
			args: func(b, id string) []string { return []string{"s3://" + b + "/x/uploads/" + id} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2472 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			e.orphanUpload(t, "x", id)
			if tc.rooted {
				for _, k := range e.keys(t, "x/uploads/"+id) {
					e.rootObject(t, k)
				}
			}
			strays := e.strays2141(t, "x", id)
			agedRootedListEndpoint2472(t, false)
			before := e.bucketState(t, "x")
			args := append(tc.args(e.bucket, id), "--region", testRegion)

			for _, mode := range []string{"--dry-run", "--yes"} {
				out, err := runOut(t, NewDeleteCmd(), append(args, mode)...)
				require.Error(t, err, "%s of an upload with objects under /x/uploads/%s/, %q among them:\n%s", mode, id,
					strays, out)
				t.Log(err)
				assert.Contains(t, err.Error(), "refusing to delete upload "+id)
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"//x/uploads/"+id+"/", "it names the root")
				assert.Contains(t, err.Error(), strayPrefixGuide, "and the guide")
				assert.Contains(t, err.Error(), "Nothing was deleted")
				assert.NotContains(t, err.Error(), "nothing else is stored")
				assert.NotContains(t, out, "Deletion complete!")
				assert.Equal(t, before, e.bucketState(t, "x"), "%s deleted nothing", mode)
			}
		})
	}
}

// TestDelete_AnUploadWithNoManifestOfADatasetThisBuildWrote is the other
// side of TestDelete_AnUploadWithNoManifestAndObjectsUnderTheRootedRootIsRefused:
// for a dataset whose versions record no "/x" and are format 2.3, a role
// whose policy covers only x/* deletes an upload with no manifest as before,
// and is told what it couldn't look at. Under a dataset with an older
// version, it is refused, naming the prefix and the permission.
func TestDelete_AnUploadWithNoManifestOfADatasetThisBuildWrote(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(map[bool]string{false: "every version format 2.3", true: "a version before format 2.3"}[old], func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2472 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			v1 := e.newUploadID(t, "x")
			if old {
				e.formatBefore2141(t, "x", v1)
			}
			touchFile(t, src, "b.txt", "cargoship-test 2472 b\n", time.Now().Add(-time.Hour))
			_, err = e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x", v1)
			e.orphanUpload(t, "x", id)
			denied := agedRootedListEndpoint2472(t, true)
			before := e.bucketState(t, "x")

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--yes")
			if old {
				require.Error(t, err, "it went on without looking under /x/uploads/%s/:\n%s", id, out)
				t.Log(err)
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"//x/uploads/"+id+"/")
				assert.Contains(t, err.Error(), "s3:ListBucket")
				assert.Contains(t, err.Error(), "Nothing was deleted")
				assert.Equal(t, before, e.bucketState(t, "x"))
				return
			}
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deletion complete!")
			assert.Empty(t, e.keys(t, "x/uploads/"+id))
			assert.Contains(t, out, "s3://"+e.bucket+"//x/uploads/"+id+"/", "it says what it couldn't look at")
			assert.Positive(t, denied.Load())
		})
	}
}

// TestDelete_TheNewestVersionOfADatasetWithAnOlderParent pins the rule the
// #2472 review narrowed. A delete's guard lists /x/uploads/ for a version
// written before format 2.3 only when it is the upload deleted or one that
// depends on it: a version a release before v0.44.0 stored there that would
// be stranded builds on one of those. Deleting the newest version of a
// dataset whose parent is format 2.2 listed /x/uploads/ too, and a role
// whose policy covers only x/* was refused.
func TestDelete_TheNewestVersionOfADatasetWithAnOlderParent(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2472 a\n"})
	_, err := e.upload(t, src, "x", "--direct-upload=false")
	require.NoError(t, err)
	v1 := e.newUploadID(t, "x")
	touchFile(t, src, "b.txt", "cargoship-test 2472 b\n", time.Now().Add(-time.Hour))
	_, err = e.upload(t, src, "x", "--direct-upload=false", "--incremental", "--prev-manifest", e.prevManifestFile(t, "x", v1))
	require.NoError(t, err)
	v2 := e.newUploadID(t, "x", v1)
	e.formatBefore2141(t, "x", v1)
	denied := rootedListEndpoint2141(t)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+v2, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deletion complete!")
	assert.Empty(t, e.keys(t, "x/uploads/"+v2))
	assert.Zero(t, denied.Load(), "it listed under /x/")

	// The parent, format 2.2, still lists it, and is refused, naming why.
	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+v1, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	t.Log(err)
	assert.Contains(t, err.Error(), "upload "+v1+" records manifest format 2.2", "it names the version and why")
	assert.Contains(t, err.Error(), "s3:ListBucket")
}

// v043DirectResumed2472 lays direct upload id, which this build stored under
// prefix, out as a release before v0.44.0 stored one to s3://b//prefix, and
// a v0.44.0–v0.51.1 resume of it finished: each file at
// /prefix/uploads/<id>/<path>, with no files/ directory (git show
// v0.43.1:pkg/pipeline/direct_uploader.go), and the manifest, recording
// "/prefix", at prefix/uploads/<id>/.
func (e *uploadEmulator) v043DirectResumed2472(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.True(t, m.IsDirectUpload())
	files := manifest.UploadKey(prefix, id, "files/")
	for i := range m.Files {
		f := &m.Files[i]
		rel, ok := strings.CutPrefix(f.S3Key, files)
		require.True(t, ok, "this build stores %s under %s", f.S3Key, files)
		key := path.Join("/"+prefix, "uploads", id, rel)
		body := e.objectBody(t, f.S3Key)
		e.deleteKeys(t, f.S3Key)
		e.put2141(t, key, body)
		f.S3Key = key
	}
	m.Prefix = "/" + prefix
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}

// TestDelete_ASourceFileNamedLikeAManifestIsntACopy pins I2 of the #2472
// review. A release before v0.44.0 stored a direct upload's files at
// /x/uploads/<id>/<path>, so a source file named manifest.json at the top of
// the tree is at /x/uploads/<id>/manifest.json, and a v0.44.0–v0.51.1 resume
// of it put the manifest under x/uploads/<id>/. delete took that file for a
// second final manifest, and refused with "stored under both", which says to
// remove one of the two manifests. It is the upload's file, and the upload
// is deleted whole.
func TestDelete_ASourceFileNamedLikeAManifestIsntACopy(t *testing.T) {
	for _, name := range []string{"manifest.json", "manifest.json.gz"} {
		t.Run(name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{name: "cargoship-test 2472 {\"name\": \"app\"}\n",
				"d/b.txt": "cargoship-test 2472 b\n"})
			_, err := e.upload(t, src, "x", "--force-direct-upload")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			e.v043DirectResumed2472(t, "x", id)
			require.Contains(t, e.keys(t, "/x/uploads/"+id), "/x/uploads/"+id+"/"+name)
			u := "s3://" + e.bucket + "/x/uploads/" + id

			out, err := runOut(t, NewDeleteCmd(), u, "--region", testRegion, "--dry-run")
			require.NoError(t, err, "dry run:\n%s", out)
			assert.NotContains(t, out, "stored under both")
			out, err = runOut(t, NewDeleteCmd(), u, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deletion complete!")
			assert.Empty(t, e.bucketState(t, "x"), "the upload is deleted whole")
		})
	}
}

// TestDelete_SaysWhatItLeavesUnderTheCleanedRoot pins N2 of the #2472
// review. For a direct upload a release before v0.44.0 stored for
// s3://b//x//y (#2143), an object under /x/y/uploads/<id>/ that its manifest
// doesn't name is left, as that tree is also where an upload to s3://b//x/y
// is stored, but it was left without a word. It is named now. The v0.43.1
// form of that layout, with the manifest under /x//y/uploads/<id>/, is
// deleted whole by either spelling of the URL (N4).
func TestDelete_SaysWhatItLeavesUnderTheCleanedRoot(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		resumed   bool
	}{
		{name: "resume layout", url: "/x//y", resumed: true},
		{name: "v0.43.1 layout", url: "/x//y"},
		{name: "v0.43.1 layout, by s3://b//x//y", url: "//x//y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
			e.rootedCleaned2143(t, id, tc.resumed)
			extra := "/x/y/uploads/" + id + "/files/extra.txt"
			e.put2141(t, extra, []byte("cargoship-test 2472 extra\n"))

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+tc.url+"/uploads/"+id, "--region", testRegion, "--yes")
			require.NoError(t, err, "delete:\n%s", out)
			assert.Contains(t, out, "Deletion complete!")
			assert.Equal(t, []string{extra}, e.state2143(t), "only the object it doesn't name is left")
			assert.Contains(t, out, "1 object(s) under s3://"+e.bucket+"//x/y/uploads/"+id+"/ the manifest doesn't name")
			assert.Contains(t, out, extra)
		})
	}
}
