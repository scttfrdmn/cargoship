//go:build integration

package cmd

import (
	"context"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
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
	denyManifest2935(t, n.bRoot())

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

// nameLegacy2935 stores an object at <B's prefix>/uploads/2024/photo.txt, in
// an upload root inside v1's that holds no manifest, as a direct upload
// before v0.31.0 stored B's file uploads/2024/photo.txt, has B's manifest
// name it, and has v1, a direct version, name it too. It returns its key.
func (e *uploadEmulator) nameLegacy2935(t *testing.T, n nested2935) string {
	t.Helper()
	ctx := context.Background()
	named := n.bPrefix + "/uploads/2024/photo.txt"
	const body = "cargoship-test 2935 named by B"
	e.putObject(t, named, body)
	b, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.bPrefix, n.b.UploadID)
	require.NoError(t, err)
	b.Files = append(b.Files, manifest.FileEntry{Path: "uploads/2024/photo.txt", Size: int64(len(body)), S3Key: named})
	b.TotalFiles = int64(len(b.Files))
	require.NoError(t, b.UploadToS3(ctx, e.s3, true))
	e.plantKey2662(t, n.prefix, n.v1, named)
	return named
}

// TestPrune_RefusesOverAManifestInsideAPrunedVersionsRootThatItCantParse
// pins, for prune, the #2918 review, round 2, finding 1: a manifest stored
// inside a pruned version's root that prune couldn't parse was taken for an
// object that is no manifest, so nothing refused, and what it names in an
// upload root there that holds none, which a direct version names too, was
// deleted: a newer release's manifest, one whose gzip is damaged, and a
// partial one. Only a parse failure of a plain manifest.json is no manifest
// now; any other refuses the prune.
func TestPrune_RefusesOverAManifestInsideAPrunedVersionsRootThatItCantParse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(e *uploadEmulator, t *testing.T, n nested2935, b *manifest.Manifest)
	}{
		{name: "a newer format", plant: func(e *uploadEmulator, t *testing.T, n nested2935, b *manifest.Manifest) {
			b.Version = "3.0"
			body, err := b.ToJSONCompressed()
			require.NoError(t, err)
			e.putObject(t, n.bRoot()+manifest.ManifestFileNameGZ, string(body))
		}},
		{name: "a damaged gzip", plant: func(e *uploadEmulator, t *testing.T, n nested2935, _ *manifest.Manifest) {
			e.putObject(t, n.bRoot()+manifest.ManifestFileNameGZ, "cargoship-test 2935 not gzip")
		}},
		{name: "a plain manifest.json of a newer format", plant: func(e *uploadEmulator, t *testing.T, n nested2935,
			b *manifest.Manifest) {
			b.Version = "3.0"
			body, err := b.ToJSON()
			require.NoError(t, err)
			e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)
			e.putObject(t, n.bRoot()+manifest.ManifestFileName, string(body))
		}},
		{name: "a partial manifest that can't be parsed", plant: func(e *uploadEmulator, t *testing.T, n nested2935,
			_ *manifest.Manifest) {
			e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)
			e.putObject(t, n.bRoot()+manifest.PartialManifestFileNameGZ, "cargoship-test 2935 not gzip")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2935(t, "parse2935", true)
			e.nameLegacy2935(t, n)
			b, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, n.bPrefix, n.b.UploadID)
			require.NoError(t, err)
			tc.plant(e, t, n, b)
			before := e.keys(t, n.prefix)

			for _, args := range [][]string{{"--dry-run"}, nil} {
				stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
				t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
				require.Error(t, err, "%v: the prune went on past a manifest it couldn't parse", args)
				assert.ErrorContains(t, err, "refusing to prune dataset "+n.v2.DatasetID+", so nothing was changed")
				assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+n.bRoot())
				assert.Equal(t, before, e.keys(t, n.prefix), "%v: a refused prune changes nothing", args)
			}
		})
	}
}

// TestPrune_KeepsWhatACopiedUploadInsideAPrunedVersionsRootNames pins, for
// prune, the #2918 review, round 2, finding 2: a manifest inside a pruned
// version's root that records another upload's ID, as one copied or moved
// there does, was read without AllowRelocated, and its UploadIDMismatchError
// taken for no manifest, so what it names was deleted. It is read re-rooted
// now.
func TestPrune_KeepsWhatACopiedUploadInsideAPrunedVersionsRootNames(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2935(t, "copied2935", true)
	named := e.nameLegacy2935(t, n)
	const copyID = "20261227-2935c0de2935c0de"
	moved := n.bPrefix + "/uploads/" + copyID + "/" + manifest.ManifestFileNameGZ
	e.putObject(t, moved, string(e.objectBody(t, n.bRoot()+manifest.ManifestFileNameGZ)))
	e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)

	stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.NoError(t, err)
	left := e.keys(t, n.prefix)
	assert.Contains(t, left, named, "the object the moved manifest names must stay")
	assert.Contains(t, left, moved)
	assert.Contains(t, stdout, "("+copyID+")", "the plan names the upload, as stored, whose manifest names it")
}

