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

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// nested2877 is an upload A under prefix and an upload B stored inside A's
// root, at <prefix>/uploads/<A>/inner (#2877).
type nested2877 struct {
	prefix, a  string
	bPrefix, b string
}

// aRoot is A's own root.
func (n nested2877) aRoot() string { return n.prefix + "/uploads/" + n.a + "/" }

// bRoot is B's root, inside A's.
func (n nested2877) bRoot() string { return n.bPrefix + "/uploads/" + n.b + "/" }

// url is A's URL, as upload prints it.
func (n nested2877) url(bucket string) string {
	return "s3://" + bucket + "/" + n.prefix + "/uploads/" + n.a
}

// mode2877 is the --direct-upload flag of a direct or a chunked upload.
func mode2877(direct bool) string {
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
	out, err := e.upload(t, srcA, prefix, mode2877(direct))
	require.NoError(t, err, out)
	n := nested2877{prefix: prefix, a: uploadIDFromKeys(t, prefix, e.keys(t, prefix))}
	n.bPrefix = n.aRoot() + "inner"
	srcB := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 2877 b\n", "sub/b2.txt": "cargoship-test 2877 b2\n"})
	out, err = e.upload(t, srcB, n.bPrefix, mode2877(direct))
	require.NoError(t, err, out)
	n.b = uploadIDFromKeys(t, n.bPrefix, e.keys(t, n.bPrefix))
	require.Contains(t, e.keys(t, n.bPrefix), n.bRoot()+manifest.ManifestFileNameGZ, "B stores its manifest in its root")
	return n
}

// keysUnder2877 returns the keys of keys under root.
func keysUnder2877(keys []string, root string) []string {
	return slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return !strings.HasPrefix(k, root) })
}

// refusedOver2877 runs delete of url with args, as a dry run and then with
// --yes, and fails unless each is refused, exit 1, naming root and the flag
// that goes past it, and deletes nothing under top. It returns the refusal.
func (e *uploadEmulator) refusedOver2877(t *testing.T, url, top, root string, args ...string) string {
	t.Helper()
	before := e.keys(t, top)
	out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--dry-run"}, args...)...)
	require.Error(t, err, "the dry run must exit 1 as the delete would:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), out)
	assert.Contains(t, out, "This delete would be REFUSED", out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+root, "the dry run must name the nested root:\n%s", out)
	assert.Contains(t, out, "--"+allowNestedUploadsFlag, out)
	assert.Equal(t, before, e.keys(t, top), "a dry run deletes nothing:\n%s", out)

	out, err = runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--yes"}, args...)...)
	require.Error(t, err, "the delete must be refused:\n%s", out)
	t.Log(out, err)
	assert.Equal(t, ExitError, ExitCode(err), out)
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+root, "the refusal must name the nested root")
	assert.Contains(t, err.Error(), "--"+allowNestedUploadsFlag, "the refusal must name the way past it")
	assert.Contains(t, err.Error(), "so nothing was deleted", err.Error())
	assert.Equal(t, before, e.keys(t, top), "a refused delete deletes nothing:\n%s", out)
	return err.Error()
}

// deletedWithFlag2877 runs delete of url with --allow-nested-uploads and
// args, and fails unless it succeeds, names root as a nested root it went
// ahead in, and says the budget entry of an upload there stays open.
func deletedWithFlag2877(t *testing.T, url, bucket, root string, args ...string) string {
	t.Helper()
	out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--yes", "--" + allowNestedUploadsFlag},
		args...)...)
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "Nested uploads:", out)
	assert.Contains(t, out, "s3://"+bucket+"/"+root, "the summary must name the nested root:\n%s", out)
	assert.Contains(t, out, "cargoship budget reconcile", "the summary must say the inner upload's budget entry stays open:\n%s", out)
	return out
}

// TestDelete_RefusesOverAnUploadStoredInsideItsRoot pins #2877: delete of
// upload A swept, as objects its manifest doesn't name (#1432), every object
// under its uploads/<A>/, and an upload B stored inside it, at
// <prefix>/uploads/<A>/inner/uploads/<B>/, went whole, its manifest too,
// with exit 0. The same sweep takes everything under uploads/<A>/ of an
// interrupted upload, of one whose partial manifest can't be read
// (--allow-unreadable, which goes past this refusal no more than before),
// and of one with no manifest. Each is refused now, exit 1, in a dry run
// too, and deletes nothing; --allow-nested-uploads deletes as v0.55.0 did.
func TestDelete_RefusesOverAnUploadStoredInsideItsRoot(t *testing.T) {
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
			t.Run(mode2877(direct)+"/"+tc.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				n := e.nest2877(t, "nest2877", direct)
				tc.shape(e, t, n)
				staleListing(t, nil)

				e.refusedOver2877(t, n.url(e.bucket), n.prefix, n.bRoot(), tc.args...)
				deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot(), tc.args...)
				assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()),
					"with the flag it deletes everything under A's root, as v0.55.0 did")
			})
		}
	}
}

