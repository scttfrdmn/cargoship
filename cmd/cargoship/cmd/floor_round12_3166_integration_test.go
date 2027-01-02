//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 12 (CS-07's shape: the unknown never authorizes a
// deletion). With --allow-nested-uploads, a nested look that failed only
// warned, and the deletes ran over what it couldn't see, a later release's
// upload too; and a nested manifest it couldn't read for another reason was
// deleted unjudged. A look that fails now refuses whatever the flags, and a
// manifest it can't read needs delete's --allow-unreadable as well.

// rawGz3166 is raw as JSON, gzipped, as a manifest object stores it.
func rawGz3166(t *testing.T, raw map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err = zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// denied3166 answers a request with AccessDenied, as S3 does a role without
// the grant.
func denied3166(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusForbidden)
	if r.Method != http.MethodHead {
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
			`<Message>cargoship-test 3166 r12</Message></Error>`)
	}
}

// laterAtTheRelook3166 is a proxy step for the listing of root, the nested
// root a look just before the deletes lists: the first time, it stores
// body, a later release's manifest, at key, as a later release that stored
// the upload there saves it while the command runs; each time, it denies the
// listing.
func laterAtTheRelook3166(t *testing.T, e *uploadEmulator, root, key string, body []byte) *raceStep {
	t.Helper()
	var stored atomic.Bool
	return &raceStep{every: true, match: isListOf(root), serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		if stored.CompareAndSwap(false, true) {
			if _, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(key), Body: bytes.NewReader(body)}); err != nil {
				t.Errorf("store the later release's manifest: %v", err)
			}
		}
		denied3166(w, r)
	}}
}

// listGrant3166 is the way on from S3 refusing the listing of root in
// bucket (nestedWayOn, #3166 review round 13).
func listGrant3166(bucket, root string) string {
	return fmt.Sprintf("allow s3:ListBucket on bucket %q for the prefix %q, then run it again", bucket, root)
}

// isGetOf3166 picks a GET of key, as a manifest's read is.
func isGetOf3166(key string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "" && strings.HasSuffix(r.URL.Path, "/"+key)
	}
}

// deleteFlags3166 are the flag sets no look that fails gets past.
var deleteFlags3166 = [][]string{
	{"--yes", "--" + allowNestedUploadsFlag},
	{"--yes", "--" + allowNestedUploadsFlag, "--allow-unreadable", "--allow-dependents"},
}

// TestDelete_ANestedLookThatFailsIsRefusedWhateverTheFlags pins the look
// just before the deletes: a nested root that held only B's chunks when
// the delete planned, where a later release then saved B's manifest, and
// whose listing is then denied. --allow-nested-uploads warned and deleted
// B's chunks, under that later release's manifest. It is refused now, exit
// 1, whatever the flags, and nothing is deleted.
func TestDelete_ANestedLookThatFailsIsRefusedWhateverTheFlags(t *testing.T) {
	for i, args := range deleteFlags3166 {
		t.Run(strings.Join(args[1:], " "), func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, fmt.Sprintf("r12relook%d", i), false)
			bManifest := n.bRoot() + manifest.ManifestFileNameGZ
			e.deleteKeys(t, bManifest) // B holds only its chunks as the delete plans
			before := e.keys(t, n.prefix)
			raceProxy(t, laterAtTheRelook3166(t, e, n.bRoot(), bManifest, rawGz3166(t, laterRaw3166(n.b))))

			out, err := runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion}, args...)...)
			t.Log(out, err)
			require.Error(t, err, "a look that fails authorizes no deletion:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err), out)
			msg := err.Error()
			assert.Contains(t, msg, "unable to re-check for an upload stored inside the roots of upload")
			assert.Contains(t, msg, "so nothing was deleted")
			assert.Contains(t, msg, "s3://"+e.bucket+"/"+n.bRoot(), "it names what it couldn't list")
			assert.Contains(t, msg, nestedLookFact+": "+listGrant3166(e.bucket, n.bRoot()),
				"round 13: a listing S3 refuses names the grant on that root")
			floortest.AssertEachWayOnOnce(t, msg, listGrant3166(e.bucket, n.bRoot()))
			assert.NotContains(t, msg, "retry once S3 lists it")
			assert.NotContains(t, out, "Unable to look again", "no warning goes on past it")
			assert.ElementsMatch(t, append(slices.Clone(before), bManifest), e.keys(t, n.prefix),
				"nothing is deleted:\n%s", out)
		})
	}
}

