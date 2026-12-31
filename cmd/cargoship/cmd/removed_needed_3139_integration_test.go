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
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// holdManifestPUT takes every manifest object of upload id under prefix out
// of the bucket and returns the PUT that stores them again: the version's
// manifest PUT held, as a sync that checked the version it builds on just
// before its PUT holds it while S3 is slow to answer (#3139).
func holdManifestPUT(t *testing.T, e *uploadEmulator, prefix, id string) func() {
	t.Helper()
	ctx := context.Background()
	held := map[string][]byte{}
	for _, k := range e.keysUnder(t, prefix, id) {
		if !strings.Contains(k[strings.LastIndex(k, "/")+1:], "manifest") {
			continue
		}
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		body, err := io.ReadAll(out.Body)
		_ = out.Body.Close()
		require.NoError(t, err)
		held[k] = body
		_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
	}
	require.NotEmpty(t, held, "upload %s's manifest is held", id)
	return func() {
		for k, body := range held {
			_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
				Body: bytes.NewReader(body)})
			assert.NoError(t, err)
		}
	}
}

// isDeleteObjects picks a DeleteObjects request, the batch delete and prune
// delete with.
func isDeleteObjects(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Query().Has("delete")
}

// publishAtFirstDelete stores the held manifest once, at the first
// DeleteObjects request: before the emulator gets it, after every check the
// command makes before its deletes, or, with before false, once it has
// answered it, between the data deletes and the manifest's. It reports
// whether the manifest was stored.
func publishAtFirstDelete(t *testing.T, before bool, publish func()) *atomic.Bool {
	t.Helper()
	var published atomic.Bool
	compactionHook(t, isDeleteObjects, before, func(*http.Request) {
		publish()
		published.Store(true)
	})
	return &published
}

// TestDelete_AVersionPublishedDuringItsDeletesIsNamed pins #3139 for delete.
// delete re-checks for dependents just before its deletes, but nothing fences
// a version published after that re-check: a cron sync that built on the
// upload verified it just before its manifest PUT, which landed after the
// delete's last listing. The delete removed the version the new one builds
// on, exited 0, and the new version didn't restore. delete now lists the
// versions again once it has deleted, and exits 1 naming each version that
// needs what it removed, with what still restores and how to back the files
// up again.
//
// v2 builds on v1. Its manifest PUT is held until delete of v1 sends its
// first DeleteObjects: before the emulator answers that (before the data
// deletes), and after it (between the data deletes and the manifest's).
func TestDelete_AVersionPublishedDuringItsDeletesIsNamed(t *testing.T) {
	for _, c := range []struct {
		name   string
		before bool
	}{
		{"before the data deletes", true},
		{"between the data deletes and the manifest's", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "f4-3139-delete"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
			require.NoError(t, e.sync(t, src, prefix))
			touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
			require.NoError(t, e.sync(t, src, prefix))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			v1, v2 := vs[0].UploadID, vs[1].UploadID
			require.Equal(t, v1, vs[1].PreviousManifestID, "v2 builds on v1")

			published := publishAtFirstDelete(t, c.before, holdManifestPUT(t, e, prefix, v2))
			require.Len(t, deletionTestVersions(t, e, prefix), 1, "v1 has no dependent when delete looks")

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes",
				"--region", testRegion)
			require.True(t, published.Load(), "v2's manifest was stored during the delete:\n%s", out)
			require.Error(t, err, "v2, published during the delete, builds on v1, which it removed:\n%s", out)
			assert.Contains(t, err.Error(), v2, "the error names the version that needs what it removed")
			assert.Contains(t, err.Error(), "builds on upload "+v1)
			assert.Contains(t, err.Error(), "sync --force", "the error says to store a full version")
			assert.Contains(t, err.Error(), "Keep the versions named here")
			assert.NotContains(t, err.Error(), "cargoship delete", "it never says to delete the version it names")
			assert.NotContains(t, out, "Deletion complete")
			left := deletionTestVersions(t, e, prefix)
			require.Len(t, left, 1, "v1 is deleted; v2 is stored")
			assert.Equal(t, v2, left[0].UploadID)

			// Until a full version is stored, a sync is refused on v2's
			// broken chain, and names --force.
			err = e.sync(t, src, prefix)
			require.Error(t, err, "a sync builds on v2, whose chain is broken")
			assert.Contains(t, err.Error(), "--force")
			// What the error says to do: a full version now, keeping v2.
			require.NoError(t, e.sync(t, src, prefix, "--force"))
			left = deletionTestVersions(t, e, prefix)
			require.Len(t, left, 2, "v2 is kept beside the full version")
			assert.Equal(t, v2, left[0].UploadID)
			assert.Empty(t, left[1].PreviousManifestID, "the full version builds on nothing")
			assert.Len(t, effectivePaths(t, e, prefix, left[1]), 2, "it holds every file")
			require.NoError(t, e.sync(t, src, prefix), "a sync builds on the full version")
		})
	}
}