// TestDelete_RefusesOverWhatAnUploadWritesInARootInsideItsOwn pins #2877
// for each thing CargoShip writes in an upload's root, alone in a root
// inside A's: a manifest backup (as prune leaves beside a compaction), a
// partial manifest, the chunks of a run that hasn't saved its first
// manifest, and a stale multipart upload, which delete would abort. Each
// refuses the delete. #2964: so does a file under files/ there that A's
// manifest doesn't name, a direct upload's that saved no manifest yet. An
// object of another name there marks no upload root, and refuses nothing.
func TestDelete_RefusesOverWhatAnUploadWritesInARootInsideItsOwn(t *testing.T) {
	const c = "20261227-c2877c2877c2877c2"
	for _, tc := range []struct {
		name    string
		key     string // under <A's root>inner/uploads/<c>/
		mpu     bool
		refused bool
	}{
		{name: "a manifest backup", key: manifest.ManifestFileNameGZ + ".pre-compact.bak", refused: true},
		{name: "a plain manifest backup", key: manifest.ManifestFileName + ".bak", refused: true},
		{name: "a partial manifest", key: manifest.PartialManifestFileNameGZ, refused: true},
		{name: "a running upload's chunk", key: "shard-0/chunk-0.tar.zst", refused: true},
		{name: "a stale multipart upload", key: "shard-0/chunk-1.tar.zst", mpu: true, refused: true},
		{name: "a direct upload's file, which A's manifest doesn't name", key: "files/notes.txt", refused: true},
		{name: "an object of another name", key: "notes.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "marks2877"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2877 a\n"})
			out, err := e.upload(t, src, prefix, "--direct-upload=false")
			require.NoError(t, err, out)
			a := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
			aRoot := prefix + "/uploads/" + a + "/"
			root := aRoot + "inner/uploads/" + c + "/"
			if tc.mpu {
				e.openMultipart(t, root+tc.key)
				staleMultipart(t, false)
			} else {
				e.putObject(t, root+tc.key, "cargoship-test 2877 "+tc.name)
			}
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + a

			if !tc.refused {
				out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
				require.NoError(t, err, "%s marks no upload root:\n%s", tc.name, out)
				assert.NotContains(t, out, "Nested uploads:", out)
				assert.Empty(t, keysUnder2877(e.keys(t, prefix), aRoot), out)
				return
			}
			refusal := e.refusedOver2877(t, url, prefix, root)
			if tc.mpu {
				assert.Contains(t, e.openMultipartKeys(t, prefix), root+tc.key, "a refused delete aborts nothing")
				// #2982 review, round 1: aws s3 ls shows none of what this root
				// holds, so its checks list the multipart uploads there.
				assert.Contains(t, refusal, "\n  aws s3api list-multipart-uploads --bucket "+shellarg.Quote(e.bucket)+
					" --prefix "+shellarg.Quote(root), refusal)
				assert.Contains(t, refusal, "but no multipart upload that hasn't completed", refusal)
			}
			var also []string
			if strings.HasPrefix(tc.key, "manifest.") {
				// #3166 review round 12: a partial manifest there it can't
				// read needs --allow-unreadable as well. Round 14, rule I:
				// so does any object there named as a manifest is that it
				// doesn't read whole, a backup's included.
				e.unjudgedNested3166(t, url, prefix, root+tc.key)
				also = append(also, "--allow-unreadable")
			}
			deletedWithFlag2877(t, url, e.bucket, root, also...)
			assert.Empty(t, keysUnder2877(e.keys(t, prefix), aRoot))
			assert.Empty(t, e.openMultipartKeys(t, prefix), "with the flag the stale multipart upload is aborted")
		})
	}
}

// TestDelete_RefusesOverADirectUploadBeforeV031InsideItsRoot pins #2877 for
// an upload B inside A's root that a direct upload before v0.31.0 stored:
// its files are at <B's prefix>/<path>, beside B's root, not in it, and are
// refused over, as B's root is. The flag deletes them too.
func TestDelete_RefusesOverADirectUploadBeforeV031InsideItsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "legacy2877", true)
	ctx := context.Background()
	b, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, n.bPrefix, n.b)
	require.NoError(t, err)
	legacy := n.bPrefix + "/legacy.txt" // outside B's root, inside A's
	const body = "cargoship-test 2877 a file before v0.31.0"
	e.putObject(t, legacy, body)
	b.Files = append(b.Files, manifest.FileEntry{Path: "legacy.txt", Size: int64(len(body)), S3Key: legacy})
	b.TotalFiles = int64(len(b.Files))
	require.NoError(t, b.UploadToS3(ctx, e.s3, true))

	e.refusedOver2877(t, n.url(e.bucket), n.prefix, n.bRoot())
	deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot())
	assert.NotContains(t, e.keys(t, n.prefix), legacy, "the flag deletes as v0.55.0 did")
}