// TestDelete_ANestedManifestItCantReadNeedsAllowUnreadable pins a nested
// manifest whose read is denied: it may be a later release's, so
// --allow-nested-uploads alone refuses, exit 1, naming it, in a dry run
// too, and deletes nothing. With --allow-unreadable as well, the operator
// deletes it unjudged, as asked, and the delete says so.
func TestDelete_ANestedManifestItCantReadNeedsAllowUnreadable(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "r12unread", false)
	bManifest := n.bRoot() + manifest.ManifestFileNameGZ
	raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: isGetOf3166(bManifest)})
	before := e.keys(t, n.prefix)

	for _, args := range [][]string{{"--dry-run", "--" + allowNestedUploadsFlag}, {"--yes", "--" + allowNestedUploadsFlag}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion}, args...)...)
		t.Log(out, err)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), out)
		msg := refusalOf(out, err)
		assert.Contains(t, msg, "whose manifest it couldn't read, so it can't tell whether a later release stored the "+
			"upload there, and --"+allowNestedUploadsFlag+" alone doesn't delete one it can't judge")
		assert.Contains(t, msg, "\nupload "+n.b+": download manifest s3://"+e.bucket+"/"+bManifest+": ", "it names the manifest")
		assert.Contains(t, msg, "; allow s3:GetObject on s3://"+e.bucket+"/"+bManifest+", then run it again",
			"round 13: a GET S3 refuses names the grant on that key")
		floortest.AssertEachWayOnOnce(t, msg, "allow s3:GetObject")
		assert.NotContains(t, msg, "pass --allow-unreadable as well", "no grant is missing for a damaged one")
		assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is deleted", args)
	}

	out := deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot(), "--allow-unreadable")
	assert.Contains(t, out, "--allow-unreadable set: deleting 1 upload root(s) nested in its own whose manifest "+
		"couldn't be read, unjudged")
	assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()), "the operator asked for the deletion")
}

// TestPrune_ANestedLookThatFailsIsRefusedWhateverTheFlags pins prune's two
// looks with --allow-nested-uploads. At the first, the listing of the
// pruned version's root is denied, and the later release's manifest of B,
// stored in it, which the pruned version names, went unseen and was
// deleted. At the one just before the deletes, B held only a chunk the
// pruned version names when the prune planned, a later release then saved
// B's manifest, and its listing is denied; the prune deleted the chunk.
// Each is refused now, exit 1, and nothing is deleted.
func TestPrune_ANestedLookThatFailsIsRefusedWhateverTheFlags(t *testing.T) {
	t.Run("the first look", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.nest2935(t, "r12prunefirst", false)
		bManifest := n.bRoot() + manifest.ManifestFileNameGZ
		e.plantKey2662(t, n.prefix, n.v1, bManifest)
		e.putRawManifest(t, n.bPrefix, n.b.UploadID, laterRaw3166(n.b.UploadID))
		raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: isListOf(n.v1Root())})
		before := e.keys(t, n.prefix)

		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
		t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
		require.Error(t, err, "a look that fails authorizes no deletion")
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "refusing to prune dataset "+n.v2.DatasetID+", so nothing was changed: unable to "+
			"look for an upload stored inside the roots of the versions it removes")
		assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+n.v1Root(), "it names what it couldn't list")
		assert.Contains(t, err.Error(), nestedLookFact+": "+listGrant3166(e.bucket, n.v1Root()))
		floortest.AssertEachWayOnOnce(t, err.Error(), listGrant3166(e.bucket, n.v1Root()))
		assert.Equal(t, before, e.keys(t, n.prefix), "nothing is changed")

		stdout, stderr, err = e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--dry-run", "--"+allowNestedUploadsFlag)
		t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
		require.NoError(t, err, "a dry run says it, and goes on")
		assert.Contains(t, stderr, "The prune refuses unless it can, whatever its flags, --"+allowNestedUploadsFlag+
			" included: "+listGrant3166(e.bucket, n.v1Root()))
	})
	t.Run("the look just before the deletes", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.nest2935(t, "r12prunerelook", false)
		bManifest := n.bRoot() + manifest.ManifestFileNameGZ
		i := slices.IndexFunc(n.bKeys, func(k string) bool { return strings.HasPrefix(k, n.bRoot()+"shard-") })
		require.GreaterOrEqual(t, i, 0, "B is chunked")
		chunk := n.bKeys[i]
		e.plantKey2662(t, n.prefix, n.v1, chunk)
		e.deleteKeys(t, bManifest) // B holds only its chunks as the prune plans
		before := e.keys(t, n.prefix)
		raceProxy(t, laterAtTheRelook3166(t, e, n.bRoot(), bManifest, rawGz3166(t, laterRaw3166(n.b.UploadID))))

		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
		t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
		require.Error(t, err, "a look that fails authorizes no deletion")
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "so nothing was deleted (the compacted versions are valid): unable to look again "+
			"for an upload stored inside the roots of the versions it removes")
		assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+n.bRoot(), "it names what it couldn't list")
		assert.Contains(t, err.Error(), nestedLookFact+": "+listGrant3166(e.bucket, n.bRoot()))
		floortest.AssertEachWayOnOnce(t, err.Error(), listGrant3166(e.bucket, n.bRoot()))
		left := e.keys(t, n.prefix)
		assert.Contains(t, left, chunk, "B's chunk is kept")
		assert.Contains(t, left, bManifest, "and the later release's manifest beside it")
		assert.NotContains(t, stderr, "Unable to look again", "no warning goes on past it")
		for _, k := range before {
			if strings.HasPrefix(k, n.v1Root()) {
				assert.Contains(t, left, k, "nothing under the pruned version's root is deleted")
			}
		}
	})
}

