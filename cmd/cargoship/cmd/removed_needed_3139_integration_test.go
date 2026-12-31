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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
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

// frontEmulator fronts the emulator for the commands a test runs: serve
// answers each request, and forward passes it to the emulator, and its answer
// back. A request that fails isn't tried again (AWS_MAX_ATTEMPTS).
func frontEmulator(t *testing.T, serve func(w http.ResponseWriter, r *http.Request, forward http.Handler)) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serve(w, r, rp) }))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
}

// answerS3Error3139 answers a request with S3's error code, at status.
func answerS3Error3139(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code>`+
		`<Message>cargoship-test 3139</Message><RequestId>3139</RequestId></Error>`)
}

// deleteObjectsProxy fronts the emulator (frontEmulator), and calls at with
// the count of DeleteObjects requests so far at each one, before the emulator
// gets it, which answers it as at says.
func deleteObjectsProxy(t *testing.T, at func(n int) deleteAnswer) {
	t.Helper()
	var n atomic.Int32
	frontEmulator(t, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		answer := forwardDelete
		if isDeleteObjects(r) {
			answer = at(int(n.Add(1)))
		}
		switch answer {
		case denyDelete:
			answerS3Error3139(w, http.StatusForbidden, "AccessDenied")
		case applyThenTimeOut:
			forward.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusGatewayTimeout)
		default:
			forward.ServeHTTP(w, r)
		}
	})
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
	assert.Contains(t, err.Error(), "couldn't confirm that no version needs what it removed: 1 upload(s) under")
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
	readable := unreadableVersion3139(t, e, prefix, u)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--allow-unreadable",
		"--region", testRegion)
	require.True(t, published.Load(), out)
	require.Error(t, err, "n, stored during the delete on u, which can't be read, can't be judged:\n%s", out)
	assert.Contains(t, err.Error(), "couldn't confirm that no version needs what it removed: 1 upload(s) under")
	assert.Contains(t, err.Error(), n+" ("+uploadURL(e.bucket, prefix, n)+"): resolve chain: fetch ancestor")
	assert.NotContains(t, err.Error(), u+" (", "u, which the re-check saw, isn't named")
	assert.NotContains(t, err.Error(), "need what it removed", "n isn't named among those that need it")

	// #3139 review round 3, finding 4: what it says to do finds the version
	// that doesn't restore. Once what stops the read is fixed, verify --deep of
	// the version it names refuses it: its chain runs through v1.
	require.Contains(t, err.Error(), "then run `cargoship verify --deep` on each version named here")
	readable()
	out, err = runOut(t, NewVerifyCmd(), uploadURL(e.bucket, prefix, n), "--deep", "--region", testRegion)
	require.Error(t, err, "n builds on u, which builds on v1, which is gone:\n%s", out)
}

// TestDelete_AnInterruptedUploadAResumeFinishesWhileItChecksIsNamed pins
// #3139 review round 3, finding 1: an interrupted upload the listing after
// the deletes finds, whose partial manifest is gone by the time it is read,
// was skipped, as if it had been deleted. A resume that finished it in
// between stored its final manifest, and then deleted its partial one, so it
// is a version now, which may need what the deletes removed. Its final
// manifest is read then, and judged.
//
// x builds on v1. Its partial manifest is held until the delete of v1 sends
// its first DeleteObjects, and its resume finishes at the first read of that
// partial manifest after.
func TestDelete_AnInterruptedUploadAResumeFinishesWhileItChecksIsNamed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-promoted"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, x := vs[0].UploadID, vs[1].UploadID
	finalKey := manifest.UploadKey(prefix, x, manifest.ManifestFileNameGZ)
	partialKey := manifest.UploadKey(prefix, x, manifest.PartialManifestFileNameGZ)
	final := e.object(t, finalKey)
	e.interruptUpload(t, prefix, x)
	publish := holdManifestPUT(t, e, prefix, x)
	var published, finished atomic.Bool
	frontEmulator(t, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		switch {
		case isDeleteObjects(r) && !published.Swap(true):
			publish()
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+partialKey) && published.Load() &&
			!finished.Swap(true):
			// The resume finishes: its final manifest, then the partial's delete.
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(finalKey), Body: bytes.NewReader(final)})
			assert.NoError(t, err)
			_, err = e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(partialKey)})
			assert.NoError(t, err)
		}
		forward.ServeHTTP(w, r)
	})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
	require.True(t, finished.Load(), "x's resume finished between the listing and the read of its partial "+
		"manifest:\n%s", out)
	require.Error(t, err, "x, a version now, builds on v1, which the delete removed:\n%s", out)
	assert.Contains(t, err.Error(), x+" ("+uploadURL(e.bucket, prefix, x)+") builds on upload "+v1+
		", whose manifest this delete removed\n")
	assert.NotContains(t, err.Error(), "is an interrupted upload", "x is a version now")
	assert.NotContains(t, out, "Deletion complete")
}

// TestDelete_AListingThatFailsAfterItsDeletesSaysHowToCheckEveryUpload pins
// #3139 review round 3, finding 4: once the listing after the deletes fails,
// what the error says to do finds each upload stored since that needs what
// they removed. It said to verify the newest version of each dataset, which
// misses a fork of an older one, and an interrupted upload, which verify
// can't check. It now says how to list every upload there, and to verify
// each version, and what to do about each interrupted upload.
//
// p, an interrupted upload, and f, a version, both build on v1; v3, a full
// version, is the newest. The manifests of p and f are held until the delete
// of v1 sends its first DeleteObjects, and the listing after fails.
func TestDelete_AListingThatFailsAfterItsDeletesSaysHowToCheckEveryUpload(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-unlisted"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	at := time.Now().Add(-time.Hour)
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", at)
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, p := vs[0].UploadID, vs[1].UploadID
	e.interruptUpload(t, prefix, p)
	holdP := holdManifestPUT(t, e, prefix, p)
	touchFile(t, src, "c.txt", "cargoship-test 3139 c\n", at.Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	f := vs[1].UploadID
	require.Equal(t, v1, vs[1].PreviousManifestID, "f builds on v1")
	holdF := holdManifestPUT(t, e, prefix, f)
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v3 := vs[1].UploadID
	require.Empty(t, vs[1].PreviousManifestID, "v3 is a full version")

	var deleting, listed, done atomic.Bool
	frontEmulator(t, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		if isDeleteObjects(r) && !deleting.Swap(true) {
			holdP()
			holdF()
		}
		if q := r.URL.Query(); deleting.Load() && !done.Load() && q.Has("list-type") &&
			q.Get("prefix") == prefix+"/uploads/" {
			listed.Store(true)
			answerS3Error3139(w, http.StatusServiceUnavailable, "SlowDown")
			return
		}
		forward.ServeHTTP(w, r)
	})
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
	done.Store(true) // S3 lists it again
	require.True(t, listed.Load(), out)
	require.Error(t, err, "the listing after the deletes failed:\n%s", out)
	msg := err.Error()
	assert.Contains(t, msg, "couldn't confirm that no version needs what it removed: listing the uploads under "+
		prefixURL(e.bucket, prefix)+" again failed")
	assert.NotContains(t, msg, "newest version", "a fork needn't be the newest version")
	assert.Contains(t, msg, "the fence that will is planned (#3112)")

	// What it says to do, exactly as it says it: list every upload there, as
	// `aws s3 ls --recursive` does, and tell the versions from the
	// interrupted uploads by the manifests it names.
	ls := regexp.MustCompile("`aws s3 ls (s3://[^ ]+/) --recursive`").FindStringSubmatch(msg)
	require.Len(t, ls, 2, msg)
	require.Equal(t, prefixURL(e.bucket, prefix)+"/", ls[1])
	kinds := regexp.MustCompile(`uploads/<id>/ that holds (.+?) is a version, and each that holds only (.+?) is an ` +
		`interrupted upload\.`).FindStringSubmatch(msg)
	require.Len(t, kinds, 3, msg)
	names := func(list string) []string { return strings.Split(strings.ReplaceAll(list, " or ", ", "), ", ") }
	verify := regexp.MustCompile("`cargoship verify --deep ([^`]+)` on each version").FindStringSubmatch(msg)
	require.Len(t, verify, 2, msg)
	held := map[string][]string{}
	pager := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket),
		Prefix: aws.String(prefix + "/")})
	for pager.HasMorePages() {
		page, err := pager.NextPage(t.Context())
		require.NoError(t, err)
		for _, o := range page.Contents {
			id, name, ok := strings.Cut(strings.TrimPrefix(aws.ToString(o.Key), prefix+"/uploads/"), "/")
			if ok {
				held[id] = append(held[id], name)
			}
		}
	}
	var versions, interrupted []string
	for id, has := range held {
		switch {
		case slices.ContainsFunc(names(kinds[1]), func(n string) bool { return slices.Contains(has, n) }):
			versions = append(versions, id)
		case slices.ContainsFunc(names(kinds[2]), func(n string) bool { return slices.Contains(has, n) }):
			interrupted = append(interrupted, id)
		}
	}
	assert.ElementsMatch(t, []string{f, v3}, versions, "v1 is deleted")
	assert.Equal(t, []string{p}, interrupted)

	// Verifying each version finds f, which builds on v1; v3 restores.
	for _, id := range versions {
		out, err := runOut(t, NewVerifyCmd(), strings.ReplaceAll(verify[1], "<id>", id), "--deep", "--region", testRegion)
		if id == f {
			assert.Error(t, err, "f builds on v1, which is gone:\n%s", out)
		} else {
			assert.NoError(t, err, "v3 builds on nothing:\n%s", out)
		}
	}
	// And for p, which verify can't check, what it says to do: its files in
	// full, and then the delete of what it stored, once nothing of it is newer
	// than 5 minutes.
	require.Contains(t, msg, "Don't resume an interrupted upload: it may need what was removed. "+interruptedRemedy())
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	staleListingTo(t, substrateURL, nil)
	out, err = runOut(t, NewDeleteCmd(), uploadURL(e.bucket, prefix, p), "--yes", "--region", testRegion)
	require.NoError(t, err, "the delete of p removes what it stored:\n%s", out)
	assert.Empty(t, e.keysUnder(t, prefix, p))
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