// TestDelete_LeavesAnUploadRootInsideItsRootUnderTheCleanedPrefix pins
// #2877 for the root a direct upload before #2052 stored its files in, under
// its prefix with the // collapsed (x/y/uploads/<A>/ for x//y). There delete
// takes only what it can't be another upload's, and an object in an upload
// root below A's there is kept, as it was (#2125 review B1', Kept), so
// nothing it deletes or aborts is in one, and the rule refuses nothing:
// neither a file of A's own there, nor an upload stored there. The #2877
// review: nor one stored right in it, at x/y/uploads/<A>/uploads/<C>/, whose
// prefix is that root, which A's own files there are beside, and which
// refused the delete over them.
func TestDelete_LeavesAnUploadRootInsideItsRootUnderTheCleanedPrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		nested string // under A's root there
		own    bool   // a file of A's own tree, not another upload's
	}{
		{name: "a file of its own there", nested: "files/site/uploads/pwa/manifest.json", own: true},
		{name: "an upload stored there", nested: "inner/uploads/20261227-c2877c2877c2877c2/" + manifest.ManifestFileNameGZ},
		{name: "an upload stored right in it", nested: "uploads/20261227-c2877c2877c2877c2/" + manifest.ManifestFileNameGZ},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const top = "cleaned2877"
			prefix := top + "//y"
			files := map[string]string{"a.txt": "cargoship-test 2877 a\n", "d/b.txt": "cargoship-test 2877 b\n"}
			if tc.own {
				files["site/uploads/pwa/manifest.json"] = `{"name": "cargoship-test 2877 web app"}`
			}
			id := e.uploadedIDWith(t, writeSourceTree(t, files), prefix, "--force-direct-upload")
			e.asBeforeTheFix2052(t, prefix, id)
			cleaned := top + "/y/uploads/" + id + "/"
			nested := cleaned + tc.nested
			if !tc.own {
				e.putObject(t, nested, "cargoship-test 2877 an upload under the cleaned prefix")
			}
			require.Contains(t, e.keys(t, top), nested)

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
			require.NoError(t, err, "what the delete leaves refuses nothing:\n%s", out)
			t.Log(out)
			assert.Contains(t, e.keys(t, top), nested, "an object in an upload root below A's there is kept:\n%s", out)
			assert.NotContains(t, e.keys(t, top), cleaned+"files/a.txt", out)
			assert.NotContains(t, out, "Nested uploads:", out)
		})
	}
}

// TestDelete_RefusesOverAnUploadStoredAtASlashedPrefixInsideItsRoot pins
// the #2877 review for an upload B inside A's root that a release before
// #1012 stored, which joined the prefix as typed: for
// <A's root>inner/ it stored B at <A's root>inner//uploads/<B>/
// (manifest.UploadsPrefixes), which is refused over as B's root is, direct
// and chunked. The flag deletes it.
func TestDelete_RefusesOverAnUploadStoredAtASlashedPrefixInsideItsRoot(t *testing.T) {
	for _, direct := range []bool{true, false} {
		t.Run(mode2877(direct), func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, "slashed2877", direct)
			slashed := n.bPrefix + "//uploads/" + n.b + "/"
			var moved []string
			for _, k := range keysUnder2877(e.keys(t, n.prefix), n.bRoot()) {
				_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
					CopySource: aws.String(e.bucket + "/" + k), Key: aws.String(slashed + strings.TrimPrefix(k, n.bRoot()))})
				require.NoError(t, err)
				moved = append(moved, k)
			}
			e.deleteKeys(t, moved...)
			require.Contains(t, e.keys(t, n.prefix), slashed+manifest.ManifestFileNameGZ)
			require.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.bRoot()))

			e.refusedOver2877(t, n.url(e.bucket), n.prefix, slashed)
			deletedWithFlag2877(t, n.url(e.bucket), e.bucket, slashed)
			assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()), "the flag deletes as v0.55.0 did")
		})
	}
}