// TestPrune_KeepsWhatAChunkedVersionNamesInARootInsideItsOwnThatHoldsNoManifest
// pins, for prune, the #2918 review, round 2, finding 3: a key a pruned
// version names, in an upload root inside its own that holds no manifest, was
// deleted, as a direct version's own file there is: an upload stored there
// that hasn't saved its first manifest yet lost a chunk. A chunked version's
// chunks are never there, so a key only such a version names there is kept.
func TestPrune_KeepsWhatAChunkedVersionNamesInARootInsideItsOwnThatHoldsNoManifest(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "unheld2935"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2935 a\n", "b.txt": "cargoship-test 2935 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	touchFile(t, src, "a.txt", "cargoship-test 2935 a, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := e.versions2662(t, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]
	require.Positive(t, v1.TotalChunks, "v1 packs into chunks")
	bPrefix := prefix + "/uploads/" + v1.UploadID + "/inner"
	out, err := e.upload(t, writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 2935 B\n"}), bPrefix,
		"--direct-upload=false")
	require.NoError(t, err, out)
	bs := deletionTestVersions(t, e, bPrefix)
	require.Len(t, bs, 1)
	target := namedDataKeys2614(bs[0], bPrefix)[0]
	e.deleteKeys(t, bPrefix+"/uploads/"+bs[0].UploadID+"/"+manifest.ManifestFileNameGZ) // B hasn't saved it yet
	rel, ok := strings.CutPrefix(target, prefix+"/")
	require.True(t, ok)
	planted := *v1
	planted.Chunks = append(slices.Clone(v1.Chunks), manifest.ChunkEntry{ID: len(v1.Chunks), S3Key: rel})
	planted.TotalChunks = len(planted.Chunks)
	require.Equal(t, target, manifest.NewObjectKeys(&planted, prefix).Key(rel))
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	e.putObject(t, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ), string(body))

	stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.NoError(t, err)
	assert.Contains(t, e.keys(t, prefix), target, "the chunk in B's root, which holds no manifest yet, must stay")
	assert.Contains(t, stdout, "s3://"+e.bucket+"/"+bPrefix+"/uploads/"+bs[0].UploadID+"/", "the plan names B's root")
}