// TestPrune_AKeptVersionStoredAgainDuringItsDeletesIsNamed pins #3139
// review round 3, finding 2: the check after the deletes judged only what the
// checks before them hadn't listed, by upload ID, so a version they saw that
// was stored again before the listing after, as a concurrent prune, a balance
// or a stamp stores one, was trusted as they found it. It is judged by where
// it was read from, with its ETag, so one stored again is judged again.
//
// v2 builds on v1, and v3 on v2. The prune of v1 compacts v2, and deletes
// v1's object of a.txt, which v2 replaces. v3 is stored again, naming that
// object, at the prune's first DeleteObjects.
func TestPrune_AKeptVersionStoredAgainDuringItsDeletesIsNamed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-restored"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n", "b.txt": "cargoship-test 3139 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	at := time.Now().Add(-time.Hour)
	touchFile(t, src, "a.txt", "cargoship-test 3139 a, v2's\n", at)
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b, v3's\n", at.Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	v1, v3 := vs[0], vs[2]
	i := slices.IndexFunc(v1.Files, func(f manifest.FileEntry) bool { return strings.HasSuffix(f.Path, "a.txt") })
	require.GreaterOrEqual(t, i, 0)
	oldA := v1.Files[i]
	require.NotEmpty(t, oldA.S3Key, "v1 stored a.txt as an object of its own")
	oldA.Path += ".3139"
	dataset, err := manifest.DatasetIDOf(t.Context(), v1, nil)
	require.NoError(t, err)

	published := publishAtFirstDelete(t, true, func() {
		v3.Files = append(v3.Files, oldA)
		e.storeManifest2777(t, v3)
	})
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "2", "--force", "--region", testRegion)
	require.True(t, published.Load(), "v3 was stored again during the prune:\n%s", out)
	require.Error(t, err, "v3, stored again during the prune, names v1's a.txt, which it removed:\n%s", out)
	assert.Contains(t, err.Error(), v3.UploadID+" ("+uploadURL(e.bucket, prefix, v3.UploadID)+") reads 1 object(s) "+
		"this prune removed")
	assert.NotContains(t, err.Error(), vs[1].UploadID+" (", "v2, which its checks saw as it is, isn't judged again")
}

