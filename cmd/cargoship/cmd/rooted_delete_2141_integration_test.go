//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// The #2141 delete pins run in a versioned bucket, which the emulator needed
// before v0.136.0 to keep "/k" and "k" apart (#2142); it keeps them apart in
// any bucket now, as S3 does. They hold one spelling of each object unless a
// pin says otherwise.

// rootManifest2141 moves the final manifest of upload id, which rootUpload
// left at prefix/uploads/<id>/, to /prefix/uploads/<id>/: the layout a
// release before v0.44.0 stored an upload to s3://b//prefix in, manifest and
// all (v0.43.1's rooted sets).
func (e *uploadEmulator) rootManifest2141(t *testing.T, prefix, id string) {
	t.Helper()
	e.rootObject(t, manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))
	require.Empty(t, e.keys(t, prefix+"/uploads/"+id), "nothing of it is at the current location")
}

// put2141 stores body at key.
func (e *uploadEmulator) put2141(t *testing.T, key string, body []byte) {
	t.Helper()
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// strays2141 stores, under /prefix/uploads/<id>/, what a release before
// v0.44.0 could leave there beside an upload's recorded objects: its partial
// manifest, a plaintext file list, and a chunk no manifest records. It
// returns their keys.
func (e *uploadEmulator) strays2141(t *testing.T, prefix, id string) []string {
	t.Helper()
	root := "/" + prefix + "/uploads/" + id + "/"
	keys := []string{root + manifest.PartialManifestFileNameGZ, root + "shard-0/chunk-7.tar.zst"}
	for _, k := range keys {
		e.put2141(t, k, []byte("cargoship-test 2141 stray "+k))
	}
	return keys
}

// formatBefore2141 rewrites upload id's manifest under prefix as format 2.2,
// which every release before v0.51.0 wrote, those before v0.44.0 among them.
func (e *uploadEmulator) formatBefore2141(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	m.Version = "2.2"
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}

// rootedListEndpoint2141 points the CLI at a proxy in front of the emulator
// that answers each ListObjectsV2 of a prefix that starts with "/" with
// AccessDenied, as S3 answers a role whose policy covers only p/*, and
// returns the count of those it answered.
func rootedListEndpoint2141(t *testing.T) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("list-type") && strings.HasPrefix(q.Get("prefix"), "/") {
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

// TestDelete_ARootedUploadIsDeletedWhole pins section 2 of #2141, L1 of the
// #2139 review. An upload whose manifest records the prefix "/x" has objects
// under /x/uploads/<id>/: its data, as a v0.44.0–v0.51.1 resume of a state a
// release before v0.44.0 saved left it, or its manifest too, as such a
// release stored it, and what that release left there beside them, its
// partial manifest and unrecorded chunks. delete listed only
// x/uploads/<id>/, so #2139 refused it, and before that it left them billed
// and printed "Deletion complete!". It deletes every object of the upload
// under either root now, the ones its manifest doesn't name too, by either
// spelling of the URL.
func TestDelete_ARootedUploadIsDeletedWhole(t *testing.T) {
	for _, tc := range []struct {
		name, layout, url string
		args              []string
	}{
		{name: "resume layout, chunked", args: []string{"--direct-upload=false"}},
		{name: "resume layout, direct", args: []string{"--direct-upload=true"}},
		{name: "resume layout, some chunks under /x/", layout: "split", args: []string{"--direct-upload=false", "--shard-count", "4"}},
		{name: "resume layout, chunked, by s3://b//x", url: "//x", args: []string{"--direct-upload=false"}},
		{name: "v0.43.1 layout, chunked", layout: "v0.43.1", args: []string{"--direct-upload=false"}},
		{name: "v0.43.1 layout, direct", layout: "v0.43.1", args: []string{"--direct-upload=true"}},
		{name: "v0.43.1 layout, chunked, by s3://b//x", layout: "v0.43.1", url: "//x", args: []string{"--direct-upload=false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2141 a\n", "b.txt": "cargoship-test 2141 b\n"})
			if tc.layout == "split" {
				src = interruptedSource(t) // over several shards: several chunks
			}
			_, err := e.upload(t, src, "x", tc.args...)
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			switch tc.layout {
			case "split":
				e.splitUpload(t, "x", id)
			case "v0.43.1":
				e.rootUpload(t, "x", id)
				e.rootManifest2141(t, "x", id)
			default:
				e.rootUpload(t, "x", id)
			}
			strays := e.strays2141(t, "x", id)
			at := tc.url
			if at == "" {
				at = "/x"
			}
			u := "s3://" + e.bucket + at + "/uploads/" + id

			before := e.bucketState(t, "x")
			out, err := runOut(t, NewDeleteCmd(), u, "--region", testRegion, "--dry-run")
			require.NoError(t, err, "dry run:\n%s", out)
			assert.Contains(t, out, "s3://"+e.bucket+"//x/uploads/"+id+"/", "it names the objects under /x/uploads/%s/", id)
			assert.Equal(t, before, e.bucketState(t, "x"), "a dry run deletes nothing")

			out, err = runOut(t, NewDeleteCmd(), u, "--region", testRegion, "--yes")
			require.NoError(t, err, "delete:\n%s", out)
			assert.Contains(t, out, "Deletion complete!")
			assert.Contains(t, out, "Not in manifest:  2 object(s) under s3://"+e.bucket+"//x/uploads/"+id+"/",
				"it says what it found there that the manifest doesn't name, and where (#2472 review, N5)")
			assert.NotContains(t, out, "Already gone", "each object the manifest names is where a read finds it")
			assert.Empty(t, e.keys(t, "/x/uploads/"+id), "every object under /x/uploads/%s/ is deleted, %q among them", id, strays)
			assert.Empty(t, e.keys(t, "x/uploads/"+id), "and every one under x/uploads/%s/", id)
		})
	}
}