// TestDelete_CountsOnlyWhatIsInAnUploadRootRightInItsOwn pins the #2877
// review for an upload C stored right in A's root, at <A's root>uploads/<C>/:
// its prefix is A's root, so every object of A's own was taken as one beside
// C's root, where a direct upload before v0.31.0 stored its files, and the
// refusal counted them all. Only what is in C's root counts.
func TestDelete_CountsOnlyWhatIsInAnUploadRootRightInItsOwn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "right2877"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2877 a\n", "d/a2.txt": "cargoship-test 2877 a2\n"})
	a := e.uploadedIDWith(t, src, prefix, "--direct-upload=false")
	root := prefix + "/uploads/" + a + "/uploads/20261227-c2877c2877c2877c2/"
	e.putObject(t, root+manifest.ManifestFileNameGZ, "cargoship-test 2877 C's manifest")
	e.putObject(t, root+"shard-0/chunk-0.tar.zst", "cargoship-test 2877 C's chunk")
	require.Greater(t, len(e.keys(t, prefix)), 3, "A has objects of its own beside C's root")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + a

	refusal := e.refusedOver2877(t, url, prefix, root)
	assert.Contains(t, refusal, ": 2 object(s) or multipart upload(s) it would delete or abort are in, or beside, 1 "+
		"upload root(s)", "only C's two objects count, not A's own beside them:\n%s", refusal)
	// #3166 review round 12: C's manifest, which it can't read, needs
	// --allow-unreadable as well.
	e.unjudgedNested3166(t, url, prefix, root+manifest.ManifestFileNameGZ)
	deletedWithFlag2877(t, url, e.bucket, root, "--allow-unreadable")
	assert.Empty(t, e.keys(t, prefix))
}

// TestDelete_RefusesOverAnUploadInsideItsRootedRoot pins #2877 for an
// upload held rooted, whose objects are under /PREFIX/uploads/<A>/ (#2141),
// which delete deletes whole: an upload stored inside that root is refused
// over too.
func TestDelete_RefusesOverAnUploadInsideItsRootedRoot(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "rooted2877"
	id := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2877 a\n"}), prefix,
		"--direct-upload=false")
	e.rootUpload(t, prefix, id)
	root := "/" + prefix + "/uploads/" + id + "/inner/uploads/20261227-c2877c2877c2877c2/"
	e.put2141(t, root+manifest.ManifestFileNameGZ, []byte("cargoship-test 2877 an upload inside the rooted root"))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	before := allBucketKeys(t, e)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.Error(t, err, out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+root, out)
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+root)
	assert.Equal(t, before, allBucketKeys(t, e), "a refused delete deletes nothing:\n%s", out)

	// #3166 review round 13: read at the key listed, under /PREFIX/, its
	// manifest, which isn't one, needs --allow-unreadable as well. It was
	// read at PREFIX/..., which answered NoSuchKey, taken for gone, and the
	// flag alone deleted it.
	e.unjudgedNested3166(t, url, "/"+prefix, root+manifest.ManifestFileNameGZ)
	assert.Equal(t, before, allBucketKeys(t, e), "a refused delete deletes nothing")
	deletedWithFlag2877(t, url, e.bucket, root, "--allow-unreadable")
	assert.NotContains(t, allBucketKeys(t, e), root+manifest.ManifestFileNameGZ, "the flag deletes as v0.55.0 did")
}