// datedListingTo points the CLI at a proxy in front of the endpoint to whose
// listings date every object age ago, as if nothing had been written since:
// the clock delete's quiet periods are judged by, as S3's own clock is now.
func datedListingTo(t *testing.T, to string, age time.Duration) {
	t.Helper()
	target, err := url.Parse(to)
	require.NoError(t, err)
	at := []byte("<LastModified>" + time.Now().Add(-age).UTC().Format("2006-01-02T15:04:05.000Z") + "</LastModified>")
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
		body = lastModifiedRE.ReplaceAll(body, at)
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// scopedListingTo, when scoped, points the CLI at a proxy in front of the
// endpoint it is pointed at that refuses each listing outside prefix/, as S3
// refuses one to a role whose policy covers only prefix/*, and calls
// refused(true) at each of a rooted root's.
func scopedListingTo(t *testing.T, scoped bool, prefix string, refused func(bool)) {
	t.Helper()
	if !scoped {
		return
	}
	target, err := url.Parse(os.Getenv("AWS_ENDPOINT_URL"))
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if (q.Has("list-type") || r.Method == http.MethodGet && q.Has("uploads")) &&
			!strings.HasPrefix(q.Get("prefix"), prefix+"/") {
			if strings.HasPrefix(q.Get("prefix"), "/") {
				refused(true)
			}
			answerS3Error3139(w, http.StatusForbidden, "AccessDenied")
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// deleteUnder deletes from the emulator every object under root, as a
// handler may, which can't stop the test.
func deleteUnder(e *uploadEmulator, t *testing.T, root string) {
	ctx := context.Background()
	out, err := e.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket), Prefix: aws.String(root)})
	if !assert.NoError(t, err) {
		return
	}
	for _, o := range out.Contents {
		_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: o.Key})
		assert.NoError(t, err)
	}
}