// deleteAnswer is how deleteObjectsProxy answers a DeleteObjects request.
type deleteAnswer int

const (
	// forwardDelete passes it to the emulator, and its answer back.
	forwardDelete deleteAnswer = iota
	// denyDelete answers it 403 AccessDenied, and never applies it.
	denyDelete
	// applyThenTimeOut passes it to the emulator, which applies it, and
	// answers 504 in place of the emulator's answer, as one that timed out
	// on its way back does.
	applyThenTimeOut
)

// deleteObjectsProxy fronts the emulator for the commands a test runs, and
// calls at with the count of DeleteObjects requests so far at each one,
// before the emulator gets it, which answers it as at says. A request that
// fails isn't tried again (AWS_MAX_ATTEMPTS).
func deleteObjectsProxy(t *testing.T, at func(n int) deleteAnswer) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := forwardDelete
		if isDeleteObjects(r) {
			answer = at(int(n.Add(1)))
		}
		switch answer {
		case denyDelete:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
				`<Message>cargoship-test 3139 denied</Message><RequestId>3139</RequestId></Error>`)
		case applyThenTimeOut:
			rp.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusGatewayTimeout)
		default:
			rp.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
}

// TestDelete_ADeleteThatFailsOutrightStillChecksWhatItRemoved pins review
// round 1, finding 6: delete's deletes that end in a request that fails
// outright returned before the check, so a version stored meanwhile that
// needs what they removed wasn't named. The check now runs on what S3
// confirmed deleted, and its error is joined to the failure's.
//
// v2 builds on v1; its manifest PUT is held until the delete of v1 sends the
// data's DeleteObjects, and the manifest's DeleteObjects is denied.
func TestDelete_ADeleteThatFailsOutrightStillChecksWhatItRemoved(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-denied"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0].UploadID, vs[1].UploadID
	publish := holdManifestPUT(t, e, prefix, v2)
	deleteObjectsProxy(t, func(n int) deleteAnswer {
		if n == 1 {
			publish()
			return forwardDelete
		}
		return denyDelete
	})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "deletion incomplete", "the failure is said")
	assert.Contains(t, err.Error(), v2+" ("+uploadURL(e.bucket, prefix, v2)+") builds on upload "+v1+
		", whose manifest this delete removed", "and so is the version that needs what it removed")
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "v1's manifest is kept; v2 is stored")
}