// TestDelete_SaysAFileItsManifestNamesMayBeItsOwn pins the cost #2877
// accepts: a direct upload of a tree that holds uploads/<id>/manifest.json
// itself, as a web site's may, is refused too, as nothing but a check tells
// it from a planted upload's. The refusal says the manifest names that file
// and how to tell who wrote it. Its manifest.json isn't one this release
// reads whole, so, since #3166 review round 15, only the flag with
// --allow-unreadable as well deletes it. A planted A that
// names B's manifest gets the same refusal, and so turns nothing off. A tree
// whose uploads/<id>/ holds no manifest-named file refuses nothing, nor does
// one whose uploads/<id>/ holds files/ (#2964), as A's manifest names them.
func TestDelete_SaysAFileItsManifestNamesMayBeItsOwn(t *testing.T) {
	t.Run("a web site", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "web2877"
		src := writeSourceTree(t, map[string]string{
			"a.txt":                          "cargoship-test 2877 a\n",
			"site/uploads/pwa/manifest.json": `{"name": "cargoship-test 2877 web app"}`,
			"site/uploads/pwa/icon.txt":      "cargoship-test 2877 icon\n",
		})
		id := e.uploadedIDWith(t, src, prefix, "--direct-upload")
		root := prefix + "/uploads/" + id + "/files/site/uploads/pwa/"
		url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

		refusal := e.refusedOver2877(t, url, prefix, root)
		assert.Contains(t, refusal, "s3://"+e.bucket+"/"+root+"manifest.json may be upload "+id+"'s own file", refusal)
		assert.Contains(t, refusal, "aws s3api head-object", refusal)
		// #3166 review round 15: a web app's manifest.json is one this
		// release doesn't read whole, so the flag alone refuses it.
		e.unjudgedNested3166(t, url, prefix, root+"manifest.json")
		deletedWithFlag2877(t, url, e.bucket, root, "--allow-unreadable")
		assert.Empty(t, e.keys(t, prefix), "the flags delete the upload whole")
	})
	t.Run("a planted manifest", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.nest2877(t, "plant2877", true)
		a, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, n.prefix, n.a)
		require.NoError(t, err)
		e.plantKey2662(t, n.prefix, a, n.bRoot()+manifest.ManifestFileNameGZ) // A's a.txt names B's manifest

		refusal := e.refusedOver2877(t, n.url(e.bucket), n.prefix, n.bRoot())
		assert.Contains(t, refusal, "s3://"+e.bucket+"/"+n.bRoot()+manifest.ManifestFileNameGZ+" may be upload "+n.a+
			"'s own file", refusal)
	})
	t.Run("no manifest-named file", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "photos2877"
		src := writeSourceTree(t, map[string]string{
			"a.txt":                       "cargoship-test 2877 a\n",
			"site/uploads/2024/photo.txt": "cargoship-test 2877 photo\n",
		})
		id := e.uploadedIDWith(t, src, prefix, "--direct-upload")
		out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		assert.Empty(t, e.keys(t, prefix), out)
	})
	t.Run("a tree that holds uploads/<id>/files/ itself", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "webfiles2964"
		src := writeSourceTree(t, map[string]string{
			"a.txt":                           "cargoship-test 2964 a\n",
			"site/uploads/pwa/files/app.js":   "cargoship-test 2964 app\n",
			"site/uploads/pwa/files/a/b.css":  "cargoship-test 2964 css\n",
			"site/uploads/pwa/files/icon.txt": "cargoship-test 2964 icon\n",
		})
		id := e.uploadedIDWith(t, src, prefix, "--direct-upload")
		require.Contains(t, e.keys(t, prefix), prefix+"/uploads/"+id+"/files/site/uploads/pwa/files/app.js")
		for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
			out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + id,
				"--region", testRegion}, args...)...)
			require.NoError(t, err, "%v: A's manifest names the files under uploads/pwa/files/:\n%s", args, out)
			assert.NotContains(t, out, "REFUSED", out)
		}
		assert.Empty(t, e.keys(t, prefix))
	})
	// #2964 review, round 1: a file in such a tree that no manifest the delete
	// read names, as an interrupted upload stores before its partial manifest
	// names it, is refused as an upload's that saved no manifest yet, which
	// nothing tells it from: the refusal says it may be the upload's own.
	t.Run("a file of such a tree that its manifest doesn't name", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "webunnamed2964"
		src := writeSourceTree(t, map[string]string{
			"a.txt":                         "cargoship-test 2964 a\n",
			"site/uploads/pwa/files/app.js": "cargoship-test 2964 app\n",
		})
		id := e.uploadedIDWith(t, src, prefix, "--direct-upload")
		root := prefix + "/uploads/" + id + "/files/site/uploads/pwa/"
		e.putObject(t, root+"files/late.js", "cargoship-test 2964 stored after the last partial manifest\n")
		url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

		refusal := e.refusedOver2877(t, url, prefix, root)
		assert.Contains(t, refusal, "s3://"+e.bucket+"/"+root+"files/late.js may be upload "+id+"'s own file, though "+
			"no manifest it read names it", refusal)
		assert.Contains(t, refusal, "interrupted", refusal)
		assert.Contains(t, refusal, "aws s3api head-object", refusal)
		deletedWithFlag2877(t, url, e.bucket, root)
		assert.Empty(t, e.keys(t, prefix), "the flag deletes the upload whole")
	})
}

