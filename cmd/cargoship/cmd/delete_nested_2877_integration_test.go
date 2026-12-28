//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// nested2877 is an upload A under prefix and an upload B stored inside A's
// root, at <prefix>/uploads/<A>/inner (#2877).
type nested2877 struct {
	prefix, a  string
	bPrefix, b string
	bKeys      []string // every object of B's, its manifest among them
}

// aRoot is A's own root.
func (n nested2877) aRoot() string { return n.prefix + "/uploads/" + n.a + "/" }

// bRoot is B's root, inside A's.
func (n nested2877) bRoot() string { return n.bPrefix + "/uploads/" + n.b + "/" }

// url is A's URL, as upload prints it.
func (n nested2877) url(bucket string) string {
	return "s3://" + bucket + "/" + n.prefix + "/uploads/" + n.a
}

// uploadMode is the --direct-upload flag of a direct or a chunked upload.
func uploadMode(direct bool) string {
	if direct {
		return "--direct-upload"
	}
	return "--direct-upload=false"
}

// nest2877 uploads A under prefix, then B under A's root, each direct or
// chunked by direct.
func (e *uploadEmulator) nest2877(t *testing.T, prefix string, direct bool) nested2877 {
	t.Helper()
	srcA := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2877 a\n", "d/a2.txt": "cargoship-test 2877 a2\n"})
	out, err := e.upload(t, srcA, prefix, uploadMode(direct))
	require.NoError(t, err, out)
	n := nested2877{prefix: prefix, a: uploadIDFromKeys(t, prefix, e.keys(t, prefix))}
	n.bPrefix = n.aRoot() + "inner"
	srcB := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 2877 b\n", "sub/b2.txt": "cargoship-test 2877 b2\n"})
	out, err = e.upload(t, srcB, n.bPrefix, uploadMode(direct))
	require.NoError(t, err, out)
	n.bKeys = e.keys(t, n.bPrefix)
	n.b = uploadIDFromKeys(t, n.bPrefix, n.bKeys)
	require.Contains(t, n.bKeys, n.bRoot()+manifest.ManifestFileNameGZ, "B stores its manifest in its root")
	return n
}

// requireNestedIntact fails unless every object of B's is still stored and
// B's manifest reads, and nothing of A's own is left.
func (e *uploadEmulator) requireNestedIntact(t *testing.T, n nested2877, out string) {
	t.Helper()
	left := e.keys(t, n.prefix)
	for _, k := range n.bKeys {
		assert.Contains(t, left, k, "the delete of A removed an object of B, stored inside A's root:\n%s", out)
	}
	_, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, n.bPrefix, n.b)
	assert.NoError(t, err, "B's manifest must still read:\n%s", out)
	var own []string
	for _, k := range left {
		if strings.HasPrefix(k, n.aRoot()) && !strings.HasPrefix(k, n.bPrefix+"/") {
			own = append(own, k)
		}
	}
	assert.Empty(t, own, "A's own objects must go:\n%s", out)
}