// TestDelete_ARootedDirectUploadWhoseFilesPathJoinStoredApartIsDeleted pins
// #2141 for the layout of #2143: a direct upload a release before v0.44.0
// stored for s3://b//x//y, recording "/x//y", with its files under
// /x/y/uploads/<id>/files/, where path.Join put them, and its manifest under
// x//y/uploads/<id>/, as a v0.44.0–v0.51.1 resume leaves it. #2161 refused
// its delete; it is deleted whole now, files and manifest.
func TestDelete_ARootedDirectUploadWhoseFilesPathJoinStoredApartIsDeleted(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
	files := e.rootedCleaned2143(t, id, true)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x//y/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, "delete:\n%s", out)
	assert.Contains(t, out, "Deletion complete!")
	assert.NotContains(t, out, "Already gone")
	assert.Empty(t, e.state2143(t), "its files, %q, and its manifest are deleted", files)
}

// TestDelete_AVersionARootedVersionBuildsOnIsRefused pins M1 of the #2139
// review. A version a release before v0.44.0 stored for s3://b//x is under
// /x/uploads/<id>/, manifest and all. delete's guard listed only
// x/uploads/, so it didn't see such a version built on the one deleted,
// and the delete stranded it. It is a dependent now, and the delete of its
// parent is refused, nothing deleted, as #592 refuses one under x/uploads/.
// The newest version, which nothing builds on, is deleted, and its parent
// still restores.
//
// The second case is a parent written before v0.44.0 for s3://b/x, with no
// leading slash, and a version such a release built on it for s3://b//x, as
// `upload --incremental --prev-manifest` builds one on any parent. The
// parent records "x", so it says nothing of /x/, and no version under
// x/uploads/ records "/x"; but it is format 2.2, as every release before
// v0.51.0 wrote, so the guard lists /x/uploads/ too.
func TestDelete_AVersionARootedVersionBuildsOnIsRefused(t *testing.T) {
	for _, parentRooted := range []bool{true, false} {
		name := "both stored for s3://b//x"
		if !parentRooted {
			name = "the parent stored for s3://b/x before v0.51.0"
		}
		t.Run(name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			want := map[string]string{"old.txt": "cargoship-test 2141 old\n"}
			src := writeSourceTree(t, want)
			args := []string{"--direct-upload=false"}
			_, err := e.upload(t, src, "x", args...)
			require.NoError(t, err)
			v1 := e.newUploadID(t, "x")
			touchFile(t, src, "new.txt", "cargoship-test 2141 new\n", time.Now().Add(-time.Hour))
			_, err = e.upload(t, src, "x", append(args, "--incremental", "--prev-manifest", e.prevManifestFile(t, "x", v1))...)
			require.NoError(t, err)
			v2 := e.newUploadID(t, "x", v1)
			if parentRooted {
				e.rootUpload(t, "x", v1)
				e.rootManifest2141(t, "x", v1)
			} else {
				e.formatBefore2141(t, "x", v1)
			}
			e.rootUpload(t, "x", v2)
			e.rootManifest2141(t, "x", v2)
			before := e.bucketState(t, "x")

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+v1, "--region", testRegion, "--yes")
			require.Error(t, err, "the delete of the version %s builds on:\n%s", v2, out)
			t.Log(err)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, err.Error(), "refusing to delete "+v1+": 1 dependent upload(s) ("+v2+") would be stranded")
			assert.Equal(t, before, e.bucketState(t, "x"), "nothing was deleted")

			out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+v2, "--region", testRegion, "--yes")
			require.NoError(t, err, "the delete of the newest version:\n%s", out)
			assert.Empty(t, e.keys(t, "/x/uploads/"+v2))
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/x/uploads/"+v1, dest, "--region", testRegion, "--all")
			require.NoError(t, err, "the parent still restores:\n%s", out)
			got, err := os.ReadFile(findRestored(t, dest, "old.txt"))
			require.NoError(t, err)
			assert.Equal(t, want["old.txt"], string(got))
		})
	}
}