// TestDelete_RefusesOverADirectUploadThatSavedNoManifestYetInsideItsRoot
// pins #2964: until it saves its first manifest, a direct upload B holds only
// its files, under files/ in its root: a run between its first file and its
// first partial manifest, and a sync with --writer-id, which saves none,
// for all of its run, and as either leaves it once it stops. Nothing marked
// B's root, so delete of A took B's files with exit 0, and B's manifest, once
// written, named files that were gone. A file there marks B's root now, so
// the delete is refused, under a direct and a chunked A; --allow-nested-uploads
// deletes as v0.55.0 did. Round 1: B's root isn't in A's files/, where a tree
// of A's own may hold uploads/<x>/files/, so a file there marks it though A's
// manifest names it, as a planted one may: B's only file, and each of two.
func TestDelete_RefusesOverADirectUploadThatSavedNoManifestYetInsideItsRoot(t *testing.T) {
	one := map[string]string{"b.txt": "cargoship-test 2964 b\n"}
	two := map[string]string{"b.txt": "cargoship-test 2964 b\n", "sub/b2.txt": "cargoship-test 2964 b2\n"}
	for _, tc := range []struct {
		name   string
		direct bool              // A is a direct upload
		srcB   map[string]string // B's tree
		plant  bool              // A's manifest is planted to name each of B's files
	}{
		{name: "A " + mode2877(true), direct: true, srcB: two},
		{name: "A " + mode2877(false), srcB: two},
		{name: "B's only file, which a planted A names", direct: true, srcB: one, plant: true},
		{name: "both of B's files, which a planted A names", direct: true, srcB: two, plant: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "unsaved2964"
			srcA := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2964 a\n", "d/a2.txt": "cargoship-test 2964 a2\n"})
			a := e.uploadedIDWith(t, srcA, prefix, mode2877(tc.direct))
			n := nested2877{prefix: prefix, a: a}
			n.bPrefix = n.aRoot() + "inner"
			n.b = e.uploadedIDWith(t, writeSourceTree(t, tc.srcB), n.bPrefix, "--direct-upload")
			e.removeManifest(t, n.bPrefix, n.b)
			left := keysUnder2877(e.keys(t, prefix), n.bRoot())
			var want []string
			for rel := range tc.srcB {
				want = append(want, n.bRoot()+"files/"+rel)
			}
			require.ElementsMatch(t, want, left, "B holds only its files, as before its first manifest")
			if tc.plant {
				m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, a)
				require.NoError(t, err)
				e.plantKeys2964(t, prefix, m, left)
			}

			refusal := e.refusedOver2877(t, n.url(e.bucket), prefix, n.bRoot())
			assert.Contains(t, refusal, "files/b.txt", "the refusal says what marks B's root:\n%s", refusal)
			deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot())
			assert.Empty(t, keysUnder2877(e.keys(t, prefix), n.aRoot()), "the flag deletes as v0.55.0 did")
		})
	}
}

// TestDelete_RefusesOverAnUploadThatSavedNoManifestYetInItsFilesWhenItNamesNone
// pins #2964 review, round 2, 1: a manifest-less direct upload B stored
// inside A's files/, where a tree of A's own may hold uploads/<x>/files/, is
// told from A's own files there only by what A's manifests name. An A with
// no manifest, or whose partial manifest can't be read (--allow-unreadable),
// names nothing, so B's root is marked and the delete refused, as one whose
// partial manifest names only its own saved files is. The names were taken
// from every key the delete removes, which an orphan's and an unreadable
// partial's sweep lists, so B was deleted with exit 0.
func TestDelete_RefusesOverAnUploadThatSavedNoManifestYetInItsFilesWhenItNamesNone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(e *uploadEmulator, t *testing.T, n nested2877)
		args  []string
	}{
		{name: "an upload with no manifest", shape: func(e *uploadEmulator, t *testing.T, n nested2877) {
			e.orphanUpload(t, n.prefix, n.a)
		}},
		{name: "an interrupted upload whose partial manifest can't be read", shape: func(e *uploadEmulator, t *testing.T,
			n nested2877) {
			e.interruptUpload(t, n.prefix, n.a)
			e.putObject(t, n.aRoot()+manifest.PartialManifestFileNameGZ, "cargoship-test 2964 not a manifest")
		}, args: []string{"--allow-unreadable"}},
		{name: "an interrupted upload", shape: func(e *uploadEmulator, t *testing.T, n nested2877) {
			e.interruptUpload(t, n.prefix, n.a)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "infiles2964"
			srcA := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2964 a\n"})
			n := nested2877{prefix: prefix, a: e.uploadedIDWith(t, srcA, prefix, "--direct-upload")}
			n.bPrefix = n.aRoot() + "files/site"
			srcB := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 2964 b\n", "sub/b2.txt": "cargoship-test 2964 b2\n"})
			n.b = e.uploadedIDWith(t, srcB, n.bPrefix, "--direct-upload")
			e.removeManifest(t, n.bPrefix, n.b)
			require.ElementsMatch(t, []string{n.bRoot() + "files/b.txt", n.bRoot() + "files/sub/b2.txt"},
				keysUnder2877(e.keys(t, prefix), n.bRoot()), "B holds only its files, inside A's files/")
			tc.shape(e, t, n)
			staleListing(t, nil)

			refusal := e.refusedOver2877(t, n.url(e.bucket), prefix, n.bRoot(), tc.args...)
			assert.Contains(t, refusal, "files/b.txt", refusal)
			deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot(), tc.args...)
			assert.Empty(t, keysUnder2877(e.keys(t, prefix), n.aRoot()), "the flag deletes as v0.55.0 did")
		})
	}
}