// TestDelete_KeepsAnUploadStoredInsideItsRoot pins #2877: delete of upload
// A swept, as objects its manifest doesn't name (#1432), every object under
// its uploads/<A>/, and an upload B stored inside it, at
// <prefix>/uploads/<A>/inner/uploads/<B>/, went whole, its manifest too,
// with exit 0. The guard read only the manifests directly under
// <prefix>/uploads/, so it never saw B's. The same sweep takes everything
// under uploads/<A>/ of an interrupted upload, one whose partial manifest
// can't be read (--allow-unreadable), and one with no manifest. B is kept,
// and named as Not deleted, for a direct and a chunked upload.
func TestDelete_KeepsAnUploadStoredInsideItsRoot(t *testing.T) {
	for _, direct := range []bool{true, false} {
		for _, tc := range []struct {
			name  string
			shape func(e *uploadEmulator, t *testing.T, n nested2877)
			args  []string
		}{
			{name: "a complete upload", shape: func(*uploadEmulator, *testing.T, nested2877) {}},
			{name: "an interrupted upload", shape: func(e *uploadEmulator, t *testing.T, n nested2877) {
				e.interruptUpload(t, n.prefix, n.a)
			}},
			{name: "an interrupted upload whose partial manifest can't be read", shape: func(e *uploadEmulator, t *testing.T,
				n nested2877) {
				e.interruptUpload(t, n.prefix, n.a)
				e.putObject(t, n.aRoot()+manifest.PartialManifestFileNameGZ, "cargoship-test 2877 not a manifest")
			}, args: []string{"--allow-unreadable"}},
			{name: "an upload with no manifest", shape: func(e *uploadEmulator, t *testing.T, n nested2877) {
				e.orphanUpload(t, n.prefix, n.a)
			}},
		} {
			t.Run(uploadMode(direct)+"/"+tc.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				n := e.nest2877(t, "nest2877", direct)
				tc.shape(e, t, n)
				staleListing(t, nil)

				out, err := runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion, "--dry-run"},
					tc.args...)...)
				require.NoError(t, err, out)
				assert.Contains(t, out, "Not deleted:", "the plan must say B's objects stay:\n%s", out)
				assert.Contains(t, out, "s3://"+e.bucket+"/"+n.bRoot(), "the plan must name B's root:\n%s", out)
				assert.NotContains(t, out, "   - s3://"+e.bucket+"/"+n.bRoot()+manifest.ManifestFileNameGZ+"\n",
					"the dry run must not list B's manifest for deletion:\n%s", out)

				out, err = runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion, "--yes"},
					tc.args...)...)
				require.NoError(t, err, out)
				t.Log(out)
				e.requireNestedIntact(t, n, out)
				assert.Contains(t, out, "Not deleted:", "the summary must say B's objects stay:\n%s", out)
				assert.Contains(t, out, "s3://"+e.bucket+"/"+n.bRoot(), "the summary must name B's root:\n%s", out)
			})
		}
	}
}

// TestDelete_KeepsWhatAnUploadStoredInsideItsRootNames pins #2877: an
// object under uploads/<A>/ outside any upload root, which A's manifest
// doesn't name, is A's unless a manifest stored inside A's root names it, as
// a direct upload before v0.31.0 to <prefix>/uploads/<A>/inner stored its
// files at <prefix>/uploads/<A>/inner/<path>. That one is kept too.
func TestDelete_KeepsWhatAnUploadStoredInsideItsRootNames(t *testing.T) {
	for _, direct := range []bool{true, false} {
		t.Run(uploadMode(direct), func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, "named2877", direct)
			ctx := context.Background()
			b, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.bPrefix, n.b)
			require.NoError(t, err)
			named := n.bPrefix + "/legacy.txt" // outside B's root, inside A's
			e.putObject(t, named, "cargoship-test 2877 named by B")
			b.Files = append(b.Files, manifest.FileEntry{Path: "legacy.txt", Size: int64(len("cargoship-test 2877 named by B")),
				S3Key: named})
			b.TotalFiles = int64(len(b.Files))
			require.NoError(t, b.UploadToS3(ctx, e.s3, true))
			stray := n.aRoot() + "shard-0/chunk-stray.tar.zst" // A's leftover, named by no one
			e.putObject(t, stray, "cargoship-test 2877 stray")

			out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			left := e.keys(t, n.prefix)
			assert.Contains(t, left, named, "the object B's manifest names must stay:\n%s", out)
			assert.NotContains(t, left, stray, "A's leftover that no upload names must go:\n%s", out)
			for _, k := range n.bKeys {
				assert.Contains(t, left, k, "B's objects must stay:\n%s", out)
			}
			assert.Contains(t, out, n.b, "the plan must name the upload that names the kept object:\n%s", out)
		})
	}
}

// TestDelete_LeavesTheOpenMultipartUploadsOfAnUploadStoredInsideItsRoot
// pins #2877: delete aborted every stale multipart upload under
// uploads/<A>/, an upload's stored inside it among them.
func TestDelete_LeavesTheOpenMultipartUploadsOfAnUploadStoredInsideItsRoot(t *testing.T) {
	for _, direct := range []bool{true, false} {
		t.Run(uploadMode(direct), func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, "mpu2877", direct)
			own := n.aRoot() + "shard-0/chunk-open.tar.zst"
			theirs := n.bRoot() + "shard-0/chunk-open.tar.zst"
			e.openMultipart(t, own)
			e.openMultipart(t, theirs)
			staleMultipart(t, false)

			out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			open := e.openMultipartKeys(t, n.prefix)
			assert.Contains(t, open, theirs, "the delete of A aborted a multipart upload in B's root:\n%s", out)
			assert.NotContains(t, open, own, "A's own stale multipart upload must be aborted:\n%s", out)
			assert.Contains(t, out, "Not aborted:", "the plan must say which it leaves open:\n%s", out)
			e.requireNestedIntact(t, n, out)
		})
	}
}

