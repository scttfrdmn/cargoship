//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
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
	return e.nestFiles2935(t, prefix, direct, map[string]string{"b.txt": "cargoship-test 2935 b\n",
		"sub/b2.txt": "cargoship-test 2935 b2\n"})
}

// nestFiles2935 is nest2935 with B's tree files.
func (e *uploadEmulator) nestFiles2935(t *testing.T, prefix string, direct bool, files map[string]string) nested2935 {
	t.Helper()
	n := nested2935{prefix: prefix}
	n.v1, n.v2 = e.datasetOf2662(t, prefix)
	n.bPrefix = n.v1Root() + "inner"
	out, err := e.upload(t, writeSourceTree(t, files), n.bPrefix, mode2935(direct))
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

// refusedPrune2935 runs dataset prune of dataset ds under prefix, keeping
// the newest version, as a dry run and then a prune, and fails unless each
// is refused, exit 1, naming root and the flag that goes past it, and
// changes nothing under top. It returns the refusal.
func (e *uploadEmulator) refusedPrune2935(t *testing.T, prefix, top, ds, root string) string {
	t.Helper()
	before := e.keys(t, top)
	var refusal string
	for _, args := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, prefix, ds, 1, args...)
		t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
		require.Error(t, err, "%v: the prune must be refused", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "refusing to prune dataset "+ds+", so nothing was changed")
		assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+root, "%v: the refusal must name the nested root", args)
		assert.ErrorContains(t, err, "--"+allowNestedUploadsFlag, "%v: the refusal must name the way past it", args)
		assert.Equal(t, before, e.keys(t, top), "%v: a refused prune changes nothing", args)
		refusal = err.Error()
	}
	return refusal
}

// prunedWithFlag2935 runs the prune with --allow-nested-uploads, and fails
// unless it succeeds, names root as a nested root it went ahead in, and
// says which budget entries of an upload there stay open.
func (e *uploadEmulator) prunedWithFlag2935(t *testing.T, prefix, ds, root string) string {
	t.Helper()
	stdout, stderr, err := e.pruneSplit(t, prefix, ds, 1, "--"+allowNestedUploadsFlag)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.NoError(t, err, "with the flag the prune goes ahead")
	assert.Contains(t, stdout, "Nested uploads:", stdout)
	assert.Contains(t, stdout, "s3://"+e.bucket+"/"+root, "the summary must name the nested root")
	assert.Contains(t, stdout, "cargoship budget reconcile", "the summary must say which budget entries stay open")
	return stdout
}

// TestPrune_RefusesOverAnUploadStoredInsideAPrunedVersionsRoot pins #2935:
// prune judged none of the objects inside the roots of the versions it
// removes (prunedOutside), so a version whose manifest names a key in the
// root of an upload B stored inside its own, at
// <prefix>/uploads/<v1>/inner/uploads/<B>/, planted or altered with
// s3:PutObject alone, had prune delete it, B's manifest too, and exit 0. It
// is refused now, exit 1, in a dry run too, and nothing is changed;
// --allow-nested-uploads prunes as v0.55.0 did.
func TestPrune_RefusesOverAnUploadStoredInsideAPrunedVersionsRoot(t *testing.T) {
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

				refusal := e.refusedPrune2935(t, n.prefix, n.prefix, n.v2.DatasetID, n.bRoot())
				if tc.name == "its manifest" {
					assert.Contains(t, refusal, "s3://"+e.bucket+"/"+target+" may be dataset "+n.v2.DatasetID+"'s own file",
						refusal)
				}
				e.prunedWithFlag2935(t, n.prefix, n.v2.DatasetID, n.bRoot())
				assert.NotContains(t, e.keys(t, n.prefix), target, "the flag prunes as v0.55.0 did")
			})
		}
	}
}