// TestDelete_ABatchS3AppliedWhoseAnswerTimedOutStillCounts pins #3139
// review round 2: a DeleteObjects S3 applied, whose answer was lost, deleted
// every key it names, though S3 confirmed none of them, and a request that
// fails outright confirms none. The check after the deletes counts each key
// delete sent a delete of, so it names a version stored meanwhile that
// reads one.
//
// v2 builds on v1, and reads v1's a.txt. Its manifest PUT is held until the
// delete of v1 sends the data's DeleteObjects, which the emulator applies and
// whose answer times out.
func TestDelete_ABatchS3AppliedWhoseAnswerTimedOutStillCounts(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-timeout"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0].UploadID, vs[1].UploadID
	publish := holdManifestPUT(t, e, prefix, v2)
	deleteObjectsProxy(t, func(n int) deleteAnswer {
		if n == 1 {
			publish()
			return applyThenTimeOut
		}
		return forwardDelete
	})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "deletion incomplete: 0 of", "S3 confirmed no delete")
	assert.Contains(t, err.Error(), v2+" ("+uploadURL(e.bucket, prefix, v2)+") reads 1 object(s) this delete removed",
		"and v2 reads the object it may have deleted")
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "v1's manifest is kept; v2 is stored")
}

// TestDelete_AManifestItCantReadOnceItHasDeletedIsAnIncompleteCheck pins
// review round 1, finding 2: a manifest the listing after the deletes can't
// read is no version that needs what the delete removed, but the check
// couldn't rule it out. delete exits 1 saying the check is incomplete, and
// doesn't name it among the versions that need what it removed.
func TestDelete_AManifestItCantReadOnceItHasDeletedIsAnIncompleteCheck(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-unreadable"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	v1 := deletionTestVersions(t, e, prefix)[0].UploadID
	const other = "20261230-0123456789abcdef"
	published := publishAtFirstDelete(t, true, func() {
		e.putObject(t, manifest.UploadKey(prefix, other, manifest.ManifestFileNameGZ), "cargoship-test 3139 not a manifest")
	})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
	require.True(t, published.Load())
	require.Error(t, err, "a manifest the check can't read may need what the delete removed:\n%s", out)
	assert.Contains(t, err.Error(), "couldn't confirm that no version needs what it removed: 1 manifest(s) stored under")
	assert.Contains(t, err.Error(), other)
	assert.NotContains(t, err.Error(), "need what it removed", "it isn't named among those that need it")
	assert.NotContains(t, out, "Deletion complete")
	assert.NotContains(t, e.keys(t, prefix), manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ), "v1 is deleted")
}

// TestDelete_AnInterruptedUploadStoredDuringItsDeletesIsNamed pins review
// round 1, finding 5: the check after the deletes read final manifests only,
// as delete's guard did before #1625, so an interrupted upload that builds on
// the upload, whose partial manifest a run saved after the re-check, wasn't
// named. Its resume would record a version that doesn't restore.
func TestDelete_AnInterruptedUploadStoredDuringItsDeletesIsNamed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-interrupted"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0].UploadID, vs[1].UploadID
	e.interruptUpload(t, prefix, v2)
	published := publishAtFirstDelete(t, true, holdManifestPUT(t, e, prefix, v2))

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
	require.True(t, published.Load())
	require.Error(t, err, "v2, an interrupted upload saved during the delete, builds on v1:\n%s", out)
	assert.Contains(t, err.Error(), v2+" ("+uploadURL(e.bucket, prefix, v2)+") is an interrupted upload, with a "+
		"partial manifest only, that builds on upload "+v1)
	assert.Contains(t, err.Error(), "Don't resume an interrupted upload named here")
	assert.Contains(t, e.keys(t, prefix), manifest.UploadKey(prefix, v2, manifest.PartialManifestFileNameGZ))
}