// TestDelete_RefusesWhenTheManifestOfAnUploadInsideItsRootCantBeRead pins
// #2877: the manifest of an upload stored inside uploads/<A>/ that can't be
// read leaves what it names under uploads/<A>/ unknown, so the delete is
// refused, and nothing is deleted. --allow-unreadable takes the delete past
// it, and still keeps what is in that upload's root.
func TestDelete_RefusesWhenTheManifestOfAnUploadInsideItsRootCantBeRead(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "refused2877", true)
	before := e.keys(t, n.prefix)
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Query().Has("list-type") || !strings.Contains(r.URL.Path, n.bRoot()+"manifest.") {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>cargoship-test 2877 denied</Message></Error>`))
		return true
	})
	staleListingTo(t, os.Getenv("AWS_ENDPOINT_URL"), nil)

	out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--dry-run")
	require.Error(t, err, "a dry run of a delete that would be refused fails:\n%s", out)
	assert.Contains(t, out, "This delete would be REFUSED", out)

	out, err = runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
	require.Error(t, err, "the delete went on past a manifest it couldn't read:\n%s", out)
	assert.Equal(t, before, e.keys(t, n.prefix), "a refused delete deletes nothing:\n%s", out)
	assert.Contains(t, err.Error(), n.bRoot(), "the refusal must name the root")
	assert.Contains(t, err.Error(), "--allow-unreadable", "the refusal must name the way past it")

	out, err = runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes", "--allow-unreadable")
	require.NoError(t, err, out)
	t.Log(out)
	left := e.keys(t, n.prefix)
	for _, k := range n.bKeys {
		assert.Contains(t, left, k, "B's objects must stay:\n%s", out)
	}
	assert.False(t, slices.ContainsFunc(left, func(k string) bool {
		return strings.HasPrefix(k, n.aRoot()) && !strings.HasPrefix(k, n.bPrefix+"/")
	}), "A's own objects must go:\n%s", out)
	assert.Contains(t, out, "Not read:", "the summary must say which manifest it couldn't read:\n%s", out)
}

// TestDelete_DirectFilesUnderADirectoryNamedUploads pins what #2877 keeps of
// a direct upload's own files in a source directory named uploads, whose
// keys are in an upload root inside the upload's own,
// <p>/uploads/<A>/files/site/uploads/<x>/. A file its manifest names there is
// deleted with it, unless an object named like an upload's manifest is in
// that root, as a web app's manifest.json is: no name tells it from another
// upload's manifest, so the files there are kept, and named, and the delete
// isn't refused over a manifest it can't read, as that object is this
// upload's file. A file there its manifest doesn't name, as of an upload with
// no manifest, is kept, as an upload stored there that hasn't saved its first
// manifest yet would be.
func TestDelete_DirectFilesUnderADirectoryNamedUploads(t *testing.T) {
	for _, orphan := range []bool{false, true} {
		t.Run(map[bool]string{false: "a complete upload", true: "an upload with no manifest"}[orphan], func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "webapp2877"
			src := writeSourceTree(t, map[string]string{
				"a.txt":                          "cargoship-test 2877 a\n",
				"site/uploads/pwa/manifest.json": `{"name": "cargoship-test 2877 web app"}`,
				"site/uploads/pwa/icon.txt":      "cargoship-test 2877 icon\n",
				"site/uploads/2024/photo.txt":    "cargoship-test 2877 photo\n",
			})
			out, err := e.upload(t, src, prefix, "--direct-upload")
			require.NoError(t, err, out)
			id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
			files := prefix + "/uploads/" + id + "/files/"
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			if orphan {
				e.orphanUpload(t, prefix, id)
				staleListing(t, nil)
			}

			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			left := e.keys(t, prefix)
			assert.NotContains(t, left, files+"a.txt", out)
			assert.Contains(t, left, files+"site/uploads/pwa/manifest.json", out)
			assert.Contains(t, left, files+"site/uploads/pwa/icon.txt", out)
			assert.Contains(t, out, "s3://"+e.bucket+"/"+files+"site/uploads/pwa/ (2 object(s))", out)
			if orphan {
				assert.Contains(t, left, files+"site/uploads/2024/photo.txt",
					"a file no manifest names in an upload root inside the upload's is kept:\n%s", out)
				assert.Contains(t, out, "s3://"+e.bucket+"/"+files+"site/uploads/2024/ (1 object(s))", out)
			} else {
				assert.NotContains(t, left, files+"site/uploads/2024/photo.txt",
					"a file the manifest names, in an upload root that holds no manifest, is the upload's:\n%s", out)
			}
		})
	}
}

// TestDelete_KeepsAFileNamedLikeAManifestThatIsNone pins the #2918 review,
// round 1, finding 1: for an upload with no manifest, a file of its own named
// manifest.json in a directory named uploads, that no reader takes for a
// manifest, refused the delete as a manifest it couldn't read, unless it
// parsed as JSON that records no upload ID. A browser extension's
// manifest.json, whose fields clash with a manifest's or that records a
// version, made delete exit 1, and only --allow-unreadable, which waives
// other guards too, got past it. A plaintext object that isn't a manifest
// refuses nothing now; the files in its root are kept, as before.
func TestDelete_KeepsAFileNamedLikeAManifestThatIsNone(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{name: "fields that clash with a manifest's",
			body: `{"manifest_version": 3, "name": "cargoship-test 2877 extension", "files": ["a.js"]}`},
		{name: "a JSON array", body: `["cargoship-test 2877"]`},
		// The #2918 review, round 2, finding 1: one that records a version no
		// release writes is taken for a newer release's manifest, which
		// refuses the delete (TestDelete_RefusesOverAManifestInsideItsRootThatItCantParse).
		{name: "JSON that records no upload ID",
			body: `{"manifest_version": 3, "name": "cargoship-test 2877 extension", "version": "1.0"}`},
		{name: "not JSON", body: "cargoship-test 2877 not JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "extension2877"
			src := writeSourceTree(t, map[string]string{
				"a.txt":                            "cargoship-test 2877 a\n",
				"ext/uploads/chrome/manifest.json": tc.body,
				"ext/uploads/chrome/icon.txt":      "cargoship-test 2877 icon\n",
			})
			out, err := e.upload(t, src, prefix, "--direct-upload")
			require.NoError(t, err, out)
			id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
			files := prefix + "/uploads/" + id + "/files/"
			url := e.orphanUpload(t, prefix, id)
			staleListing(t, nil)

			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			require.NoError(t, err, "a file named like a manifest that is none refuses nothing:\n%s", out)
			t.Log(out)
			left := e.keys(t, prefix)
			assert.NotContains(t, left, files+"a.txt", out)
			assert.Contains(t, left, files+"ext/uploads/chrome/manifest.json", out)
			assert.Contains(t, left, files+"ext/uploads/chrome/icon.txt", out)
			assert.Contains(t, out, "s3://"+e.bucket+"/"+files+"ext/uploads/chrome/ (2 object(s))", out)
		})
	}
}

// TestDelete_ListsAgainTheRootsInsideItsOwnJustBeforeDeleting pins the #2918
// review, round 1, finding 2: the re-check just before the delete judged the
// upload roots inside the upload's own from the listing made before the
// prompt, so an upload whose manifest was first stored in one meanwhile was
// never read, and its root counted as holding none: an object there that the
// upload's manifest names was deleted. Here A's manifest names an object of
// B's, and B's manifest is stored once the plan has listed A's roots, before
// the re-check. The re-check lists them again now, and keeps it.
func TestDelete_ListsAgainTheRootsInsideItsOwnJustBeforeDeleting(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "recheck2877", true)
	ctx := context.Background()
	a, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.prefix, n.a)
	require.NoError(t, err)
	b, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.bPrefix, n.b)
	require.NoError(t, err)
	target := namedDataKeys2614(b, n.bPrefix)[0]
	e.plantKey2662(t, n.prefix, a, target) // A's a.txt entry names an object of B's
	bManifest := n.bRoot() + manifest.ManifestFileNameGZ
	body := e.objectBody(t, bManifest)
	e.deleteKeys(t, bManifest)

	var listedA atomic.Bool
	store := &raceStep{match: func(r *http.Request) bool {
		q := r.URL.Query()
		if r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("prefix") == n.aRoot() {
			listedA.Store(true)
			return false
		}
		// The first multipart-upload listing once the plan has listed A's
		// roots is the re-check's.
		return listedA.Load() && r.Method == http.MethodGet && q.Has("uploads")
	}, run: func(*http.Request) {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(bManifest), Body: bytes.NewReader(body)})
		if err != nil {
			t.Errorf("store B's manifest: %v", err)
		}
	}}
	raceProxy(t, store)

	out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Log(out)
	require.True(t, store.fired.Load(), "B's manifest was stored again before the re-check")
	left := e.keys(t, n.prefix)
	assert.Contains(t, left, target, "the object of B's that A's manifest names, in B's root, which holds B's manifest "+
		"by the re-check, must stay:\n%s", out)
	assert.Contains(t, left, bManifest, out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+n.bRoot(), "the summary must name B's root:\n%s", out)
}

// nameLegacy2918 stores an object at <B's prefix>/legacy.txt, inside A's root
// and in no upload root there, as a direct upload before v0.31.0 stored its
// files, and has B's manifest name it. It returns the object's key.
func (e *uploadEmulator) nameLegacy2918(t *testing.T, n nested2877) (string, *manifest.Manifest) {
	t.Helper()
	ctx := context.Background()
	b, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.bPrefix, n.b)
	require.NoError(t, err)
	named := n.bPrefix + "/legacy.txt"
	const body = "cargoship-test 2918 named by B"
	e.putObject(t, named, body)
	b.Files = append(b.Files, manifest.FileEntry{Path: "legacy.txt", Size: int64(len(body)), S3Key: named})
	b.TotalFiles = int64(len(b.Files))
	require.NoError(t, b.UploadToS3(ctx, e.s3, true))
	return named, b
}

// keysIn2918 returns the keys of keys under root.
func keysIn2918(keys []string, root string) []string {
	return slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return !strings.HasPrefix(k, root) })
}

// TestDelete_RefusesOverAManifestInsideItsRootThatItCantParse pins the #2918
// review, round 2, finding 1: a manifest stored inside A's root that delete
// couldn't parse was taken for an object that is no manifest, as a web app's
// manifest.json is, so nothing refused, and what it names elsewhere under
// A's root was deleted: a newer release's manifest, one whose gzip is
// damaged, and a partial one. Only a parse failure of a plain manifest.json
// is no manifest now; any other refuses the delete, unless
// --allow-unreadable, which keeps the objects in that root.
func TestDelete_RefusesOverAManifestInsideItsRootThatItCantParse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(e *uploadEmulator, t *testing.T, n nested2877, b *manifest.Manifest)
	}{
		{name: "a newer format", plant: func(e *uploadEmulator, t *testing.T, n nested2877, b *manifest.Manifest) {
			b.Version = "3.0"
			body, err := b.ToJSONCompressed()
			require.NoError(t, err)
			e.putObject(t, n.bRoot()+manifest.ManifestFileNameGZ, string(body))
		}},
		{name: "a damaged gzip", plant: func(e *uploadEmulator, t *testing.T, n nested2877, _ *manifest.Manifest) {
			e.putObject(t, n.bRoot()+manifest.ManifestFileNameGZ, "cargoship-test 2918 not gzip")
		}},
		{name: "a plain manifest.json of a newer format", plant: func(e *uploadEmulator, t *testing.T, n nested2877,
			b *manifest.Manifest) {
			b.Version = "3.0"
			body, err := b.ToJSON()
			require.NoError(t, err)
			e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)
			e.putObject(t, n.bRoot()+manifest.ManifestFileName, string(body))
		}},
		{name: "a partial manifest that can't be parsed", plant: func(e *uploadEmulator, t *testing.T, n nested2877,
			_ *manifest.Manifest) {
			e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)
			e.putObject(t, n.bRoot()+manifest.PartialManifestFileNameGZ, "cargoship-test 2918 not gzip")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, "parse2918", true)
			_, b := e.nameLegacy2918(t, n)
			tc.plant(e, t, n, b)
			before := e.keys(t, n.prefix)

			out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
			require.Error(t, err, "the delete went on past a manifest inside its root that it couldn't parse:\n%s", out)
			assert.Equal(t, before, e.keys(t, n.prefix), "a refused delete deletes nothing:\n%s", out)
			assert.Contains(t, err.Error(), n.bRoot(), "the refusal must name the root")
			assert.Contains(t, err.Error(), "--allow-unreadable", "the refusal must name the way past it")

			out, err = runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes", "--allow-unreadable")
			require.NoError(t, err, out)
			t.Log(out)
			assert.Equal(t, keysIn2918(before, n.bRoot()), keysIn2918(e.keys(t, n.prefix), n.bRoot()),
				"the objects in B's root must stay:\n%s", out)
			assert.Contains(t, out, "Not read:", "the summary must say which manifest it couldn't read:\n%s", out)
		})
	}
}

// TestDelete_KeepsWhatACopiedUploadInsideItsRootNames pins the #2918 review,
// round 2, finding 2: a manifest inside A's root that records another
// upload's ID, as one copied or moved there does, was read without
// AllowRelocated, and its UploadIDMismatchError taken for no manifest, so
// what it names elsewhere under A's root was deleted. It is read re-rooted
// now, so the ID it records doesn't matter for what is kept.
func TestDelete_KeepsWhatACopiedUploadInsideItsRootNames(t *testing.T) {
	for _, direct := range []bool{true, false} {
		t.Run(uploadMode(direct), func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, "copied2918", direct)
			named, _ := e.nameLegacy2918(t, n)
			moved := n.bPrefix + "/uploads/20261227-2918c0de2918c0de/" + manifest.ManifestFileNameGZ
			e.putObject(t, moved, string(e.objectBody(t, n.bRoot()+manifest.ManifestFileNameGZ)))
			e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)

			out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			left := e.keys(t, n.prefix)
			assert.Contains(t, left, named, "the object the moved manifest names must stay:\n%s", out)
			assert.Contains(t, left, moved, out)
			assert.Contains(t, out, n.b, "the plan must name the upload that names the kept object:\n%s", out)
		})
	}
}

// TestDelete_KeepsWhatItsManifestNamesInARootInsideItsOwnThatHoldsNoManifest
// pins the #2918 review, round 2, finding 3: an object a chunked upload's
// manifest names, in an upload root inside its own that holds no manifest,
// was deleted, as one of its own direct files there is: an upload stored
// there that hasn't saved its first manifest yet lost a chunk mid-run. A
// chunked upload's keys are never in such a root, so it is kept, and named.
func TestDelete_KeepsWhatItsManifestNamesInARootInsideItsOwnThatHoldsNoManifest(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "unheld2918", false)
	ctx := context.Background()
	a, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.prefix, n.a)
	require.NoError(t, err)
	b, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.bPrefix, n.b)
	require.NoError(t, err)
	target := namedDataKeys2614(b, n.bPrefix)[0]
	rel, ok := strings.CutPrefix(target, n.prefix+"/")
	require.True(t, ok)
	require.NotEmpty(t, a.Chunks)
	a.Chunks[0].S3Key = rel // A's chunk is named at a chunk of B's
	require.Equal(t, target, manifest.NewObjectKeys(a, n.prefix).Key(rel))
	require.NoError(t, a.UploadToS3(ctx, e.s3, true))
	e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)

	out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, e.keys(t, n.prefix), target, "the chunk in B's root, which holds no manifest yet, must stay:\n%s", out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+n.bRoot(), "the summary must name B's root:\n%s", out)
}

// TestDelete_AbortsItsOwnMultipartUploadInARootInsideItsOwn pins the #2918
// review, round 2, finding 4: every stale multipart upload in an upload root
// inside A's was left open, so the interrupted run of a direct upload's own
// file in a directory named uploads was never aborted, and its parts stayed
// billed once A's manifest was gone. One at a key A's manifest names, in a
// root that holds no manifest, is aborted with A now, as the object there is
// deleted; one there it doesn't name is left open, and the summary gives the
// command that aborts it.
func TestDelete_AbortsItsOwnMultipartUploadInARootInsideItsOwn(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(map[bool]string{false: "a complete upload", true: "an interrupted upload"}[interrupted], func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "bigfile2918"
			src := writeSourceTree(t, map[string]string{
				"a.txt":                     "cargoship-test 2918 a\n",
				"site/uploads/2024/big.bin": "cargoship-test 2918 big\n",
			})
			out, err := e.upload(t, src, prefix, "--direct-upload")
			require.NoError(t, err, out)
			id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			files := prefix + "/uploads/" + id + "/files/"
			own, other := files+"site/uploads/2024/big.bin", files+"site/uploads/2024/other.bin"
			if interrupted {
				e.interruptUpload(t, prefix, id)
			}
			e.openMultipart(t, own)
			e.openMultipart(t, other)
			staleMultipart(t, false)

			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			open := e.openMultipartKeys(t, prefix)
			assert.NotContains(t, open, own, "the delete left the upload's own multipart upload open, its parts billed:\n%s", out)
			assert.Contains(t, open, other, "one at a key the manifest doesn't name may be another upload's:\n%s", out)
			assert.Contains(t, out, "stay billed", "the summary must say the parts of the one left open stay billed:\n%s", out)
			assert.Contains(t, out, "aws s3api abort-multipart-upload --bucket "+e.bucket+" --key "+other+" --upload-id ",
				"the summary must give the command that aborts it:\n%s", out)
			assert.NotContains(t, e.keys(t, prefix), own, out)
		})
	}
}

// TestDelete_AllowUnreadableGoesPastAnyManifestInsideItsRootItCantRead pins
// the #2918 review, round 3, finding 1: a failure to read a manifest stored
// inside A's root that nestedReadFailed didn't list, such as a manifest whose
// unstored_files entry names an object, was the delete's error, which
// --allow-unreadable couldn't pass, so A could never be deleted. Every
// failure but a context's end refuses as a manifest delete can't read now,
// and --allow-unreadable goes past it, keeping the objects in its root.
func TestDelete_AllowUnreadableGoesPastAnyManifestInsideItsRootItCantRead(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "unlisted2918", true)
	b, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, n.bPrefix, n.b)
	require.NoError(t, err)
	b.UnstoredFiles = append(b.UnstoredFiles, manifest.FileEntry{Path: "gone.txt", S3Key: n.bRoot() + "files/gone.txt"})
	body, err := b.ToJSONCompressed()
	require.NoError(t, err)
	e.putObject(t, n.bRoot()+manifest.ManifestFileNameGZ, string(body))
	before := e.keys(t, n.prefix)

	out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Equal(t, before, e.keys(t, n.prefix), "a refused delete deletes nothing:\n%s", out)
	assert.Contains(t, err.Error(), "--allow-unreadable", "the refusal must name the way past it")

	out, err = runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes", "--allow-unreadable")
	require.NoError(t, err, "--allow-unreadable must go past a manifest inside its root it can't read:\n%s", out)
	t.Log(out)
	assert.Equal(t, keysIn2918(before, n.bRoot()), keysIn2918(e.keys(t, n.prefix), n.bRoot()),
		"the objects in B's root must stay:\n%s", out)
	assert.Contains(t, out, "Not read:", out)
}

// TestReadNestedManifest_ReadsARootAtItsOwnLocation pins the #2918 review,
// round 3, finding 2: the manifest in a root inside the upload's own was read
// by its prefix, which a read normalizes: one under a root with a leading
// slash, or with the legacy "//uploads/", was read first where the other
// spelling puts it, so a manifest there was read in its place, and what the
// one in the root names was never read. Each root is read at its own
// location now.
func TestReadNestedManifest_ReadsARootAtItsOwnLocation(t *testing.T) {
	const a, b = "20261227-a2918a2918a2918a", "20261227-b2918b2918b2918b"
	normal := "r2918/uploads/" + a + "/inner/uploads/" + b + "/"
	for _, tc := range []struct{ name, root, prefix string }{
		{name: "a rooted root", root: "/" + normal, prefix: "/r2918/uploads/" + a + "/inner"},
		{name: "a root under the legacy //uploads/", root: "r2918/uploads/" + a + "/inner//uploads/" + b + "/",
			prefix: "r2918/uploads/" + a + "/inner/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			put := func(root, prefix, file string) {
				m := &manifest.Manifest{UploadID: b, Prefix: prefix, Bucket: e.bucket, Version: "2.0",
					Files: []manifest.FileEntry{{Path: file, Size: 1, S3Key: root + "files/" + file}}, TotalFiles: 1}
				body, err := m.ToJSONCompressed()
				require.NoError(t, err)
				e.putObject(t, root+manifest.ManifestFileNameGZ, string(body))
			}
			put(normal, "r2918/uploads/"+a+"/inner", "the-other-spelling.txt")
			put(tc.root, tc.prefix, "this-root.txt")

			m, _, err := readNestedManifest(context.Background(), e.s3, nil, e.bucket, tc.root)
			require.NoError(t, err)
			require.Len(t, m.Files, 1)
			assert.Equal(t, "this-root.txt", m.Files[0].Path, "the manifest read must be the one stored in %s", tc.root)
		})
	}
}

// TestDelete_RecordsNoneOfAnUploadStoredInsideItsRootAsItsOwn pins, for
// delete, the #2943 review, round 1, finding 4: the budget store's record of
// the deletion listed A's root before and after, and took the objects of an
// upload B stored inside it, which delete keeps, for what A left, so A's
// entry stayed open on B's bytes. They are left out of both listings now, and
// A's entry closes whole.
func TestDelete_RecordsNoneOfAnUploadStoredInsideItsRootAsItsOwn(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "d/a2.txt": strings.Repeat("d", 32<<10)})
	const prefix = "accrual2918"
	id := e.uploadedIDWith(t, src, prefix, "--project", "p", "--direct-upload")
	require.Len(t, openEntriesOf(t, id), 1)
	// B is stored by another machine, whose budget store this one's doesn't
	// share: this store has no entry of B's.
	bPrefix := prefix + "/uploads/" + id + "/inner"
	store := os.Getenv("CARGOSHIP_BUDGET_STORE")
	useBudgetStore(t)
	out, err := e.upload(t, writeSourceTree(t, map[string]string{"b.txt": strings.Repeat("b", 16<<10)}), bPrefix,
		"--direct-upload")
	require.NoError(t, err, out)
	t.Setenv("CARGOSHIP_BUDGET_STORE", store)
	bKeys := e.keys(t, bPrefix)
	require.NotEmpty(t, bKeys)
	require.Empty(t, accrualEntryOf(t, uploadIDFromKeys(t, bPrefix, bKeys)), "this store doesn't track B")

	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	t.Log(out)
	for _, k := range bKeys {
		require.Contains(t, e.keys(t, bPrefix), k, "B is kept:\n%s", out)
	}
	assert.Empty(t, openEntriesOf(t, id), "A's entry must close whole: nothing of A's is left, B's objects are B's:\n%s", out)
	for _, en := range accrualEntryOf(t, id) {
		if assert.NotEmpty(t, en.Closes, "A's %s entry", en.Class) {
			c := en.Closes[len(en.Closes)-1]
			assert.Zero(t, c.RemainingObjects, "B's objects aren't what A left:\n%s", out)
		}
	}
}

// TestDelete_RefusesOverAnUnreadableManifestItsManifestNames pins, for
// delete, the #2943 review, round 1, finding 1: a manifest stored inside A's
// root that delete couldn't read refused nothing when A's manifest named
// every object named like a manifest in its root, as it names a web app's
// manifest.json of its own. A planted or rewritten A that names B's
// manifest.json.gz so switched the refusal off, and what B's manifest, which
// S3 refused to read, names elsewhere under A's root was deleted. Only a
// plain manifest.json alone in its root that doesn't parse refuses nothing
// now, whoever names it.
func TestDelete_RefusesOverAnUnreadableManifestItsManifestNames(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "plant2918", true)
	legacy, _ := e.nameLegacy2918(t, n)
	ctx := context.Background()
	a, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.prefix, n.a)
	require.NoError(t, err)
	target := n.bRoot() + manifest.ManifestFileNameGZ
	rel, ok := strings.CutPrefix(target, n.prefix+"/")
	require.True(t, ok)
	a.Files = append(a.Files, manifest.FileEntry{Path: "planted.txt", Size: 1, S3Key: rel})
	a.TotalFiles = int64(len(a.Files))
	require.Equal(t, target, manifest.NewObjectKeys(a, n.prefix).Key(rel), "A names B's manifest")
	require.NoError(t, a.UploadToS3(ctx, e.s3, true))
	before := e.keys(t, n.prefix)
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Query().Has("list-type") || !strings.Contains(r.URL.Path, n.bRoot()+"manifest.") {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>cargoship-test 2918 denied</Message></Error>`))
		return true
	})

	out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes")
	require.Error(t, err, "a manifest A names switched off the refusal over it:\n%s", out)
	assert.Equal(t, before, e.keys(t, n.prefix), "a refused delete deletes nothing:\n%s", out)
	assert.Contains(t, e.keys(t, n.prefix), legacy, "what B's manifest names must stay:\n%s", out)
	assert.Contains(t, err.Error(), n.bRoot(), "the refusal must name the root")
	assert.Contains(t, err.Error(), "--allow-unreadable", "the refusal must name the way past it")
}