// TestPrune_PrunesAVersionBesideAnUploadInsideItsRoot pins what the rule
// leaves alone: a genuine prune of v1, whose manifest names nothing in, or
// beside, the root of the upload B stored inside its own, refuses nothing,
// and B stays whole.
func TestPrune_PrunesAVersionBesideAnUploadInsideItsRoot(t *testing.T) {
	for _, direct := range []bool{true, false} {
		t.Run(mode2935(direct), func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2935(t, "beside2935", direct)
			stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1)
			t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
			require.NoError(t, err)
			assert.NotContains(t, stdout, "Nested uploads:", stdout)
			_, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, n.prefix, n.v1.UploadID)
			assert.True(t, manifest.IsNotFound(err), "v1 is pruned: %v", err)
			e.requireIntact2935(t, n, stdout)
		})
	}
}

// TestPrune_RefusesOverADirectUploadBeforeV031InsideAPrunedVersionsRoot pins
// #2935 for an upload B inside v1's root that a direct upload before v0.31.0
// stored: its file is at <B's prefix>/legacy.txt, beside B's root, not in
// it. A v1 that names it is refused, as one that names an object in B's root
// is.
func TestPrune_RefusesOverADirectUploadBeforeV031InsideAPrunedVersionsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2935(t, "legacy2935", true)
	ctx := context.Background()
	legacy := n.bPrefix + "/legacy.txt" // outside B's root, inside v1's
	const body = "cargoship-test 2935 a file before v0.31.0"
	e.putObject(t, legacy, body)
	b, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.bPrefix, n.b.UploadID)
	require.NoError(t, err)
	b.Files = append(b.Files, manifest.FileEntry{Path: "legacy.txt", Size: int64(len(body)), S3Key: legacy})
	b.TotalFiles = int64(len(b.Files))
	require.NoError(t, b.UploadToS3(ctx, e.s3, true))
	e.plantKey2662(t, n.prefix, n.v1, legacy)

	e.refusedPrune2935(t, n.prefix, n.prefix, n.v2.DatasetID, n.bRoot())
	e.prunedWithFlag2935(t, n.prefix, n.v2.DatasetID, n.bRoot())
	assert.NotContains(t, e.keys(t, n.prefix), legacy, "the flag prunes as v0.55.0 did")
}

// TestPrune_RefusesOverADatasetCompactedInsideAPrunedVersionsRoot pins
// #2935 for a dataset D stored inside v1's root, at
// <prefix>/uploads/<v1>/inner, pruned once: its first version's unchanged
// file stays in that version's root, which holds no manifest any more, for
// D's compacted version to read (#1022). A plant of v1 that names it had
// prune delete it, and D's compacted version lost that file. That root holds
// nothing that marks it now, but D's compacted version's root beside it, at
// the same prefix, does, so the prune is refused.
func TestPrune_RefusesOverADatasetCompactedInsideAPrunedVersionsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "compacted2935"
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
	e.plantKey2662(t, prefix, v1, target)

	d2Root := dPrefix + "/uploads/" + d2.UploadID + "/"
	e.refusedPrune2935(t, prefix, prefix, v2.DatasetID, d2Root)
	assert.Contains(t, e.keys(t, dPrefix), target, "the object D's compacted version names must stay")
	url := "s3://" + e.bucket + "/" + strings.TrimSuffix(d2Root, "/")
	vout, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	assert.NoError(t, err, "D's compacted version must still verify:\n%s", vout)
}