// TestDelete_AVersionBuiltOnOneThatNamesWhatItRemovedIsNamed pins review
// round 1, finding 3, as round 2 has it: a version is named when the view of
// its dataset reads an object the delete removed, through a version it
// builds on that names it, as a compaction names its former ancestors'
// objects. Its chain is whole.
//
// A prune compacts v2, which then names the object of b.txt that v1 stored,
// and removes v1's manifest; v3 builds on v2. The manifests of v2 and v3 are
// held until the delete of what is left of v1, under its uploads/<id>/,
// sends its first DeleteObjects.
func TestDelete_AVersionBuiltOnOneThatNamesWhatItRemovedIsNamed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-transitive"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n", "b.txt": "cargoship-test 3139 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	v1 := deletionTestVersions(t, e, prefix)[0].UploadID
	at := time.Now().Add(-time.Hour)
	touchFile(t, src, "a.txt", "cargoship-test 3139 a, v2's\n", at)
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v2 := vs[1].UploadID
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	require.NotEmpty(t, e.keysUnder(t, prefix, v1), "v1's object of b.txt is kept: the compaction of v2 names it")
	touchFile(t, src, "c.txt", "cargoship-test 3139 c\n", at.Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v3 := vs[1].UploadID
	require.Empty(t, vs[0].PreviousManifestID, "v2 is compacted")
	require.Equal(t, v2, vs[1].PreviousManifestID, "v3 builds on v2")

	put2, put3 := holdManifestPUT(t, e, prefix, v2), holdManifestPUT(t, e, prefix, v3)
	published := publishAtFirstDelete(t, true, func() { put2(); put3() })
	staleListingTo(t, os.Getenv("AWS_ENDPOINT_URL"), nil) // what is left of v1 was stored long ago
	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
	require.True(t, published.Load(), out)
	require.Error(t, err, "v2 names v1's object the delete removed, and v3 builds on v2:\n%s", out)
	assert.Contains(t, err.Error(), v2+" ("+uploadURL(e.bucket, prefix, v2)+") reads 1 object(s) this delete removed")
	assert.Contains(t, err.Error(), v3+" ("+uploadURL(e.bucket, prefix, v3)+") reads 1 object(s) this delete removed",
		"v3 reads v1's b.txt through v2")
	assert.Empty(t, e.keysUnder(t, prefix, v1), "what was left of v1 is deleted")

	// Its chain is whole, but a sync that builds on v3, which reads b.txt
	// from v1's object, is refused as well (#2196), and names --force.
	err = e.sync(t, src, prefix)
	require.Error(t, err, "a sync builds on v3, whose dataset reads an object that is gone")
	assert.Contains(t, err.Error(), "of those objects are missing")
	assert.Contains(t, err.Error(), "sync --force")
}

// unreadableVersion3139 makes upload id's manifest under prefix unreadable,
// junk at its key, and returns the PUT that stores it again.
func unreadableVersion3139(t *testing.T, e *uploadEmulator, prefix, id string) func() {
	t.Helper()
	restore := holdManifestPUT(t, e, prefix, id)
	e.putObject(t, manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ), "cargoship-test 3139 not a manifest")
	return restore
}

// TestDelete_AVersionItsCheckSawOnAnUnreadableOneIsntNamed pins #3139 review
// round 2: the check after the deletes judges only what the re-check before
// them didn't see. Every upload the re-check listed was judged by it, and
// --allow-unreadable let it past one it couldn't read.
//
// u builds on v1, and c on u. u's manifest can't be read until delete of v1
// with --allow-unreadable sends its first DeleteObjects, and then it can, so
// the listing after the deletes finds c on u on v1.
func TestDelete_AVersionItsCheckSawOnAnUnreadableOneIsntNamed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-seen"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	at := time.Now().Add(-time.Hour)
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", at)
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "c.txt", "cargoship-test 3139 c\n", at.Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	v1, u, c := vs[0].UploadID, vs[1].UploadID, vs[2].UploadID
	require.Equal(t, u, vs[2].PreviousManifestID, "c builds on u")
	published := publishAtFirstDelete(t, true, unreadableVersion3139(t, e, prefix, u))

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--allow-unreadable",
		"--allow-dropping-files", "--region", testRegion) // c's chain runs through u, so it holds none of v1's files
	require.True(t, published.Load(), out)
	require.NoError(t, err, "c, which the re-check saw, isn't named:\n%s", out)
	assert.NotContains(t, out, c+" (", "c isn't named")
	assert.Contains(t, out, "Deletion complete")
}

