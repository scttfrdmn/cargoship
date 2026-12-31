package cmd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #2880 review, round 4: a run whose version a check refused, that couldn't
// delete what it stored, and then couldn't list or record it, left its
// reservation with a resume as the way on. Its local resume state was marked
// refused, or removed, so the resume it named refused too.

// deniedRoot is a client of an S3 endpoint whose bucket b holds one object
// under p/uploads/upload-11/. It answers every delete with AccessDenied, as
// under a policy without s3:DeleteObject, and every listing with the object,
// or, when list is false, with AccessDenied too. It holds no final manifest
// of the upload, and answers a HEAD of one with head: a 404, as for a role
// with s3:ListBucket, or a 403, as S3 answers one of a missing key to a role
// without it, which can't tell that none is stored (#3137).
func deniedRoot(t *testing.T, list bool, head int) *s3.Client {
	t.Helper()
	const key = "p/uploads/upload-11/chunk-0001.tar.zst"
	denied := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
			`<Message>cargoship-test 2880 denied</Message></Error>`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(head)
		case r.Method == http.MethodDelete || r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			denied(w)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type") && !list:
			denied(w)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			contents := ""
			if strings.HasPrefix(key, r.URL.Query().Get("prefix")) {
				contents = "<Contents><Key>" + key + "</Key><Size>1048576</Size><StorageClass>STANDARD</StorageClass></Contents>"
			}
			w.Header().Set("Content-Type", "application/xml")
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
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })
}