// TestPrune_SaysAFileAPrunedVersionNamesMayBeItsOwn pins the cost #2935
// accepts: a version of a tree that holds uploads/<id>/manifest.json itself,
// as a web site's may, is refused when prune would delete a file in, or
// beside, that directory, as nothing but a check tells it from a planted
// upload's. The refusal says a pruned version names that file and how to
// tell who wrote it. Its manifest.json isn't one this release reads whole,
// so, since #3166 review round 15, the flag refuses it too; round 17, rule
// K: saying this release's prune can't go past it, never to remove it by
// hand, which would lose it from the version that reads it (#3227 is a
// judgement of a dataset's own file). A directory named uploads that
// holds no manifest-named file refuses nothing.
func TestPrune_SaysAFileAPrunedVersionNamesMayBeItsOwn(t *testing.T) {
	for _, web := range []bool{true, false} {
		t.Run(map[bool]string{true: "a web site", false: "no manifest-named file"}[web], func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "web2935"
			files := map[string]string{
				"a.txt":                       "cargoship-test 2935 a\n",
				"site/uploads/pwa/icon.txt":   "cargoship-test 2935 icon\n",
				"site/uploads/2024/photo.txt": "cargoship-test 2935 photo\n",
			}
			if web {
				files["site/uploads/pwa/manifest.json"] = `{"name": "cargoship-test 2935 web app"}`
			}
			src := writeSourceTree(t, files)
			require.NoError(t, e.sync(t, src, prefix)) // a small tree: direct
			touchFile(t, src, "site/uploads/pwa/icon.txt", "cargoship-test 2935 icon, changed\n", time.Now().Add(-time.Hour))
			touchFile(t, src, "site/uploads/2024/photo.txt", "cargoship-test 2935 photo, changed\n", time.Now().Add(-time.Hour))
			require.NoError(t, e.sync(t, src, prefix))
			vs := e.versions2662(t, prefix)
			require.Len(t, vs, 2)
			root := prefix + "/uploads/" + vs[0].UploadID + "/files/site/uploads/pwa/"
			icon := root + "icon.txt"
			require.Contains(t, e.keys(t, prefix), icon)
			if !web {
				stdout, stderr, err := e.pruneSplit(t, prefix, vs[1].DatasetID, 1)
				require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
				assert.NotContains(t, e.keys(t, prefix), icon, stdout)
				return
			}

			refusal := e.refusedPrune2935(t, prefix, prefix, vs[1].DatasetID, root)
			assert.Contains(t, refusal, "s3://"+e.bucket+"/"+root+"manifest.json may be dataset "+vs[1].DatasetID+"'s own file",
				refusal)
			assert.Contains(t, refusal, "aws s3api head-object", refusal)
			before := e.keys(t, prefix)
			stdout, stderr, err := e.pruneSplit(t, prefix, vs[1].DatasetID, 1, "--"+allowNestedUploadsFlag)
			require.Error(t, err, "a web app's manifest.json is one this release doesn't read whole:\nstdout:\n%s\nstderr:\n%s",
				stdout, stderr)
			assert.Equal(t, ExitError, ExitCode(err), stderr)
			msg := err.Error()
			assert.Contains(t, msg, "s3://"+e.bucket+"/"+root+"manifest.json", msg)
			assert.Contains(t, msg, "; "+nestedNotJudgedUpgrade+nestedPruneCantPass, msg)
			floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", nestedPruneCantPass)
			noRemovalByHand3166(t, msg, stdout, stderr)
			left := e.keys(t, prefix)
			assert.Equal(t, before, left, "a refused prune deletes nothing")
			assert.Contains(t, left, root+"manifest.json", "the kept version reads it")
		})
	}
}

// TestPrune_PrunesATreeThatHoldsUploadsFilesItself pins the guard of #2964
// review, round 1, under prune: a direct version of a tree that holds
// uploads/<x>/files/ itself, as a web site's may, stores it in its own
// files/, where the dataset's versions name what is there, so prune refuses
// nothing over it and deletes the pruned version's file there.
func TestPrune_PrunesATreeThatHoldsUploadsFilesItself(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "webfiles2964"
	src := writeSourceTree(t, map[string]string{
		"a.txt":                           "cargoship-test 2964 a\n",
		"site/uploads/pwa/files/icon.txt": "cargoship-test 2964 icon\n",
		"site/uploads/pwa/files/app.js":   "cargoship-test 2964 app\n",
	})
	require.NoError(t, e.sync(t, src, prefix)) // a small tree: direct
	touchFile(t, src, "site/uploads/pwa/files/icon.txt", "cargoship-test 2964 icon, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := e.versions2662(t, prefix)
	require.Len(t, vs, 2)
	icon := prefix + "/uploads/" + vs[0].UploadID + "/files/site/uploads/pwa/files/icon.txt"
	require.Contains(t, e.keys(t, prefix), icon)
	for _, args := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, prefix, vs[1].DatasetID, 1, args...)
		require.NoError(t, err, "%v: the versions name the files under uploads/pwa/files/:\nstdout:\n%s\nstderr:\n%s", args,
			stdout, stderr)
		assert.NotContains(t, stdout+stderr, "Nested uploads:", "%v", args)
	}
	assert.NotContains(t, e.keys(t, prefix), icon, "the pruned version's file goes")
}