// TestDelete_RefusalSaysHowToCheckARootListCantRead pins #2982: the refusal
// said cargoship list lists the upload stored in a root, if one is, and gave
// the command for its first root alone. list reads only a final manifest, so
// it fails on the roots #2964 marks: a direct upload B still storing, which
// holds only its files, and a chunked B interrupted, which holds only a
// partial manifest. One who took that failure for "nothing stored" passed the
// flag and deleted B. The refusal gives each root's checks, says a root list
// can't read may still hold an upload, and to wait if anything is recent.
func TestDelete_RefusalSaysHowToCheckARootListCantRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		direct bool
		shape  func(e *uploadEmulator, t *testing.T, n nested2877)
	}{
		{name: "a direct upload that saved no manifest yet", direct: true, shape: func(e *uploadEmulator, t *testing.T,
			n nested2877) {
			e.removeManifest(t, n.bPrefix, n.b)
		}},
		{name: "a chunked upload with a partial manifest only", shape: func(e *uploadEmulator, t *testing.T, n nested2877) {
			e.interruptUpload(t, n.bPrefix, n.b)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, "check2982", tc.direct)
			tc.shape(e, t, n)
			bURL := "s3://" + e.bucket + "/" + strings.TrimSuffix(n.bRoot(), "/")
			out, err := runOut(t, NewListCmd(), bURL, "--region", testRegion)
			require.Error(t, err, "list reads only a final manifest, which B hasn't saved:\n%s", out)

			refusal := e.refusedOver2877(t, n.url(e.bucket), n.prefix, n.bRoot())
			assert.Contains(t, refusal, "\n  cargoship list "+shellarg.Quote(bURL)+"\n  aws s3 ls --recursive "+
				shellarg.Quote(bURL+"/"), refusal)
			assert.Contains(t, refusal, "a root it can't read may still hold an upload that is still running, or was "+
				"interrupted", refusal)
			assert.Contains(t, refusal, "If anything there is recent, an object or a multipart upload, an upload may "+
				"still be storing there: wait, and check again", refusal)
		})
	}
}

// TestDelete_RefusalChecksEachRootAtTheSpellingItsKeysUse pins #2982 review,
// round 1, for an upload B stored inside A's root at a prefix with //, which
// roots are matched by collapsed too: each root's checks are printed at the
// spelling of the keys that mark it, so aws s3 ls and the multipart listing
// find them. One before v0.52.0 stored its files under the prefix collapsed,
// x/y/uploads/<B>/, beside its manifest at x//y/uploads/<B>/: each of the
// two gets its own checks, and every key of B's is under one of them.
func TestDelete_RefusalChecksEachRootAtTheSpellingItsKeysUse(t *testing.T) {
	for _, collapsed := range []bool{false, true} {
		t.Run(map[bool]string{false: "as typed", true: "its files under the prefix collapsed, before v0.52.0"}[collapsed],
			func(t *testing.T) {
				e := newUploadEmulator(t)
				const prefix = "spell2982"
				srcA := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2982 a\n"})
				n := nested2877{prefix: prefix, a: e.uploadedIDWith(t, srcA, prefix, "--direct-upload")}
				n.bPrefix = n.aRoot() + "x//y"
				srcB := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 2982 b\n"})
				n.b = e.uploadedIDWith(t, srcB, n.bPrefix, "--direct-upload")
				if collapsed {
					e.moveRoot2964(t, prefix, n.bRoot()+"files/", n.aRoot()+"x/y/uploads/"+n.b+"/files/")
				}
				var bKeys []string
				for _, k := range e.keys(t, prefix) {
					if strings.Contains(k, "/uploads/"+n.b+"/") {
						bKeys = append(bKeys, k)
					}
				}
				require.NotEmpty(t, bKeys)

				refusal := e.refusedOver2877(t, n.url(e.bucket), prefix, n.bRoot())
				var listed, mpus []string
				for _, line := range strings.Split(refusal, "\n") {
					if p, ok := strings.CutPrefix(line, "  aws s3 ls --recursive "); ok {
						listed = append(listed, strings.TrimPrefix(p, "s3://"+e.bucket+"/"))
					}
					if p, ok := strings.CutPrefix(line, "  aws s3api list-multipart-uploads --bucket "+e.bucket+" --prefix "); ok {
						mpus = append(mpus, p)
					}
				}
				require.NotEmpty(t, listed, refusal)
				assert.Equal(t, listed, mpus, "both listings look under the same prefixes")
				for _, k := range bKeys {
					assert.True(t, slices.ContainsFunc(listed, func(p string) bool { return strings.HasPrefix(k, p) }),
						"%s is under none of the prefixes the refusal says to list, %v:\n%s", k, listed, refusal)
				}
				for _, p := range listed {
					assert.True(t, slices.ContainsFunc(bKeys, func(k string) bool { return strings.HasPrefix(k, p) }),
						"no key of B's is under %s:\n%s", p, refusal)
				}
				if collapsed {
					assert.Len(t, listed, 2, "a check for each spelling B's keys use")
				}
			})
	}
}

