package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// keptRoot is a client of an S3 endpoint whose bucket b holds one object
// that upload upload-11 stored, p/uploads/upload-11/chunk-0001.tar.zst. A
// HEAD of a key in heads gets its status, and of any other key a 404, as for
// a role with s3:ListBucket. Its listings list the object, and it counts the
// keys it is asked to delete, and deletes them.
func keptRoot(t *testing.T, heads map[string]int) (*s3.Client, *atomic.Int32) {
	t.Helper()
	const key = "p/uploads/upload-11/chunk-0001.tar.zst"
	var deleted atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodHead:
			status, ok := heads[strings.TrimPrefix(r.URL.Path, "/b/")]
			if !ok {
				status = http.StatusNotFound
			}
			w.WriteHeader(status)
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			body, _ := io.ReadAll(r.Body)
			deleted.Add(int32(strings.Count(string(body), "<Key>")))
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Deleted><Key>`+key+`</Key></Deleted></DeleteResult>`)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			contents := ""
			if deleted.Load() == 0 && strings.HasPrefix(key, r.URL.Query().Get("prefix")) {
				contents = "<Contents><Key>" + key + "</Key><Size>1048576</Size><StorageClass>STANDARD</StorageClass></Contents>"
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>b</Name>`+
				`<IsTruncated>false</IsTruncated>`+contents+`</ListBucketResult>`)
		default:
			http.Error(w, "the test endpoint doesn't serve "+r.Method, http.StatusNotImplemented)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 }), &deleted
}

// keptRefusal is a refused run of upload upload-11, an incremental version
// on upload-10 that a check refused, through refusedRun, with a budget hold
// left by a run whose result is result, its location s3://b/p. It returns
// the warning the hold leaves as the run ends, a later gate's refusal, which
// counts the reservation the hold leaves, and the refusal; no warning or
// refusal ("") once a record replaced the reservation.
func keptRefusal(t *testing.T, client *s3.Client, role parentRole, state *resume.UploadState,
	result *pipeline.Result) (warn, gated string, refused error) {
	t.Helper()
	store, load := sharedCeiling(t)
	t.Setenv("USERPROFILE", os.Getenv("HOME")) // this test's own state directory on Windows too
	if state != nil {
		require.NoError(t, resume.SaveState(state))
	}
	ctx := context.Background()
	mgr := gateManager(t, store)
	hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, "upload-11")
	ranBudgetHold(io.Discard, hold, result, "s3://b/p")
	record := heldRecorder(ctx, io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD",
		region: "us-east-1", uploadID: "upload-11", location: "s3://b/p", hold: hold})
	refused = refusedRun(ctx, client, "b", "p", "upload-11", []error{&parentChangedError{uploadID: "upload-10",
		what: "was deleted"}}, role, state, record, hold)
	require.Error(t, refused)
	var w bytes.Buffer
	endBudgetHold(&w, hold)
	if w.Len() == 0 {
		return "", "", refused // a record replaced the reservation
	}
	_, g := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.Error(t, g, "the reservation the refused run leaves is counted")
	return w.String(), g.Error(), refused
}

// sameWayOn checks #3155 review round 2's rule for a refused run: its error
// and the reservation it leaves (warn, and gated, a later gate's refusal)
// give the same way on: both upload-11's resume, or neither, and then both
// the delete's dry run of it. The clause a mark of the state that failed
// adds (markRefused) names the resume as what isn't refused, not as a way
// on, so it isn't read as naming it.
func sameWayOn(t *testing.T, refused error, warn, gated string) {
	t.Helper()
	resumeCmd := "`cargoship resume upload-11`"
	said := refused.Error()
	if i := strings.Index(said, "couldn't be marked refused"); i >= 0 {
		said = said[:i]
	}
	named := strings.Contains(said, resumeCmd)
	assert.Equal(t, named, strings.Contains(warn, resumeCmd), "the error and the reservation's warning give the "+
		"same way on\nerror: %v\nwarning: %s", refused, warn)
	assert.Equal(t, named, strings.Contains(gated, resumeCmd+" there"), "and a later gate's refusal: %s", gated)
	if named {
		return
	}
	dryRun := cost.CheckUploadCommand("s3://b/p", "upload-11")
	assert.Contains(t, refused.Error(), dryRun, "the error names the delete's dry run, as the reservation does")
	assert.Contains(t, warn, dryRun)
}

// TestRefusedIncremental_KeptForAnotherRunLeavesTheResumeTheWayOn pins
// #3155 review, round 2, finding 1: refusedIncremental marked the run's
// budget hold refused before it found the final manifest another run of
// upload X wrote, R1's, which completed X while this run, R2, a resume of
// X, ran. Nothing was deleted, and the error named the resume, but the
// reservation the hold left said that no resume may complete X, and to
// delete what the dry run lists: R1's complete upload. The hold is left as
// it is now, so the reservation names the resume the error names.
func TestRefusedIncremental_KeptForAnotherRunLeavesTheResumeTheWayOn(t *testing.T) {
	client, deleted := keptRoot(t, map[string]int{"p/uploads/upload-11/manifest.json.gz": http.StatusOK})
	warn, gated, refused := keptRefusal(t, client, parentRole{resumed: "upload-11"},
		&resume.UploadState{UploadID: "upload-11", Bucket: "b", Prefix: "p"}, storedRun)

	assert.Zero(t, deleted.Load(), "R1's upload must not be deleted")
	assert.ErrorContains(t, refused, "Nothing was deleted: a final manifest of upload upload-11 is stored")
	assert.NotContains(t, refused.Error(), "cargoship delete", "the error advises no delete of R1's upload")
	for name, said := range map[string]string{"the warning": warn, "a later gate's refusal": gated} {
		assert.NotContains(t, strings.ToLower(said), "a check refused its version", "%s mustn't say that no "+
			"resume may complete upload X, and that its dry run's list is to delete: %s", name, said)
	}
	sameWayOn(t, refused, warn, gated)
}