// TestPrune_RefusesBesideAnUploadRootUnderThePrefixCleaned pins #2935 for
// the root a direct upload before #2052 stored its files in, under its
// prefix with the // collapsed (x/y/uploads/<v1>/ for x//y), which prune
// deletes v1's files from: an upload root there that holds a manifest,
// beside a file prune deletes, refuses the prune.
func TestPrune_RefusesBesideAnUploadRootUnderThePrefixCleaned(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	const top = "cleaned2935"
	prefix := top + "//y"
	m1, ds := e.twoVersions2783(t, writeSourceTree(t, files2052), prefix, "--force-direct-upload", func(id string) {
		e.asBeforeTheFix2052(t, prefix, id)
	})
	cleaned := top + "/y/uploads/" + m1.UploadID + "/"
	require.Contains(t, e.keys(t, top), cleaned+"files/a.txt", "v1's file is under the prefix cleaned")
	root := cleaned + "files/uploads/20261227-c2935c2935c2935c2/"
	e.putObject(t, root+manifest.ManifestFileNameGZ, "cargoship-test 2935 an upload under the cleaned prefix")

	e.refusedPrune2935(t, prefix, top, ds, root)
	// #3166 review round 12: with the flag, a manifest there it can't read,
	// as this one, is refused too, as prune has no --allow-unreadable; one
	// it reads whole, the flag prunes past as v0.55.0 did. Round 15, rule J:
	// a pre-floor one is one it doesn't read whole.
	const c = "20261227-c2935c2935c2935c2"
	for _, body := range [][]byte{[]byte("cargoship-test 2935 not a manifest"), rawGz3166(t, belowRaw3166(c))} {
		e.put2141(t, root+manifest.ManifestFileNameGZ, body)
		_, _, err := e.pruneSplit(t, prefix, ds, 1, "--"+allowNestedUploadsFlag)
		require.Error(t, err, "the flag alone doesn't prune past a manifest it doesn't read whole")
		assert.Contains(t, err.Error(), "--"+allowNestedUploadsFlag+" alone doesn't delete one it can't judge")
	}
	current, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: c}).ToJSON()
	require.NoError(t, err)
	e.put2141(t, root+manifest.ManifestFileNameGZ, gzip3166(t, current))
	e.prunedWithFlag2935(t, prefix, ds, root)
	left := e.keys(t, top)
	assert.NotContains(t, left, cleaned+"files/a.txt", "the flag prunes as v0.55.0 did")
	assert.Contains(t, left, root+manifest.ManifestFileNameGZ, "what no version names stays")
}