// openChunk3139 starts a multipart upload at key and stores its one part, as
// a run storing a chunk does, and returns what completes it, which a handler
// may call.
func (e *uploadEmulator) openChunk3139(t *testing.T, key string) func() {
	t.Helper()
	ctx := context.Background()
	mpu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key)})
	require.NoError(t, err)
	part, err := e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		UploadId: mpu.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("cargoship-test 3139 part"))})
	require.NoError(t, err)
	return func() {
		_, err := e.s3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(e.bucket),
			Key: aws.String(key), UploadId: mpu.UploadId, MultipartUpload: &types.CompletedMultipartUpload{
				Parts: []types.CompletedPart{{ETag: part.ETag, PartNumber: aws.Int32(1)}}}})
		assert.NoError(t, err)
	}
}

// TestDelete_AnInterruptedUploadWhosePartialIsGoneOnceItChecks pins #3147
// review round 4, findings 4 and 1. An interrupted upload whose partial
// manifest is gone by the read after the deletes, with no final one stored,
// is what a delete of it, abandoned, leaves: when nothing of it is left under
// its uploads/<id>/, it restores nothing and needs nothing, so it isn't
// named. When objects of it are left, or a multipart upload in progress, as a
// resume of it still storing a chunk has (round 5), under its rooted roots
// too, or one completes between the listings, or they can't be listed, it
// can't be judged: what is left is what delete finds (round 6). What is left
// is what delete would remove, under the same role (round 7): S3's refusal
// of a listing of its rooted roots to a role whose policy covers only p/*,
// which delete goes on past, leaves nothing, and neither do the files a
// direct upload before v0.52.0 stored of it under the prefix as path.Join
// cleans it, which delete never removes. Then what the error says to do
// works, under the same role: delete takes it as an upload that saved no
// manifest, which it removes only once nothing of it is newer than
// orphanQuietPeriod, and the error named interruptedQuietPeriod.
//
// p builds on v1. Its partial manifest is held until delete of v1 sends its
// first DeleteObjects; at the first read of it after, the partial manifest,
// or all of p, is deleted.
func TestDelete_AnInterruptedUploadWhosePartialIsGoneOnceItChecks(t *testing.T) {
	for _, c := range []struct {
		name string
		// left is whether its objects are left; mpuAt is the root, "" for
		// its own uploads/<id>/ and "/" for the rooted /p/uploads/<id>/, a
		// multipart upload of it is in progress under, when mpu, which
		// completes at the first listing of those under its uploads/<id>/
		// when completes; and failList, failMPU, failRooted are whether the
		// listing of the objects, or of the multipart uploads, under its
		// uploads/<id>/, or of those under its rooted roots, fails.
		left, mpu, completes, failList, failMPU, failRooted bool
		mpuAt                                               string
		// scoped is whether the role's policy covers only p/*, so S3
		// refuses each listing outside it, the rooted roots' among them,
		// to the delete and to what the error says to do (round 7). cleaned
		// is whether the prefix has a //, and the files a direct upload
		// before v0.52.0 stored of p are under it as path.Join cleans it.
		scoped, cleaned bool
		// why is what the error says of it, or "" when it isn't named.
		why string
	}{
		{name: "nothing of it is left"},
		{name: "objects of it are left", left: true},
		{name: "what is left of it can't be listed", left: true, failList: true,
			why: "listing what is left of it failed"},
		{name: "a multipart upload of it is in progress", mpu: true,
			why: "and 0 object(s) and 1 multipart upload(s) in progress of it are left"},
		{name: "a multipart upload of it is in progress under its rooted root", mpu: true, mpuAt: "/",
			why: "and 0 object(s) and 1 multipart upload(s) in progress of it are left"},
		{name: "its multipart upload completes between the listings", mpu: true, completes: true,
			why: "and 1 object(s) and 0 multipart upload(s) in progress of it are left"},
		{name: "its multipart uploads can't be listed", failMPU: true,
			why: "listing what is left of it failed: list the multipart uploads under"},
		// Round 7: delete goes on past S3's refusal of a listing of a
		// rooted root of an upload with no manifest when nothing says a
		// release that stored there stored it, so the check does; and
		// what it says to do works under the same role.
		{name: "nothing of it is left, and a role scoped to the prefix can't list its rooted roots", scoped: true},
		{name: "objects of it are left, and a role scoped to the prefix can't list its rooted roots", left: true,
			scoped: true},
		{name: "its rooted roots' multipart uploads can't be listed", failRooted: true,
			why: "`cargoship delete` of it can't tell either, so first fix the listing (permissions, throttling)"},
		// Round 7: delete never removes what a direct upload before
		// v0.52.0 stored of it under the prefix as path.Join cleans it,
		// and no resume writes there, so it isn't left.
		{name: "nothing of it is left but a direct upload's files under the prefix as path.Join cleans it",
			cleaned: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "f4-3139-gone"
			if c.cleaned {
				prefix = "f4-3139//gone"
			}
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
			require.NoError(t, e.sync(t, src, prefix))
			touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
			require.NoError(t, e.sync(t, src, prefix))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			v1, p := vs[0].UploadID, vs[1].UploadID
			e.interruptUpload(t, prefix, p)
			root, partialKey := prefix+"/uploads/"+p+"/", manifest.UploadKey(prefix, p, manifest.PartialManifestFileNameGZ)
			publish := holdManifestPUT(t, e, prefix, p)
			complete := func() {}
			if c.mpu {
				complete = e.openChunk3139(t, c.mpuAt+root+"shard-1/chunk-a-resume-is-storing.tar.zst")
			}
			if c.cleaned {
				cleaned := cleanedUploadRoot(prefix, p)
				require.Equal(t, "f4-3139/gone/uploads/"+p+"/", cleaned)
				e.putObject(t, cleaned+"files/a.txt", "cargoship-test 3139 a, stored before v0.52.0")
			}
			var published, gone, unlisted, completed, refused atomic.Bool
			frontEmulator(t, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
				q := r.URL.Query()
				listing := q.Has("list-type") || r.Method == http.MethodGet && q.Has("uploads")
				switch {
				case c.scoped && listing && !strings.HasPrefix(q.Get("prefix"), prefix+"/"):
					if strings.HasPrefix(q.Get("prefix"), "/") {
						refused.Store(true)
					}
					answerS3Error3139(w, http.StatusForbidden, "AccessDenied")
					return
				case c.failRooted && gone.Load() && r.Method == http.MethodGet && q.Has("uploads") &&
					strings.HasPrefix(q.Get("prefix"), "/"):
					unlisted.Store(true)
					answerS3Error3139(w, http.StatusServiceUnavailable, "SlowDown")
					return
				case isDeleteObjects(r) && !published.Swap(true):
					publish()
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+partialKey) && published.Load() &&
					!gone.Swap(true):
					if c.left {
						_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{
							Bucket: aws.String(e.bucket), Key: aws.String(partialKey)})
						assert.NoError(t, err)
					} else {
						deleteUnder(e, t, root) // a delete of p, abandoned
					}
				case c.completes && gone.Load() && r.Method == http.MethodGet && q.Has("uploads") &&
					q.Get("prefix") == root && !completed.Swap(true):
					complete() // the resume's chunk is stored, between the two listings of the old order
				case gone.Load() && q.Get("prefix") == root && (c.failList && q.Has("list-type") ||
					c.failMPU && r.Method == http.MethodGet && q.Has("uploads")):
					unlisted.Store(true)
					answerS3Error3139(w, http.StatusServiceUnavailable, "SlowDown")
					return
				}
				forward.ServeHTTP(w, r)
			})

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
			require.True(t, gone.Load(), "p's partial manifest is gone by its read after the deletes:\n%s", out)
			assert.Equal(t, c.scoped, refused.Load(), "S3 refused a listing of p's rooted roots:\n%s", out)
			if !c.left && c.why == "" {
				require.NoError(t, err, "nothing of p is left, so it needs nothing:\n%s", out)
				assert.NotContains(t, out, p+" (")
				return
			}
			require.Error(t, err, out)
			msg := err.Error()
			assert.Contains(t, msg, p+" ("+uploadURL(e.bucket, prefix, p)+"), an interrupted upload: its partial "+
				"manifest is gone, and no final manifest is stored")
			if c.why != "" {
				assert.Equal(t, c.failList || c.failMPU || c.failRooted, unlisted.Load(), msg)
				assert.Equal(t, c.completes, completed.Load(), msg)
				assert.Contains(t, msg, c.why)
				return
			}

			// What it says to do: its files in full, then the delete of what is
			// left of it, once nothing of it is newer than the wait it names.
			waits := regexp.MustCompile(`once nothing of it is newer than (\d+) minutes`).FindAllStringSubmatch(msg, -1)
			require.Len(t, waits, 1, msg)
			minutes, err := strconv.Atoi(waits[0][1])
			require.NoError(t, err)
			wait := time.Duration(minutes) * time.Minute
			require.NoError(t, e.sync(t, src, prefix, "--force"))
			datedListingTo(t, substrateURL, wait-time.Minute)
			scopedListingTo(t, c.scoped, prefix, refused.Store)
			out, err = runOut(t, NewDeleteCmd(), uploadURL(e.bucket, prefix, p), "--yes", "--region", testRegion)
			require.Error(t, err, "a minute before the wait it named, delete refuses p:\n%s", out)
			assert.Contains(t, err.Error(), "it has no manifest, and an object under it was written")
			require.NotEmpty(t, e.keysUnder(t, prefix, p))
			datedListingTo(t, substrateURL, wait+30*time.Second)
			refused.Store(false)
			scopedListingTo(t, c.scoped, prefix, refused.Store)
			out, err = runOut(t, NewDeleteCmd(), uploadURL(e.bucket, prefix, p), "--yes", "--region", testRegion)
			require.NoError(t, err, "once the wait it named has passed, delete removes what is left of p:\n%s", out)
			assert.Empty(t, e.keysUnder(t, prefix, p))
			assert.Equal(t, c.scoped, refused.Load(), "S3 refused delete's listing of p's rooted roots, which it "+
				"went past:\n%s", out)
		})
	}
}