// TestRefusedRuns_LeaveNoResumeAsTheWayOn checks, #3155 review, round 3,
// item E, every branch of a refused run that keeps or deletes what its
// upload stored: the error and the reservation the run leaves give the same
// way on (sameWayOn), the resume, or the delete's dry run, and the
// reservation says why no resume is it (want).
func TestRefusedRuns_LeaveNoResumeAsTheWayOn(t *testing.T) {
	changed := &parentChangedError{uploadID: "upload-10", what: "changed"}
	state := &resume.UploadState{UploadID: "upload-11", Bucket: "b", Prefix: "p"}
	resumed := parentRole{resumed: "upload-11", again: "`cargoship resume upload-11`"} // as `cargoship resume` says it
	type refuse func(ctx context.Context, client *s3.Client, record func([]rootObject) bool, hold *cost.BudgetHold) error
	incremental := func(role parentRole, errs ...error) refuse {
		return func(ctx context.Context, client *s3.Client, record func([]rootObject) bool, hold *cost.BudgetHold) error {
			s := state
			if role.resumed == "" {
				s = nil
			}
			return refusedRun(ctx, client, "b", "p", "upload-11", errs, role, s, record, hold)
		}
	}
	const (
		wantResume  = "the resume"          // the reservation names the resume, as the error does
		wantRefused = "a refused version"   // a check refused the version, so no resume may complete it
		wantRemoved = "no resume state now" // the upload has no local resume state for a resume to take up
	)
	for name, tc := range map[string]struct {
		list       bool // whether S3 lists what the run left
		head       int  // S3's answer to a HEAD of the upload's final manifest; 0 for 404
		refuse     refuse
		want       string // what the reservation says of a resume
		saved      bool   // whether the upload has a local resume state
		unmarkable bool   // whether that state can't be marked refused
	}{
		"an --incremental whose leftovers' record fails": {list: true, refuse: incremental(parentRole{}, changed),
			want: wantRefused},
		// #3155 review, round 2: with no final manifest of it stored, a
		// delete that is refused, and leftovers that can't be listed.
		"an --incremental whose leftovers can't be listed": {refuse: incremental(parentRole{}, changed), want: wantRefused},
		// #3155 review, round 3, item D1: S3 refuses the HEAD of its final
		// manifest, so nothing is deleted, and its local state is marked
		// refused, so the reservation is too, as #2880 review, round 4 has
		// it: the delete's dry run is the way on.
		"a resume whose final manifest can't be told": {head: http.StatusForbidden, saved: true, want: wantRefused,
			refuse: incremental(resumed, changed)},
		"a resume whose final manifest can't be told, and whose state can't be marked refused": {
			head: http.StatusForbidden, saved: true, unmarkable: true, want: wantRefused, refuse: incremental(resumed, changed)},
		// Item D2: with no local state, a resume is no way on.
		"an --incremental whose final manifest can't be told": {head: http.StatusForbidden, want: wantRemoved,
			refuse: incremental(parentRole{}, changed)},
		"an --incremental kept over another run's final manifest": {head: http.StatusOK, want: wantRemoved,
			refuse: incremental(parentRole{}, changed)},
		// The resume finds the upload completed, which another run did.
		"a resume kept over another run's final manifest": {head: http.StatusOK, saved: true, want: wantResume,
			refuse: incremental(resumed, changed)},
		"a sync whose leftovers' record fails": {list: true, want: wantRefused,
			refuse: func(ctx context.Context, client *s3.Client, record func([]rootObject) bool, hold *cost.BudgetHold) error {
				return refusedVersion(ctx, client, "b", "p", "upload-11", []error{changed}, record, hold)
			}},
		"a resume of a ghostship cycle whose leftovers' record fails": {list: true, want: wantRefused,
			refuse: incremental(parentRole{resumed: "upload-11", cycle: resume.CycleGhostship}, changed)},
		"a resume whose version number another upload took": {list: true, want: wantRefused,
			refuse: incremental(resumed, &versionTakenError{uploadID: "upload-11", datasetID: "d",
				ordinal: 2, taken: &manifest.Manifest{UploadID: "upload-12", VersionOrdinal: 2}})},
		"a resume whose version number couldn't be checked": {list: true, want: wantResume,
			refuse: incremental(resumed, &versionUncheckedError{uploadID: "upload-11", datasetID: "d", ordinal: 2,
				why: "the listing failed", err: errors.New("cargoship-test 2880 SlowDown"), role: resumed})},
		// A check that couldn't run found no change, so the resume keeps its
		// state, unmarked, and can run again (#1625 review): a resume is the
		// way on there.
		"a resume whose check couldn't run": {list: true, want: wantResume,
			refuse: incremental(resumed, &parentChangedError{uploadID: "upload-10",
				what: "couldn't be checked", err: errors.New("cargoship-test 2880 SlowDown")})},
	} {
		t.Run(name, func(t *testing.T) {
			store, load := sharedCeiling(t)
			t.Setenv("USERPROFILE", os.Getenv("HOME")) // this case's own state directory on Windows too
			if tc.saved {
				require.NoError(t, resume.SaveState(state))
			}
			if tc.unmarkable {
				unmarkableState(t)
			}
			head := cmp.Or(tc.head, http.StatusNotFound)
			ctx := context.Background()
			mgr := gateManager(t, store)
			hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			nameBudgetHold(io.Discard, hold, "upload-11")
			ranBudgetHold(io.Discard, hold, storedRun, "")
			budgets, err := os.ReadFile(store)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(store, []byte("{not json"), 0o600)) // the record fails, retried too
			record := heldRecorder(ctx, io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD",
				region: "us-east-1", uploadID: "upload-11", location: "s3://b/p", hold: hold})
			refused := tc.refuse(ctx, deniedRoot(t, tc.list, head), record, hold)
			require.Error(t, refused)
			var warn bytes.Buffer
			endBudgetHold(&warn, hold)
			assert.Equal(t, []string{"upload-11"}, heldUploads(t, store), "no record counts what it left, so it stays")
			require.NoError(t, os.WriteFile(store, budgets, 0o600))
			_, gated := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
			require.Error(t, gated, "what it left is counted")
			sameWayOn(t, refused, warn.String(), gated.Error())
			switch tc.want {
			case wantResume:
				assert.Contains(t, warn.String(), "`cargoship resume upload-11`")
				assert.Contains(t, gated.Error(), "`cargoship resume upload-11` there")
				return
			case wantRemoved:
				assert.Contains(t, warn.String(), "Its failure's cleanup removed its resume state, so no resume can "+
					"finish it. "+ownDeleteWaysFor("s3://b/p", "upload-11"))
				assert.Contains(t, gated.Error(), "its cleanup removed its resume state, so no resume can finish it")
				assert.NotContains(t, warn.String(), "cargoship resume")
				assert.NotContains(t, gated.Error(), "cargoship resume")
				return
			}
			assert.Contains(t, warn.String(), "A check refused its version, so no resume may complete it. "+
				ownDeleteWaysFor("s3://b/p", "upload-11")) // #3067
			assert.NotContains(t, warn.String(), "cargoship resume")
			data, err := os.ReadFile(filepath.Join(filepath.Dir(store), "budgets.reservations.json"))
			require.NoError(t, err)
			assert.Contains(t, string(data), `"refused": true`, "so another gate's refusal says so too")
			assert.Contains(t, gated.Error(), "a check refused its version, so no resume may complete it. To delete what it "+
				"stored, first check that it is your stopped run's")
			assert.Contains(t, gated.Error(), "For one that didn't complete, delete what it lists "+
				deleteRestFor("s3://b/p/uploads/upload-11", "upload-11"))
			assert.NotContains(t, gated.Error(), "cargoship resume")
		})
	}
}

// unmarkableState makes the local resume state directory under HOME read
// only, so its states can be read but not saved again, and resume.MarkRefused
// fails. It skips the test where a mode doesn't keep a process from writing:
// on Windows, and as root.
func unmarkableState(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a read-only mode doesn't keep this process from writing the directory")
	}
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}