// TestPrune_WithTheFlagSaysWhichBudgetEntriesStayOpen pins what
// --allow-nested-uploads says of the budget. The prune's record closes v1's
// entry, and the entry this budget store holds of an upload B stored inside
// v1's root, at B's location, with what was deleted of it, as v0.55.0 did
// (#2687). An entry of B's that another store holds, such as another
// machine's, stays open there, as the summary says, for budget reconcile.
func TestPrune_WithTheFlagSaysWhichBudgetEntriesStayOpen(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(map[bool]string{true: "one budget store", false: "B in another budget store"}[shared], func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			const prefix = "budget2935"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2935 a v1\n", "b.txt": "cargoship-test 2935 b v1\n"})
			require.NoError(t, e.sync(t, src, prefix, "--project", "p"))
			touchFile(t, src, "a.txt", "cargoship-test 2935 a v2, longer\n", time.Now().Add(time.Minute))
			touchFile(t, src, "b.txt", "cargoship-test 2935 b v2, longer\n", time.Now().Add(time.Minute))
			require.NoError(t, e.sync(t, src, prefix, "--project", "p"))
			vs := e.versions2662(t, prefix)
			require.Len(t, vs, 2)
			v1, v2 := vs[0], vs[1]
			bPrefix := prefix + "/uploads/" + v1.UploadID + "/inner"
			store := os.Getenv("CARGOSHIP_BUDGET_STORE")
			if !shared {
				deletionStore(t)
			}
			b := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"b.txt": strings.Repeat("b", 16<<10)}), bPrefix,
				"--project", "p", "--direct-upload")
			require.Len(t, openEntriesOf(t, b), 1)
			bStore := os.Getenv("CARGOSHIP_BUDGET_STORE")
			t.Setenv("CARGOSHIP_BUDGET_STORE", store)
			bRoot := bPrefix + "/uploads/" + b + "/"
			bManifest := bRoot + manifest.ManifestFileNameGZ
			bData := bRoot + "files/b.txt"
			require.Contains(t, e.keys(t, bPrefix), bData)
			e.plantKey2662(t, prefix, v1, bData) // v1's a.txt names B's file

			e.refusedPrune2935(t, prefix, prefix, v2.DatasetID, bRoot)
			out := e.prunedWithFlag2935(t, prefix, v2.DatasetID, bRoot)
			assert.Contains(t, out, "such as another machine's", out)
			assert.Contains(t, e.keys(t, bPrefix), bManifest, "what v1 doesn't name of B stays")
			t.Setenv("CARGOSHIP_BUDGET_STORE", bStore)
			if shared {
				assert.Empty(t, openEntriesOf(t, b), "this store's entry of B closes with what was deleted, as in "+
					"v0.55.0:\n%s", out)
			} else {
				assert.Len(t, openEntriesOf(t, b), 1, "another store's entry of B stays open, as the summary says:\n%s", out)
			}
		})
	}
}

// TestPrune_LooksAgainInsideAPrunedVersionsRootJustBeforeDeleting pins
// #2935's check just before the deletes: an upload that stores its first
// manifest, while prune compacts, in a root inside v1's that holds an object
// prune deletes refuses the prune then, and nothing is deleted. The root is
// in v1's own files/, where its tree is, so the file there v1 names marks
// nothing until then; anywhere else in v1's root it marks the root at once
// (#2964 review, round 1).
func TestPrune_LooksAgainInsideAPrunedVersionsRootJustBeforeDeleting(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "recheck2935"
	v1, v2 := e.datasetOf2662(t, prefix)
	require.True(t, v1.IsDirectUpload(), "v1 stores its tree under files/")
	root := prefix + "/uploads/" + v1.UploadID + "/files/inner/uploads/20261227-l2935l2935l2935l2/"
	target := root + "files/f.txt" // marks nothing until a manifest is stored beside it
	e.putObject(t, target, "cargoship-test 2935 a file there")
	e.plantKey2662(t, prefix, v1, target)
	late := root + manifest.ManifestFileNameGZ
	store := &raceStep{match: func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, ".pre-compact.bak")
	}, run: func(*http.Request) {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(late), Body: strings.NewReader("cargoship-test 2935 stored meanwhile")})
		if err != nil {
			t.Errorf("store the late manifest: %v", err)
		}
	}}
	raceProxy(t, store)

	stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.True(t, store.fired.Load(), "the manifest was stored while prune compacted")
	require.Error(t, err)
	assert.ErrorContains(t, err, "so nothing was deleted (the compacted versions are valid)")
	assert.ErrorContains(t, err, "found re-checking just before the deletes")
	assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+root)
	left := e.keys(t, prefix)
	assert.Contains(t, left, target, "nothing was deleted")
	assert.Contains(t, left, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ), "v1 is kept")
}