// listings3139 answers each listing as S3 does to a role whose policy covers
// only under/*, and what grant adds, and records the prefix of each it
// refuses.
type listings3139 struct {
	under    string
	mu       sync.Mutex
	prefixes []string // s3:ListBucket on each, and under it
	mpus     bool     // s3:ListBucketMultipartUploads on the bucket
	refused  []string
}

// refuses reports whether r is a listing the role may not make, and records
// its prefix when it is.
func (l *listings3139) refuses(r *http.Request) bool {
	q := r.URL.Query()
	objects, mpus := q.Has("list-type"), r.Method == http.MethodGet && q.Has("uploads")
	if !objects && !mpus {
		return false
	}
	p := q.Get("prefix")
	l.mu.Lock()
	defer l.mu.Unlock()
	granted := slices.ContainsFunc(l.prefixes, func(g string) bool { return strings.HasPrefix(p, g) })
	if strings.HasPrefix(p, l.under) || mpus && l.mpus || objects && granted {
		return false
	}
	l.refused = append(l.refused, p)
	return true
}

// grant adds s3:ListBucketMultipartUploads on the bucket, when mpus, and
// s3:ListBucket on each of prefixes, and forgets what it refused.
func (l *listings3139) grant(mpus bool, prefixes []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mpus, l.prefixes, l.refused = mpus, prefixes, nil
}