// TestDelete_LooksAgainInsideItsRootJustBeforeDeleting pins #2877's check
// just before the delete: an upload that stores its first manifest in a
// root inside A's while the delete waits, a root that holds an object A
// deletes, refuses the delete then, and nothing is deleted. #2964: so does
// a direct upload that stores its first file there, before any manifest.
func TestDelete_LooksAgainInsideItsRootJustBeforeDeleting(t *testing.T) {
	for _, name := range []string{manifest.ManifestFileNameGZ, "files/g.txt"} {
		t.Run(name, func(t *testing.T) { lookAgain2877(t, name) })
	}
}

// lookAgain2877 is TestDelete_LooksAgainInsideItsRootJustBeforeDeleting with
// name stored, while the delete waits, in a root inside A's that holds a
// file A deletes.
func lookAgain2877(t *testing.T, name string) {
	t.Helper()
	e := newUploadEmulator(t)
	const prefix = "recheck2877"
	src := writeSourceTree(t, map[string]string{
		"a.txt":                       "cargoship-test 2877 a\n",
		"in/uploads/late/files/f.txt": "cargoship-test 2877 a file there\n",
	})
	id := e.uploadedIDWith(t, src, prefix, "--direct-upload")
	aRoot := prefix + "/uploads/" + id + "/"
	root := aRoot + "files/in/uploads/late/"
	late := root + name
	before := e.keys(t, prefix)

	var listedA atomic.Bool
	store := &raceStep{match: func(r *http.Request) bool {
		q := r.URL.Query()
		if r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("prefix") == aRoot {
			listedA.Store(true)
			return false
		}
		// The first multipart-upload listing once the plan has listed A's
		// root is the re-check's.
		return listedA.Load() && r.Method == http.MethodGet && q.Has("uploads")
	}, run: func(*http.Request) {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(late), Body: bytes.NewReader([]byte("cargoship-test 2877 stored meanwhile"))})
		if err != nil {
			t.Errorf("store the late manifest: %v", err)
		}
	}}
	raceProxy(t, store)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	t.Log(out, err)
	require.True(t, store.fired.Load(), "the manifest was stored before the re-check")
	assert.Contains(t, err.Error(), "found re-checking just before the delete", err.Error())
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+root, err.Error())
	assert.ElementsMatch(t, append(slices.Clone(before), late), e.keys(t, prefix), "nothing was deleted:\n%s", out)
}

// TestDelete_WithTheFlagSaysWhichBudgetEntriesStayOpen pins what
// --allow-nested-uploads says of the budget. The delete's record closes A's
// entries, and those this budget store holds of an upload B stored inside
// A's root, at B's location, with what was deleted of it, as v0.55.0 did
// (#2687). An entry of B's that another store holds, such as another
// machine's, stays open there, as the summary says, for budget reconcile.
func TestDelete_WithTheFlagSaysWhichBudgetEntriesStayOpen(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(map[bool]string{true: "one budget store", false: "B in another budget store"}[shared], func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			const prefix = "budget2877"
			a := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 32<<10)}), prefix,
				"--project", "p", "--direct-upload")
			bPrefix := prefix + "/uploads/" + a + "/inner"
			store := os.Getenv("CARGOSHIP_BUDGET_STORE")
			if !shared {
				deletionStore(t)
			}
			b := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"b.txt": strings.Repeat("b", 16<<10)}), bPrefix,
				"--project", "p", "--direct-upload")
			require.Len(t, openEntriesOf(t, b), 1)
			bStore := os.Getenv("CARGOSHIP_BUDGET_STORE")
			t.Setenv("CARGOSHIP_BUDGET_STORE", store)
			require.Len(t, openEntriesOf(t, a), 1)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + a
			bRoot := bPrefix + "/uploads/" + b + "/"

			e.refusedOver2877(t, url, prefix, bRoot)
			require.Len(t, openEntriesOf(t, a), 1, "a refused delete closes nothing")
			out := deletedWithFlag2877(t, url, e.bucket, bRoot)
			assert.Contains(t, out, "such as another machine's", out)
			assert.Empty(t, openEntriesOf(t, a), "A's entry closes:\n%s", out)
			t.Setenv("CARGOSHIP_BUDGET_STORE", bStore)
			if shared {
				assert.Empty(t, openEntriesOf(t, b), "this store's entry of B closes with what was deleted, as in v0.55.0:\n%s", out)
			} else {
				assert.Len(t, openEntriesOf(t, b), 1, "another store's entry of B stays open, as the summary says:\n%s", out)
			}
		})
	}
}