// TestPrune_PrunesAVersionWithAnUploadRootRightInItsRoot pins the #2943
// review for an upload root C right in v1's, at <v1's root>uploads/<C>/: its
// prefix is v1's root, so each object prune deletes of v1's was taken as one
// beside C's root, where a direct upload before v0.31.0 stored its files,
// and the prune was refused. Only what is in C's root touches it: v1 is
// pruned, and C's objects, which no version names, stay. A v1 that names one
// of them is refused, and only that one is counted.
func TestPrune_PrunesAVersionWithAnUploadRootRightInItsRoot(t *testing.T) {
	for _, planted := range []bool{false, true} {
		t.Run(map[bool]string{false: "v1's own beside it", true: "v1 names an object in it"}[planted], func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "right2935"
			v1, v2 := e.datasetOf2662(t, prefix)
			root := prefix + "/uploads/" + v1.UploadID + "/uploads/20261227-c2935c2935c2935c2/"
			e.putObject(t, root+manifest.ManifestFileNameGZ, "cargoship-test 2935 C's manifest")
			e.putObject(t, root+"shard-0/chunk-0.tar.zst", "cargoship-test 2935 C's chunk")
			if planted {
				e.plantKey2662(t, prefix, v1, root+manifest.ManifestFileNameGZ)
				refusal := e.refusedPrune2935(t, prefix, prefix, v2.DatasetID, root)
				assert.Contains(t, refusal, ": 1 object(s) it would delete are in, or beside, 1 upload root(s)",
					"only what v1 names in C's root counts, not v1's own beside it:\n%s", refusal)
				return
			}
			stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1)
			t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
			require.NoError(t, err, "nothing prune deletes is in C's root")
			assert.NotContains(t, stdout, "Nested uploads:", stdout)
			_, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v1.UploadID)
			assert.True(t, manifest.IsNotFound(err), "v1 is pruned: %v", err)
			left := e.keys(t, prefix)
			assert.Contains(t, left, root+manifest.ManifestFileNameGZ, "what no version names stays")
			assert.Contains(t, left, root+"shard-0/chunk-0.tar.zst", "what no version names stays")
		})
	}
}

// TestPrune_ListsNoMultipartUploadForANestedRoot pins the #2943 review:
// prune listed the multipart uploads of the pruned versions' roots to find a
// nested root, so a role without s3:ListBucketMultipartUploads had prune,
// and its dry run, refused, though prune aborts none. It lists none: a
// multipart upload alone in a root inside v1's marks no object prune
// deletes, as a part is no object, and the prune leaves it open.
func TestPrune_ListsNoMultipartUploadForANestedRoot(t *testing.T) {
	for _, args := range [][]string{{"--dry-run"}, nil} {
		t.Run(map[bool]string{true: "a dry run", false: "a prune"}[len(args) > 0], func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "mpu2935"
			v1, v2 := e.datasetOf2662(t, prefix)
			key := prefix + "/uploads/" + v1.UploadID + "/inner/uploads/20261227-c2935c2935c2935c2/shard-0/chunk-0.tar.zst"
			e.openMultipart(t, key)
			var asked atomic.Int32
			raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
				if r.Method == http.MethodGet && r.URL.Query().Has("uploads") {
					asked.Add(1)
					return true
				}
				return false
			}})

			stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1, args...)
			t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
			require.NoError(t, err, "a prune needs no s3:ListBucketMultipartUploads")
			assert.Zero(t, asked.Load(), "prune lists no multipart upload")
			assert.NotContains(t, stdout, "Nested uploads:", stdout)
			assert.Contains(t, e.openMultipartKeys(t, prefix), key, "prune aborts none")
		})
	}
}

// TestPrune_DryRunSaysWhenItCantLookInsideAPrunedVersionsRoot pins the
// #2943 review: a dry run whose listing of a pruned version's root fails
// says so and goes on, exit 0, as it says that listing's failure for what a
// balance stored there (#1981); the prune refuses, as it can't tell whether
// an upload is stored inside, and changes nothing.
func TestPrune_DryRunSaysWhenItCantLookInsideAPrunedVersionsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "unlisted2935"
	v1, v2 := e.datasetOf2662(t, prefix)
	raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: isListOf(prefix + "/uploads/" + v1.UploadID + "/")})
	before := e.keys(t, prefix)

	stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1, "--dry-run")
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.NoError(t, err, "a dry run says it, and goes on")
	assert.Contains(t, stderr, "Unable to look for an upload stored inside the roots of the versions it removes", stderr)
	assert.Contains(t, stderr, "The prune refuses unless it can, whatever its flags, --"+allowNestedUploadsFlag+" included",
		stderr) // #3166 review round 12

	stdout, stderr, err = e.pruneSplit(t, prefix, v2.DatasetID, 1)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.Error(t, err, "the prune can't tell, so it refuses")
	assert.ErrorContains(t, err, "refusing to prune dataset "+v2.DatasetID+", so nothing was changed: unable to look for "+
		"an upload stored inside the roots of the versions it removes")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is changed")
}