// refusedAt returns the prefix of each listing it refused.
func (l *listings3139) refusedAt() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.refused)
}

// TestDelete_WhatItSaysToAllowLetsTheDeleteItSaysToRunList pins #3147 review
// round 8. S3 refuses a listing of the rooted roots of an interrupted upload
// whose partial manifest is gone to a role whose policy covers only the
// prefix, and the upload's ID may be one a release before v0.51.0 made, so
// delete stops there, and the check names what to allow first. It named the
// rooted roots only, but under a prefix path.Join changes, delete lists the
// root the prefix cleans to as well (notStoredRoots), so a role granted what
// it named was still told "can't be told". Granted exactly what it names,
// the delete it says to run gets past every listing.
//
// p, of such an ID, saves its partial manifest at the delete of v1's first
// DeleteObjects; at the first read of it after, all of p is deleted.
func TestDelete_WhatItSaysToAllowLetsTheDeleteItSaysToRunList(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix, p = "f4-3139//old", "f4-3139-old-upload"
	require.True(t, manifest.MayPredateV051UploadID(p))
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	b, err := manifest.NewBuilder(p, "/src", e.bucket, prefix, testRegion)
	require.NoError(t, err)
	body, err := b.Finalize().ToJSONCompressed()
	require.NoError(t, err)
	partialKey := manifest.UploadKey(prefix, p, manifest.PartialManifestFileNameGZ)

	var published, gone atomic.Bool
	ls := &listings3139{under: prefix + "/"}
	frontEmulator(t, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		switch {
		case ls.refuses(r):
			answerS3Error3139(w, http.StatusForbidden, "AccessDenied")
			return
		case isDeleteObjects(r) && !published.Swap(true):
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(partialKey), Body: bytes.NewReader(body)})
			assert.NoError(t, err)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+partialKey) && published.Load() &&
			!gone.Swap(true):
			deleteUnder(e, t, prefix+"/uploads/"+p+"/")
		}
		forward.ServeHTTP(w, r)
	})
	out, err := runOut(t, NewDeleteCmd(), uploadURL(e.bucket, prefix, vs[0].UploadID), "--yes", "--region", testRegion)
	require.True(t, gone.Load(), "p's partial manifest is gone by its read after the deletes:\n%s", out)
	require.Error(t, err, out)
	msg := err.Error()
	assert.True(t, slices.ContainsFunc(ls.refusedAt(), func(at string) bool { return strings.HasPrefix(at, "/") }),
		"S3 refused a listing of p's rooted roots: %v", ls.refusedAt())
	assert.Contains(t, msg, p+" ("+uploadURL(e.bucket, prefix, p)+"), an interrupted upload: its partial manifest "+
		"is gone, and no final manifest is stored")
	grants := regexp.MustCompile("`cargoship delete` of it can't tell either, so first allow it " +
		`s3:ListBucketMultipartUploads on the bucket (\S+), and s3:ListBucket on each of the prefixes (.+?), which ` +
		"it lists").FindStringSubmatch(msg)
	require.Len(t, grants, 3, msg)
	require.Equal(t, e.bucket, grants[1])
	assert.Contains(t, msg, "`cargoship delete` of its URL removes what is left of it")

	// Granted exactly what it names, the delete it says to run lists every
	// root it lists, and finds nothing of p.
	ls.grant(true, strings.Split(grants[2], ", "))
	out, err = runOut(t, NewDeleteCmd(), uploadURL(e.bucket, prefix, p), "--yes", "--region", testRegion)
	assert.Empty(t, ls.refusedAt(), "every listing of the delete is one the grants named:\n%s", out)
	require.Error(t, err, "nothing of p is stored:\n%s", out)
	assert.Contains(t, err.Error(), "nothing else is stored under its uploads/"+p+"/; check the upload ID and the prefix")
	assert.NotContains(t, err.Error(), "can't be told")
}