// TestRefusedIncremental_FindsAnUncompressedLegacyManifest pins #3155
// review, round 2, finding 3: the check before refusedIncremental's delete
// HEADed only the compressed names at the current location. A final
// manifest stored only uncompressed, at the legacy location (p//uploads/),
// as a resume's check of a completed upload finds it, was missed, and
// everything under the upload was deleted.
func TestRefusedIncremental_FindsAnUncompressedLegacyManifest(t *testing.T) {
	client, deleted := keptRoot(t, map[string]int{"p//uploads/upload-11/manifest.json": http.StatusOK})
	_, _, refused := keptRefusal(t, client, parentRole{resumed: "upload-11"},
		&resume.UploadState{UploadID: "upload-11", Bucket: "b", Prefix: "p"}, storedRun)
	assert.Zero(t, deleted.Load(), "nothing may be deleted while a final manifest of the upload is stored")
	assert.ErrorContains(t, refused, "s3://b/p//uploads/upload-11/manifest.json")
}

// TestRefusedIncremental_ThatCantTellClaimsNoStateItHasnt pins #3155
// review, round 2, finding 6: refusedIncremental's check that couldn't tell
// said the upload's local resume state was kept, and named `cargoship
// resume`, with no state to resume. A fresh `upload --incremental`'s cleanup
// found no final manifest, deleted what it had stored, and removed its
// state, and then the check here was answered 503 SlowDown. It says what is
// left and gives the delete's dry run, as the reservation does.
func TestRefusedIncremental_ThatCantTellClaimsNoStateItHasnt(t *testing.T) {
	client, deleted := keptRoot(t, map[string]int{"p/uploads/upload-11/manifest.json.gz": http.StatusServiceUnavailable})
	warn, gated, refused := keptRefusal(t, client, parentRole{}, nil,
		&pipeline.Result{StoredData: true, ResumeStateRemoved: true})

	assert.Zero(t, deleted.Load())
	assert.ErrorContains(t, refused, "can't be told")
	assert.NotContains(t, refused.Error(), "local resume state is kept", "the upload has no local resume state")
	assert.NotContains(t, refused.Error(), "`cargoship resume upload-11`")
	assert.ErrorContains(t, refused, "wait until S3 answers")
	assert.ErrorContains(t, refused, "s3://b/p/uploads/upload-11", "it says where what is left is")
	if warn != "" { // round 3, item D3: a record counts what it keeps, and replaces the reservation
		sameWayOn(t, refused, warn, gated)
	}
}

// TestRefusedIncremental_ThatCantTellCountsWhatItKeeps pins #3155 review,
// round 3, item D3: refusedIncremental's check that couldn't tell whether a
// final manifest of the upload is stored kept what the upload stored, and
// recorded none of it, though the delete it skipped is what released the
// budget's count of it. What it keeps is listed and recorded now, as a
// delete that fails records what it leaves (leftCounted), so the record
// counts it and replaces the reservation.
func TestRefusedIncremental_ThatCantTellCountsWhatItKeeps(t *testing.T) {
	client, deleted := keptRoot(t, map[string]int{"p/uploads/upload-11/manifest.json.gz": http.StatusServiceUnavailable})
	store, load := sharedCeiling(t)
	t.Setenv("USERPROFILE", os.Getenv("HOME")) // this test's own state directory on Windows too
	state := &resume.UploadState{UploadID: "upload-11", Bucket: "b", Prefix: "p"}
	require.NoError(t, resume.SaveState(state))
	ctx := context.Background()
	mgr := gateManager(t, store)
	hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, "upload-11")
	ranBudgetHold(io.Discard, hold, storedRun, "s3://b/p")
	record := heldRecorder(ctx, io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD",
		region: "us-east-1", uploadID: "upload-11", location: "s3://b/p", hold: hold})
	refused := refusedRun(ctx, client, "b", "p", "upload-11", []error{&parentChangedError{uploadID: "upload-10",
		what: "was deleted"}}, parentRole{resumed: "upload-11"}, state, record, hold)
	require.Error(t, refused)
	var warn bytes.Buffer
	endBudgetHold(&warn, hold)

	assert.Zero(t, deleted.Load(), "nothing is deleted while whether a final manifest is stored can't be told")
	assert.ErrorContains(t, refused, "can't be told")
	assert.ErrorContains(t, refused, "which the budget counts", "it says the budget counts what it keeps")
	assert.True(t, ledgerRecords(io.Discard, gateManager(t, store), "upload-11"), "a record counts what it keeps")
	assert.Empty(t, heldUploads(t, store), "the record replaces the reservation")
	assert.Empty(t, warn.String(), "no reservation is left to warn of")
}