// TestPrune_ANestedManifestItCantReadIsRefusedWithTheFlag pins prune over
// a nested manifest whose read is denied: it may be a later release's, and
// prune has no --allow-unreadable, so --allow-nested-uploads refuses, exit
// 1, naming it, and changes nothing.
func TestPrune_ANestedManifestItCantReadIsRefusedWithTheFlag(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2935(t, "r12pruneunread", false)
	bManifest := n.bRoot() + manifest.ManifestFileNameGZ
	e.plantKey2662(t, n.prefix, n.v1, bManifest)
	raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: isGetOf3166(bManifest)})
	before := e.keys(t, n.prefix)

	for _, args := range [][]string{{"--dry-run", "--" + allowNestedUploadsFlag}, {"--" + allowNestedUploadsFlag}} {
		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
		t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
		require.Error(t, err, "%v", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		msg := err.Error()
		assert.Contains(t, msg, "refusing to prune dataset "+n.v2.DatasetID+", so nothing was changed")
		assert.Contains(t, msg, "--"+allowNestedUploadsFlag+" alone doesn't delete one it can't judge")
		assert.Contains(t, msg, "\nupload "+n.b.UploadID+": download manifest s3://"+e.bucket+"/"+bManifest+": ")
		assert.Contains(t, msg, "; allow s3:GetObject on s3://"+e.bucket+"/"+bManifest+", then run it again")
		floortest.AssertEachWayOnOnce(t, msg, "allow s3:GetObject")
		assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is changed", args)
	}
}

// TestDelete_ADeniedListingAtTheFirstLookDeletesNothing guards delete's
// first look: it lists only the roots of the upload's own that the delete's
// own listing didn't cover, such as the root under /PREFIX/ of an upload
// held rooted. With a later release's upload nested there and that root's
// listing denied, the delete is refused, exit 1, whatever the flags, and
// nothing is deleted: its own listing of that root refuses it first (#2132),
// and the nested look, past it, refuses as the one just before the deletes
// does (nestedLookWay).
func TestDelete_ADeniedListingAtTheFirstLookDeletesNothing(t *testing.T) {
	for i, args := range deleteFlags3166 {
		t.Run(strings.Join(args[1:], " "), func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			prefix := fmt.Sprintf("r12rooted%d", i)
			id := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 r12 a\n"}), prefix,
				"--direct-upload=false")
			e.rootUpload(t, prefix, id)
			own := "/" + prefix + "/uploads/" + id + "/"
			root := own + "inner/uploads/20261227-c3166c3166c3166c2/"
			e.put2141(t, root+manifest.ManifestFileNameGZ, rawGz3166(t, laterRaw3166("20261227-c3166c3166c3166c2")))
			raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: isListOf(own)})
			before := allBucketKeys(t, e)

			out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + id,
				"--region", testRegion}, args...)...)
			t.Log(out, err)
			require.Error(t, err, "a look that fails authorizes no deletion:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err), out)
			assert.Equal(t, before, allBucketKeys(t, e), "nothing is deleted:\n%s", out)
		})
	}
}

// unjudgedNested3166 runs delete of url with --yes and --allow-nested-uploads
// alone, and fails unless it is refused, exit 1, over the manifest at key in
// a nested root, which it can't read, naming it, and deletes nothing under
// top: that needs --allow-unreadable as well.
func (e *uploadEmulator) unjudgedNested3166(t *testing.T, url, top, key string) {
	t.Helper()
	before := e.keys(t, top)
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--"+allowNestedUploadsFlag)
	require.Error(t, err, "the flag alone doesn't delete a nested manifest it can't read:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), out)
	assert.Contains(t, err.Error(), "--"+allowNestedUploadsFlag+" alone doesn't delete one it can't judge")
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+key, "it names the manifest")
	assert.Contains(t, err.Error(), "pass --allow-unreadable as well")
	assert.Equal(t, before, e.keys(t, top), "nothing is deleted:\n%s", out)
}