// moveRoot2964 moves every object under from to the same key under to, as a
// release that stored the upload there would have.
func (e *uploadEmulator) moveRoot2964(t *testing.T, top, from, to string) {
	t.Helper()
	var moved []string
	for _, k := range e.keys(t, top) {
		rest, ok := strings.CutPrefix(k, from)
		if !ok {
			continue
		}
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
			CopySource: aws.String(e.bucket + "/" + k), Key: aws.String(to + rest)})
		require.NoError(t, err)
		moved = append(moved, k)
	}
	require.NotEmpty(t, moved, "nothing under %s", from)
	e.deleteKeys(t, moved...)
}

// TestPrune_RefusesBesideAnUploadRootAtThePrefixAsTyped pins #2964 for an
// upload B inside v1's root that a direct upload before v0.52.0 stored at a
// prefix path.Join cleans: it keyed B's files with path.Join, which cleaned
// the prefix, but stored B's manifest at the prefix as given. Before v0.31.0
// that put a file at <B's prefix, cleaned>/<path>: p/legacy.txt beside
// p//uploads/<B>/ (for p// typed), and x/y/legacy.txt beside
// x//y/uploads/<B>/. From v0.31.0 to v0.51.x it put it in B's root under the
// prefix cleaned, x/y/uploads/<B>/, at <path> (to v0.43.x) and at
// files/<path> (#2052). The root B's manifest is in was matched as it is
// only, so a planted v1 that names such a file had prune delete it, exit 0.
// Each is refused now, keys and roots matched once cleaned too. Round 1: the
// root under the prefix cleaned, which holds the file under its files/, is
// marked by it too, as it isn't in v1's files/, so that refusal names both.
func TestPrune_RefusesBesideAnUploadRootAtThePrefixAsTyped(t *testing.T) {
	for _, tc := range []struct {
		name       string
		root, file string // under v1's root
		roots      int    // how many roots the refusal names
	}{
		{name: "p// before v0.31.0", root: "inner//uploads/", file: "inner/legacy.txt", roots: 1},
		{name: "x//y before v0.31.0", root: "x//y/uploads/", file: "x/y/legacy.txt", roots: 1},
		{name: "x//y from v0.31.0 to v0.43.x", root: "x//y/uploads/", file: "x/y/uploads/<B>/legacy.txt", roots: 1},
		{name: "x//y from v0.44.0 to v0.51.x", root: "x//y/uploads/", file: "x/y/uploads/<B>/files/legacy.txt", roots: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2935(t, "typed2964", true)
			root := n.v1Root() + tc.root + n.b.UploadID + "/"
			e.moveRoot2964(t, n.prefix, n.bRoot(), root)
			file := n.v1Root() + strings.ReplaceAll(tc.file, "<B>", n.b.UploadID)
			e.putObject(t, file, "cargoship-test 2964 B's file, keyed with the prefix cleaned")
			e.plantKey2662(t, n.prefix, n.v1, file)

			refusal := e.refusedPrune2935(t, n.prefix, n.prefix, n.v2.DatasetID, root)
			assert.Contains(t, refusal, fmt.Sprintf(": 1 object(s) it would delete are in, or beside, %d upload root(s)",
				tc.roots), refusal)
			assert.Contains(t, e.keys(t, n.prefix), file, "a refused prune keeps B's file")
			e.prunedWithFlag2935(t, n.prefix, n.v2.DatasetID, root)
			assert.NotContains(t, e.keys(t, n.prefix), file, "the flag prunes as v0.55.0 did")
		})
	}
}

