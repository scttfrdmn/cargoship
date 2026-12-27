//go:build integration

package cmd

import (
	"context"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// nested2935 is a dataset of two versions under prefix, v1 and v2, and an
// upload B stored inside v1's root, at <prefix>/uploads/<v1>/inner (#2935).
type nested2935 struct {
	prefix  string
	v1, v2  *manifest.Manifest
	bPrefix string
	b       *manifest.Manifest
	bKeys   []string // every object of B's, its manifest among them
}

// v1Root is v1's own root.
func (n nested2935) v1Root() string { return n.prefix + "/uploads/" + n.v1.UploadID + "/" }

// bRoot is B's root, inside v1's.
func (n nested2935) bRoot() string { return n.bPrefix + "/uploads/" + n.b.UploadID + "/" }

// mode2935 is the --direct-upload flag of a direct or a chunked upload.
func mode2935(direct bool) string {
	if direct {
		return "--direct-upload"
	}
	return "--direct-upload=false"
}

// nest2935 syncs a dataset of two versions under prefix (datasetOf2662),
// then uploads B inside v1's root, direct or chunked by direct.
func (e *uploadEmulator) nest2935(t *testing.T, prefix string, direct bool) nested2935 {
	t.Helper()
	n := nested2935{prefix: prefix}
	n.v1, n.v2 = e.datasetOf2662(t, prefix)
	n.bPrefix = n.v1Root() + "inner"
	src := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 2935 b\n", "sub/b2.txt": "cargoship-test 2935 b2\n"})
	out, err := e.upload(t, src, n.bPrefix, mode2935(direct))
	require.NoError(t, err, out)
	n.bKeys = e.keys(t, n.bPrefix)
	bs := deletionTestVersions(t, e, n.bPrefix)
	require.Len(t, bs, 1)
	n.b = bs[0]
	require.Contains(t, n.bKeys, n.bRoot()+manifest.ManifestFileNameGZ, "B stores its manifest in its root")
	return n
}

// requireIntact2935 fails unless every object of B's is still stored, and B
// reads and passes verify --deep.
func (e *uploadEmulator) requireIntact2935(t *testing.T, n nested2935, out string) {
	t.Helper()
	left := e.keys(t, n.prefix)
	for _, k := range n.bKeys {
		assert.Contains(t, left, k, "the prune removed an object of B, stored inside v1's root:\n%s", out)
	}
	url := "s3://" + e.bucket + "/" + strings.TrimSuffix(n.bRoot(), "/")
	vout, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	assert.NoError(t, err, "B must still verify:\n%s\nprune:\n%s", vout, out)
}

// TestPrune_KeepsAnUploadStoredInsideAPrunedVersionsRoot pins #2935: prune
// judged none of the objects inside the roots of the versions it removes
// (prunedOutside), so a version whose manifest names a key in the root of an
// upload B stored inside its own, at <prefix>/uploads/<v1>/inner/uploads/<B>/,
// planted or altered with s3:PutObject alone, had prune delete it, B's
// manifest too, and exit 0. Such an object is kept now, and named as Not
// deleted, on stdout and in a warning on stderr, in a dry run and a prune
// alike, for a direct and a chunked B.
func TestPrune_KeepsAnUploadStoredInsideAPrunedVersionsRoot(t *testing.T) {
	for _, direct := range []bool{true, false} {
		for _, tc := range []struct {
			name   string
			target func(n nested2935) string
		}{
			{name: "its manifest", target: func(n nested2935) string { return n.bRoot() + manifest.ManifestFileNameGZ }},
			{name: "its data", target: func(n nested2935) string { return namedDataKeys2614(n.b, n.bPrefix)[0] }},
		} {
			t.Run(mode2935(direct)+"/"+tc.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				n := e.nest2935(t, "nest2935", direct)
				target := tc.target(n)
				e.plantKey2662(t, n.prefix, n.v1, target)

				for _, args := range [][]string{{"--dry-run"}, nil} {
					stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
					t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
					require.NoError(t, err, "%v: B's object is kept, and the prune goes on:\n%s\n%s", args, stdout, stderr)
					assert.Contains(t, stdout, "Not deleted", "%v", args)
					assert.Contains(t, stdout, "s3://"+e.bucket+"/"+n.bRoot()+" (1 object(s))", "%v: it names B's root", args)
					assert.Contains(t, stderr, "Warning: dataset prune:", "%v", args)
					assert.Contains(t, stderr, "s3://"+e.bucket+"/"+target, "%v: the warning names it", args)
					assert.NotContains(t, stdout, "since the plan", "%v: what the plan said isn't said again", args)
				}
				_, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, n.prefix, n.v1.UploadID)
				assert.True(t, manifest.IsNotFound(err), "v1 is pruned: %v", err)
				e.requireIntact2935(t, n, "")
			})
		}
	}
}