// denyManifest2935 has S3 refuse every GET of an object named like a
// manifest in root, for the rest of the test.
func denyManifest2935(t *testing.T, root string) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Query().Has("list-type") || !strings.Contains(r.URL.Path, root+"manifest.") {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>cargoship-test 2935 denied</Message></Error>`))
		return true
	})
}

// plantKeys2935 stores over v1's manifest one that names each of keys, one
// in each of v1's files' entries, as plantKey2662 names one.
func (e *uploadEmulator) plantKeys2935(t *testing.T, n nested2935, keys ...string) {
	t.Helper()
	planted := *n.v1
	planted.Files = slices.Clone(n.v1.Files)
	require.GreaterOrEqual(t, len(planted.Files), len(keys), "v1 has a file for each key")
	for i, key := range keys {
		rel, ok := strings.CutPrefix(key, n.prefix+"/")
		require.True(t, ok, "%s is under %s", key, n.prefix)
		planted.Files[i].S3Key = rel
		require.Equal(t, key, manifest.NewObjectKeys(&planted, n.prefix).Key(rel), "the entry names %s", key)
	}
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	e.putObject(t, manifest.UploadKey(n.prefix, n.v1.UploadID, manifest.ManifestFileNameGZ), string(body))
}

// TestPrune_RefusesOverAnUnreadableManifestAPrunedVersionNames pins the #2943
// review, round 1, finding 1: a manifest inside a pruned version's root that
// prune couldn't read refused nothing when the pruned versions' manifests
// named every object named like a manifest in its root, as they name a web
// app's manifest.json of their own. A plant of v1 that names B's
// manifest.json.gz so switched the refusal off, and what B's manifest, which
// S3 refused to read, names elsewhere in v1's root was deleted. Only a plain
// manifest.json alone in its root that doesn't parse refuses nothing now,
// whoever names it.
func TestPrune_RefusesOverAnUnreadableManifestAPrunedVersionNames(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2935(t, "plant2935", true)
	named := e.nameLegacy2935(t, n)
	e.plantKeys2935(t, n, named, n.bRoot()+manifest.ManifestFileNameGZ)
	before := e.keys(t, n.prefix)
	denyManifest2935(t, n.bRoot())

	for _, args := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
		t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
		require.Error(t, err, "%v: a plant naming B's manifest switched off the refusal over it", args)
		assert.ErrorContains(t, err, "refusing to prune dataset "+n.v2.DatasetID+", so nothing was changed")
		assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+n.bRoot())
		assert.Equal(t, before, e.keys(t, n.prefix), "%v: a refused prune changes nothing", args)
	}
}

// TestReadPrunedNestedManifest_ReadsARootAtItsOwnLocation pins, for prune,
// the #2918 review, round 3, finding 2, and the #2943 review, round 1,
// finding 2: the manifest in a root inside a pruned version's own was read by
// its prefix, which a read normalizes, so one under a root with a leading
// slash, or with the legacy "//uploads/", was read first where the other
// spelling puts it; and a partial manifest's read wasn't checked to be inside
// the pruned versions' roots at all. Each root is read at its own location
// now, final or partial.
func TestReadPrunedNestedManifest_ReadsARootAtItsOwnLocation(t *testing.T) {
	const a, b = "20261227-a2935a2935a2935a", "20261227-b2935b2935b2935b"
	normal := "r2935/uploads/" + a + "/inner/uploads/" + b + "/"
	for _, partial := range []bool{false, true} {
		for _, tc := range []struct{ name, root, prefix string }{
			{name: "a rooted root", root: "/" + normal, prefix: "/r2935/uploads/" + a + "/inner"},
			{name: "a root under the legacy //uploads/", root: "r2935/uploads/" + a + "/inner//uploads/" + b + "/",
				prefix: "r2935/uploads/" + a + "/inner/"},
		} {
			name := tc.name
			if partial {
				name += ", partial"
			}
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				put := func(root, prefix, file string) {
					m := &manifest.Manifest{UploadID: b, Prefix: prefix, Bucket: e.bucket, Version: "2.0",
						Files: []manifest.FileEntry{{Path: file, Size: 1, S3Key: root + "files/" + file}}, TotalFiles: 1}
					body, err := m.ToJSONCompressed()
					require.NoError(t, err)
					object := manifest.ManifestFileNameGZ
					if partial {
						object = manifest.PartialManifestFileNameGZ
					}
					e.putObject(t, root+object, string(body))
				}
				put(normal, "r2935/uploads/"+a+"/inner", "the-other-spelling.txt")
				put(tc.root, tc.prefix, "this-root.txt")

				m, _, err := readPrunedNestedManifest(context.Background(), e.s3, nil, e.bucket, tc.root)
				require.NoError(t, err)
				require.Len(t, m.Files, 1)
				assert.Equal(t, "this-root.txt", m.Files[0].Path, "the manifest read must be the one stored in %s", tc.root)
			})
		}
	}
}

// TestPrune_RecordsNoneOfAnUploadStoredInsideAPrunedVersionsRootAsItsOwn
// pins the #2943 review, round 1, finding 4: the budget store's record of the
// prune listed v1's root before and after the deletion, and took the objects
// of an upload B stored inside it, which prune keeps, for what v1 left, so
// v1's entry stayed open on B's bytes. They are left out of both listings
// now, and v1's entry closes whole.
func TestPrune_RecordsNoneOfAnUploadStoredInsideAPrunedVersionsRootAsItsOwn(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	const prefix = "accrual2935"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2935 a v1\n", "b.txt": "cargoship-test 2935 b v1\n"})
	require.NoError(t, e.sync(t, src, prefix, "--project", "p"))
	touchFile(t, src, "a.txt", "cargoship-test 2935 a v2, longer\n", time.Now().Add(time.Minute))
	touchFile(t, src, "b.txt", "cargoship-test 2935 b v2, longer\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix, "--project", "p"))
	vs := e.versions2662(t, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]
	require.True(t, v1.IsDirectUpload())
	// B is stored by another machine, whose budget store this one's doesn't
	// share: this store has no entry of B's.
	bPrefix := prefix + "/uploads/" + v1.UploadID + "/inner"
	store := os.Getenv("CARGOSHIP_BUDGET_STORE")
	useBudgetStore(t)
	out, err := e.upload(t, writeSourceTree(t, map[string]string{"b.txt": strings.Repeat("b", 16<<10)}), bPrefix,
		"--direct-upload")
	require.NoError(t, err, out)
	t.Setenv("CARGOSHIP_BUDGET_STORE", store)
	bKeys := e.keys(t, bPrefix)
	require.NotEmpty(t, bKeys)

	stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.NoError(t, err)
	for _, k := range bKeys {
		require.Contains(t, e.keys(t, bPrefix), k, "B is kept")
	}
	assert.Empty(t, openEntriesOf(t, v1.UploadID), "v1's entry must close whole: nothing of v1's is left, B's objects are B's")
	closes := closesOf(t, v1.UploadID)[cargoconfig.StorageClassStandard]
	if assert.NotEmpty(t, closes, "v1's entry is closed") {
		c := closes[len(closes)-1]
		assert.Zero(t, c.RemainingObjects, "B's objects aren't what v1 left")
		assert.True(t, c.Whole)
	}
}