// TestDelete_ADependentItWasAllowedToStrandIsntNamedOnceItChanges pins #3147
// review round 4, finding 2: a delete with --allow-dependents exited 1
// naming a dependent the user let it strand, once that one's manifest
// changed, as a running interrupted upload saves its partial manifest every
// 30 seconds. The check doesn't judge one again.
//
// p, an interrupted upload, builds on v1. Its run saves its partial manifest
// again at the delete of v1's first DeleteObjects.
func TestDelete_ADependentItWasAllowedToStrandIsntNamedOnceItChanges(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-allowed"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, m := vs[0].UploadID, vs[1]
	p := m.UploadID
	e.interruptUpload(t, prefix, p)
	published := publishAtFirstDelete(t, true, func() {
		saved := m.Files[0]
		saved.Path += ".3139"
		m.Files = append(m.Files, saved)
		body, err := m.ToJSONCompressed()
		assert.NoError(t, err)
		_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.UploadKey(prefix, p, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(body)})
		assert.NoError(t, err)
	})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.True(t, published.Load(), "p's partial manifest was saved again during the delete:\n%s", out)
	require.NoError(t, err, "p, which --allow-dependents let it strand, isn't named:\n%s", out)
	assert.Contains(t, out, "Deletion complete!")
	assert.NotContains(t, e.keys(t, prefix), manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ), "v1 is deleted")
}