// TestDelete_ARootedUploadStoredTwiceIsRefused pins the copy half of M1 of
// the #2139 review. A final manifest of the upload is under x/uploads/<id>/
// and another under /x/uploads/<id>/: a copy of a v0.43.1 layout made so a
// release before v0.53.0 could read it, or of a resume's manifest. Each
// records "/x", so the keys of either name the objects under
// /x/uploads/<id>/, and #2139 as first written deleted the original's chunk
// with the copy's objects. A delete refuses it now, naming both, and
// deletes nothing.
func TestDelete_ARootedUploadStoredTwiceIsRefused(t *testing.T) {
	for _, layout := range []string{"v0.43.1, copied to x/uploads/<id>/", "resume, its manifest copied to /x/uploads/<id>/"} {
		t.Run(layout, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2141 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			e.rootUpload(t, "x", id)
			rooted, current := "/x/uploads/"+id+"/", "x/uploads/"+id+"/"
			if strings.HasPrefix(layout, "v0.43.1") {
				e.rootManifest2141(t, "x", id)
				for _, k := range e.keys(t, "/x/uploads/"+id) {
					e.put2141(t, current+strings.TrimPrefix(k, rooted), e.objectBody(t, k))
				}
			} else {
				name := current + manifest.ManifestFileNameGZ
				e.put2141(t, "/"+name, e.objectBody(t, name))
			}
			before := e.bucketState(t, "x")

			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x/uploads/" + id, "--region", testRegion},
					args...)...)
				require.Error(t, err, "delete %v:\n%s", args, out)
				t.Log(err)
				assert.Equal(t, ExitError, ExitCode(err))
				assert.Contains(t, err.Error(), "refusing to delete upload "+id)
				assert.Contains(t, err.Error(), "a final manifest of it is stored under both s3://"+e.bucket+"/"+current+" and s3://"+
					e.bucket+"/"+rooted)
				assert.Contains(t, err.Error(), "Nothing was deleted")
				assert.NotContains(t, err.Error(), strayPrefixGuide, "the guide stops at a root that holds a final manifest")
				assert.Equal(t, before, e.bucketState(t, "x"), "delete %v deleted nothing", args)
			}
		})
	}
}

// TestDelete_RefusesWhenItCantListTheRootedPrefix pins what a delete does
// when S3 denies it the listing under /x/ it needs (#2141): of
// /x/uploads/<id>/, for an upload that records "/x" (a moved one, whose
// objects may yet be there), or of /x/uploads/, for the versions there that
// could build on the one deleted, when a version under x/uploads/ records
// "/x" or was written before v0.51.0. It refuses, naming the prefix and the
// permission, and deletes nothing. It never goes on without the listing.
func TestDelete_RefusesWhenItCantListTheRootedPrefix(t *testing.T) {
	for _, tc := range []struct {
		name, layout, listed, why string
	}{
		{name: "an upload that records /x, moved", layout: "moved", listed: "/x/uploads/<id>/"},
		{name: "a version built on one that records /x", layout: "child", listed: "/x/uploads/",
			why: `records the prefix "/x"`},
		{name: "an upload written before v0.51.0", layout: "old", listed: "/x/uploads/",
			why: "upload <id> records manifest format 2.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2141 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			switch tc.layout {
			case "moved":
				e.unrootUpload(t, "x", id)
			case "child":
				touchFile(t, src, "b.txt", "cargoship-test 2141 b\n", time.Now().Add(-time.Hour))
				_, err = e.upload(t, src, "x", "--direct-upload=false", "--incremental", "--prev-manifest", e.prevManifestFile(t, "x", id))
				require.NoError(t, err)
				child := e.newUploadID(t, "x", id)
				e.unrootUpload(t, "x", id)
				id = child
			case "old":
				e.formatBefore2141(t, "x", id)
			}
			before := e.bucketState(t, "x")
			denied := rootedListEndpoint2141(t)
			listed := "s3://" + e.bucket + "/" + strings.ReplaceAll(tc.listed, "<id>", id)

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--yes")
			require.Error(t, err, "delete went on without the listing of %s:\n%s", listed, out)
			t.Log(err)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, err.Error(), "refusing to delete upload "+id)
			assert.Contains(t, err.Error(), listed, "it names the prefix")
			assert.Contains(t, err.Error(), "s3:ListBucket", "and the permission")
			assert.Contains(t, err.Error(), "AccessDenied", "and the listing that failed")
			if tc.why != "" {
				// #2472 review, N5: and the version and why.
				assert.Contains(t, err.Error(), strings.ReplaceAll(tc.why, "<id>", id))
			}
			assert.Contains(t, err.Error(), "Nothing was deleted")
			assert.Positive(t, denied.Load())
			assert.Equal(t, before, e.bucketState(t, "x"), "nothing was deleted")
		})
	}
}