// TestPrune_KeepsWhatADatasetStoredInsideAPrunedVersionsRootNames pins
// #2935: a dataset D stored inside v1's root, at <prefix>/uploads/<v1>/inner,
// pruned once, keeps its first version's unchanged file in that version's
// root, which holds no manifest any more, for its compacted version to read
// (#1022). A plant of v1 that names it had prune delete it, and D's compacted
// version lost that file. What a manifest stored inside a pruned version's
// root names is kept now.
func TestPrune_KeepsWhatADatasetStoredInsideAPrunedVersionsRootNames(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "named2935"
	v1, v2 := e.datasetOf2662(t, prefix)
	dPrefix := prefix + "/uploads/" + v1.UploadID + "/inner"
	d1, d2 := e.datasetOf2662(t, dPrefix)
	out, err := e.prune2614(t, dPrefix, d2.DatasetID)
	require.NoError(t, err, out)
	e.removeBackups(t, dPrefix)
	var target string
	for _, k := range namedDataKeys2614(d1, dPrefix) {
		if path.Base(k) == "b.txt" {
			target = k
		}
	}
	require.Contains(t, e.keys(t, dPrefix), target, "D's compacted version still reads its first version's b.txt there")
	_, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, dPrefix, d1.UploadID)
	require.True(t, manifest.IsNotFound(err), "D's first version's manifest is gone: %v", err)
	e.plantKey2662(t, prefix, v1, target)

	stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.NoError(t, err)
	assert.Contains(t, e.keys(t, dPrefix), target, "the object D's compacted version names must stay")
	assert.Contains(t, stdout, d2.UploadID, "the plan names the upload whose manifest names it")
	url := "s3://" + e.bucket + "/" + dPrefix + "/uploads/" + d2.UploadID
	vout, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	assert.NoError(t, err, "D's compacted version must still verify:\n%s", vout)
}

// TestPrune_RefusesWhenTheManifestOfAnUploadInsideAPrunedVersionsRootCantBeRead
// pins #2935: the manifest of an upload stored inside a pruned version's root
// whose read S3 refuses leaves what it names there unknown, so the prune is
// refused, in a dry run too, and nothing is changed.
func TestPrune_RefusesWhenTheManifestOfAnUploadInsideAPrunedVersionsRootCantBeRead(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2935(t, "refused2935", true)
	target := namedDataKeys2614(n.b, n.bPrefix)[0]
	e.plantKey2662(t, n.prefix, n.v1, target)
	before := e.keys(t, n.prefix)
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Query().Has("list-type") || !strings.Contains(r.URL.Path, n.bRoot()+"manifest.") {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>cargoship-test 2935 denied</Message></Error>`))
		return true
	})

	for _, args := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
		t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
		require.Error(t, err, "%v: the prune went on past a manifest it couldn't read", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "refusing to prune dataset "+n.v2.DatasetID+", so nothing was changed")
		assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+n.bRoot())
		assert.ErrorContains(t, err, "issues/2935")
		assert.Equal(t, before, e.keys(t, n.prefix), "%v: a refused prune changes nothing", args)
	}
}

// TestPrune_DirectFilesUnderADirectoryNamedUploads pins what #2935 keeps of a
// pruned version's own files in a source directory named uploads, whose keys
// are in an upload root inside the version's,
// <prefix>/uploads/<v1>/files/site/uploads/<x>/. One there is deleted with
// the version, as before, unless an object named like an upload's manifest is
// in that root, as a web app's manifest.json is: no name tells it from
// another upload's manifest, so the files there are kept, and named, and the
// prune isn't refused over a manifest it can't read, as that object is the
// version's file.
func TestPrune_DirectFilesUnderADirectoryNamedUploads(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "webapp2935"
	src := writeSourceTree(t, map[string]string{
		"a.txt":                          "cargoship-test 2935 a\n",
		"site/uploads/pwa/manifest.json": `{"name": "cargoship-test 2935 web app"}`,
		"site/uploads/pwa/icon.txt":      "cargoship-test 2935 icon\n",
		"site/uploads/2024/photo.txt":    "cargoship-test 2935 photo\n",
	})
	require.NoError(t, e.sync(t, src, prefix)) // a small tree: direct
	touchFile(t, src, "site/uploads/pwa/icon.txt", "cargoship-test 2935 icon, changed\n", time.Now().Add(-time.Hour))
	touchFile(t, src, "site/uploads/2024/photo.txt", "cargoship-test 2935 photo, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := e.versions2662(t, prefix)
	require.Len(t, vs, 2)
	files := prefix + "/uploads/" + vs[0].UploadID + "/files/"
	require.Contains(t, e.keys(t, prefix), files+"site/uploads/pwa/icon.txt")

	stdout, stderr, err := e.pruneSplit(t, prefix, vs[1].DatasetID, 1)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.NoError(t, err, "a file of the version's named like a manifest refuses nothing")
	left := e.keys(t, prefix)
	assert.Contains(t, left, files+"site/uploads/pwa/manifest.json", "the kept version reads it")
	assert.Contains(t, left, files+"site/uploads/pwa/icon.txt",
		"a file in a root that holds an object named like a manifest is kept")
	assert.Contains(t, stdout, "s3://"+e.bucket+"/"+files+"site/uploads/pwa/ (1 object(s))")
	assert.NotContains(t, left, files+"site/uploads/2024/photo.txt",
		"a file the pruned version names, in an upload root that holds no manifest, is the version's")
}