// TestDelete_AnErrorThatNamesSomeAndCouldntJudgeOthersSaysWhichItJudged
// pins #3147 review round 4, finding 3: one error said that none of the
// others needs what the delete removed, and then named one it couldn't
// judge. It speaks only of the others it could judge.
//
// v2 builds on v1; its manifest PUT is held, and junk is stored at another
// upload's manifest key, at the delete of v1's first DeleteObjects.
func TestDelete_AnErrorThatNamesSomeAndCouldntJudgeOthersSaysWhichItJudged(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-both"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0].UploadID, vs[1].UploadID
	const other = "20261230-0123456789abcdef"
	publish := holdManifestPUT(t, e, prefix, v2)
	published := publishAtFirstDelete(t, true, func() {
		publish()
		e.putObject(t, manifest.UploadKey(prefix, other, manifest.ManifestFileNameGZ), "cargoship-test 3139 not a manifest")
	})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes", "--region", testRegion)
	require.True(t, published.Load(), out)
	require.Error(t, err, out)
	msg := err.Error()
	assert.Contains(t, msg, v2+" ("+uploadURL(e.bucket, prefix, v2)+") builds on upload "+v1)
	assert.Contains(t, msg, "couldn't confirm that no version needs what it removed: 1 upload(s) under")
	assert.Contains(t, msg, other)
	assert.Contains(t, msg, "Of the others this check listed and could judge, none")
	assert.NotContains(t, msg, "Of the others this check listed, none", "it couldn't judge them all")
}