// TestDelete_AVersionStoredOnAnUnreadableOneIsAnIncompleteCheck pins #3139
// review round 2: a version stored since the re-check before the deletes is
// judged by its whole chain, so one built on a manifest that can't be read
// can't be judged, and the check says it is incomplete.
//
// u builds on v1, and n on u. u's manifest can't be read; n's manifest PUT is
// held until delete of v1 with --allow-unreadable sends its first
// DeleteObjects.
func TestDelete_AVersionStoredOnAnUnreadableOneIsAnIncompleteCheck(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-unjudged"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	at := time.Now().Add(-time.Hour)
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", at)
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "n.txt", "cargoship-test 3139 n\n", at.Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	v1, u, n := vs[0].UploadID, vs[1].UploadID, vs[2].UploadID
	require.Equal(t, u, vs[2].PreviousManifestID, "n builds on u")
	published := publishAtFirstDelete(t, true, holdManifestPUT(t, e, prefix, n))
	unreadableVersion3139(t, e, prefix, u)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--allow-unreadable",
		"--region", testRegion)
	require.True(t, published.Load(), out)
	require.Error(t, err, "n, stored during the delete on u, which can't be read, can't be judged:\n%s", out)
	assert.Contains(t, err.Error(), "couldn't confirm that no version needs what it removed: 1 manifest(s) stored under")
	assert.Contains(t, err.Error(), n+" ("+uploadURL(e.bucket, prefix, n)+"): resolve chain: fetch ancestor")
	assert.NotContains(t, err.Error(), u+" (", "u, which the re-check saw, isn't named")
	assert.NotContains(t, err.Error(), "need what it removed", "n isn't named among those that need it")
}

// TestPrune_AVersionPublishedDuringItsDeletesIsNamed pins #3139 for dataset
// prune --keep-last. prune lists the versions again just before its deletes,
// and the comment there accepted the window after: a version published in it
// that builds on a version the prune removes, as `upload --incremental` of
// that version writes, or a fork, wasn't seen. The prune removed the version
// it builds on, exited 0, and the new version didn't restore. prune now lists
// the versions again once it has deleted, and exits 1 naming each version
// that needs what it removed.
//
// fork builds on v1, as do v2 and then v3 on v2. fork's manifest PUT is held
// until the prune of every version but v3 and v2 sends its first
// DeleteObjects, after it compacted v2.
func TestPrune_AVersionPublishedDuringItsDeletesIsNamed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-prune"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n", "b.txt": "cargoship-test 3139 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	v1 := deletionTestVersions(t, e, prefix)[0].UploadID

	at := time.Now().Add(-time.Hour)
	touchFile(t, src, "a.txt", "cargoship-test 3139 a, the fork's\n", at)
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	fork := vs[1].UploadID
	require.Equal(t, v1, vs[1].PreviousManifestID, "fork builds on v1")
	publish := holdManifestPUT(t, e, prefix, fork)

	touchFile(t, src, "a.txt", "cargoship-test 3139 a, v2's\n", at.Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b, v3's\n", at.Add(2*time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	v2, v3 := vs[1].UploadID, vs[2].UploadID
	require.Equal(t, v1, vs[1].PreviousManifestID, "v2 builds on v1")
	require.Equal(t, v2, vs[2].PreviousManifestID, "v3 builds on v2")
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)

	published := publishAtFirstDelete(t, true, publish)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "2", "--force", "--region", testRegion)
	require.True(t, published.Load(), "fork's manifest was stored during the prune:\n%s", out)
	require.Error(t, err, "fork, published during the prune, builds on v1, which it removed:\n%s", out)
	assert.Contains(t, err.Error(), fork, "the error names the version that needs what it removed")
	assert.Contains(t, err.Error(), "builds on upload "+v1)
	assert.NotContains(t, err.Error(), v3, "v3 is whole")
	left := map[string]bool{}
	for _, m := range deletionTestVersions(t, e, prefix) {
		left[m.UploadID] = true
	}
	assert.Equal(t, map[string]bool{fork: true, v2: true, v3: true}, left, "v1 is pruned; the rest are stored")
}