// TestDelete_ADatasetThisBuildWroteDoesntListTheRootedPrefix pins the other
// side of TestDelete_RefusesWhenItCantListTheRootedPrefix: a dataset whose
// versions this build wrote (format 2.3, since v0.51.0) records no "/x", so
// no release before v0.44.0 can have built on one of them, and a delete
// lists nothing under /x/. A role whose policy covers only x/* deletes its
// versions as before #2141.
func TestDelete_ADatasetThisBuildWroteDoesntListTheRootedPrefix(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2141 a\n"})
	_, err := e.upload(t, src, "x", "--direct-upload=false")
	require.NoError(t, err)
	v1 := e.newUploadID(t, "x")
	touchFile(t, src, "b.txt", "cargoship-test 2141 b\n", time.Now().Add(-time.Hour))
	_, err = e.upload(t, src, "x", "--direct-upload=false", "--incremental", "--prev-manifest", e.prevManifestFile(t, "x", v1))
	require.NoError(t, err)
	v2 := e.newUploadID(t, "x", v1)
	denied := rootedListEndpoint2141(t)

	for _, id := range []string{v2, v1} {
		out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--yes")
		require.NoError(t, err, "delete %s:\n%s", id, out)
		assert.Empty(t, e.keys(t, "x/uploads/"+id))
	}
	assert.Zero(t, denied.Load(), "a delete listed under /x/")
}

// TestDelete_AVersionAnInterruptedRootedRunBuildsOnIsRefused is
// TestDelete_AVersionARootedVersionBuildsOnIsRefused for a run of a release
// before v0.44.0 for s3://b//x that was interrupted: only its partial
// manifest is under /x/uploads/<id>/. It records its parent, and a resume
// finishes it on the parent's objects, so it is a dependent (#1625), and the
// delete of its parent is refused.
func TestDelete_AVersionAnInterruptedRootedRunBuildsOnIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2141 old\n"})
	args := []string{"--direct-upload=false"}
	_, err := e.upload(t, src, "x", args...)
	require.NoError(t, err)
	v1 := e.newUploadID(t, "x")
	touchFile(t, src, "new.txt", "cargoship-test 2141 new\n", time.Now().Add(-time.Hour))
	_, err = e.upload(t, src, "x", append(args, "--incremental", "--prev-manifest", e.prevManifestFile(t, "x", v1))...)
	require.NoError(t, err)
	v2 := e.newUploadID(t, "x", v1)
	e.formatBefore2141(t, "x", v1)
	e.rootUpload(t, "x", v2)
	e.rootManifest2141(t, "x", v2)
	final := "/x/uploads/" + v2 + "/" + manifest.ManifestFileNameGZ
	e.put2141(t, "/x/uploads/"+v2+"/"+manifest.PartialManifestFileNameGZ, e.objectBody(t, final))
	e.deleteKeys(t, final)
	before := e.bucketState(t, "x")

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+v1, "--region", testRegion, "--yes")
	require.Error(t, err, "the delete of the version an interrupted run built on:\n%s", out)
	t.Log(err)
	assert.Contains(t, err.Error(), "refusing to delete "+v1+": 1 dependent upload(s) ("+v2+") would be stranded "+
		"(interrupted, with a partial manifest only: "+v2+")")
	assert.Equal(t, before, e.bucketState(t, "x"), "nothing was deleted")
}