// TestPrune_RefusesOverADirectUploadThatSavedNoManifestYetInsideAPrunedVersionsRoot
// pins #2964 under prune: a direct upload B inside v1's root that saved no
// manifest yet holds only its files, and a planted v1 that names one of them
// had prune delete it, exit 0, as nothing marked B's root. A file there marks
// it now, so the prune is refused; the flag prunes as v0.55.0 did. Round 1:
// B's root isn't in v1's files/, where a tree of v1's own may hold
// uploads/<x>/files/, so a file there marks it though v1 names it: B's only
// file, and each of two, as well as one of two.
func TestPrune_RefusesOverADirectUploadThatSavedNoManifestYetInsideAPrunedVersionsRoot(t *testing.T) {
	one := map[string]string{"b.txt": "cargoship-test 2964 b\n"}
	two := map[string]string{"b.txt": "cargoship-test 2964 b\n", "sub/b2.txt": "cargoship-test 2964 b2\n"}
	for _, tc := range []struct {
		name  string
		srcB  map[string]string // B's tree
		named int               // how many of B's files the planted v1 names
	}{
		{name: "v1 names one of B's two files", srcB: two, named: 1},
		{name: "v1 names B's only file", srcB: one, named: 1},
		{name: "v1 names both of B's files", srcB: two, named: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nestFiles2935(t, "unsaved2964", true, tc.srcB)
			e.removeManifest(t, n.bPrefix, n.b.UploadID)
			var files []string
			for _, k := range e.keys(t, n.prefix) {
				if strings.HasPrefix(k, n.bRoot()) {
					require.True(t, strings.HasPrefix(k, n.bRoot()+"files/"), "B holds only its files: %s", k)
					files = append(files, k)
				}
			}
			require.Len(t, files, len(tc.srcB))
			e.plantKeys2964(t, n.prefix, n.v1, files[:tc.named])

			refusal := e.refusedPrune2935(t, n.prefix, n.prefix, n.v2.DatasetID, n.bRoot())
			assert.Contains(t, refusal, n.bRoot(), refusal)
			// #2982: with the checks for B's root, which list can't read.
			assert.Contains(t, refusal, "\n  aws s3 ls --recursive "+shellarg.Quote("s3://"+e.bucket+"/"+n.bRoot())+
				"\n  aws s3api list-multipart-uploads --bucket "+shellarg.Quote(e.bucket)+" --prefix "+shellarg.Quote(n.bRoot()),
				refusal)
			assert.Contains(t, refusal, "a root it can't read may still hold an upload", refusal)
			assert.Subset(t, e.keys(t, n.prefix), files, "a refused prune keeps B's files")
			e.prunedWithFlag2935(t, n.prefix, n.v2.DatasetID, n.bRoot())
			// The flag prunes as v0.55.0 did: what the planted v1 names goes,
			// unless a kept version, compacted, names it.
			kept := map[string]bool{}
			for _, m := range deletionTestVersions(t, e, n.prefix) {
				for _, k := range namedDataKeys2614(m, n.prefix) {
					kept[k] = true
				}
			}
			left, gone := e.keys(t, n.prefix), 0
			for _, k := range files[:tc.named] {
				if !kept[k] {
					assert.NotContains(t, left, k, "the flag prunes as v0.55.0 did")
					gone++
				}
			}
			assert.Positive(t, gone, "the flag deletes what only the planted v1 names")
		})
	}
}

// plantKeys2964 stores m's manifest again under prefix with one of its file
// entries naming each object at keys instead, as plantKey2662 does with one,
// as anyone who may PutObject under the prefix can.
func (e *uploadEmulator) plantKeys2964(t *testing.T, prefix string, m *manifest.Manifest, keys []string) {
	t.Helper()
	planted := *m
	planted.Files = slices.Clone(m.Files)
	require.GreaterOrEqual(t, len(planted.Files), len(keys), "%s records a file entry for each key", m.UploadID)
	for i, key := range keys {
		rel, ok := strings.CutPrefix(key, prefix+"/")
		require.True(t, ok, "%s is under %s", key, prefix)
		planted.Files[i].S3Key = rel
		require.Equal(t, key, manifest.NewObjectKeys(&planted, prefix).Key(rel), "the entry names %s", key)
	}
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}
