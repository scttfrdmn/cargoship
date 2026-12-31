package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #2880 review, round 8: a refused run's delete of what a listing found, or
// its record of it, released the run's reservation though the run sent a
// write S3 never answered as stored. S3 may store such a write after the
// listing and the delete (#1628), and it was then in S3 with no record and
// no reservation.

// unansweredRun is the result of a run that stored data and sent a write S3
// never answered as stored.
var unansweredRun = &pipeline.Result{StoredData: true, SentUnanswered: true}

// deletingRoot is a client of an S3 endpoint whose bucket b holds one
// object under p/uploads/upload-11/, or none when held is false. A delete
// removes it, and a listing after that finds nothing. It holds no final
// manifest of the upload: a HEAD of one is a 404, as for a role with
// s3:ListBucket, so a refused run's delete goes ahead (#3137).
func deletingRoot(t *testing.T, held bool) *s3.Client {
	t.Helper()
	const key = "p/uploads/upload-11/chunk-0001.tar.zst"
	var gone atomic.Bool
	gone.Store(!held)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			_, _ = io.Copy(io.Discard, r.Body)
			gone.Store(true)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Deleted><Key>`+key+`</Key></Deleted></DeleteResult>`)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			contents := ""
			if !gone.Load() && strings.HasPrefix(key, r.URL.Query().Get("prefix")) {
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
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })
}

func TestRefusedRuns_KeepTheReservationOfAWriteS3NeverAnswered(t *testing.T) {
	changed := &parentChangedError{uploadID: "upload-10", what: "changed"}
	type refuse func(ctx context.Context, hold *cost.BudgetHold, record func([]rootObject) bool) error
	for name, tc := range map[string]struct {
		refuse refuse
		said   bool // whether the refusal says the objects were deleted
		wayOn  bool // whether its error names the way on its reservation names (#3155 review, round 3, item E)
	}{
		"a sync whose delete removed what it stored": {said: true, wayOn: true,
			refuse: func(ctx context.Context, hold *cost.BudgetHold, record func([]rootObject) bool) error {
				return refusedVersion(ctx, deletingRoot(t, true), "b", "p", "upload-11", []error{changed}, record, hold)
			}},
		"an --incremental whose delete removed what it stored": {said: true, wayOn: true,
			refuse: func(ctx context.Context, hold *cost.BudgetHold, record func([]rootObject) bool) error {
				return refusedRun(ctx, deletingRoot(t, true), "b", "p", "upload-11", []error{changed}, parentRole{}, nil,
					record, hold)
			}},
		"a sync whose delete failed, with nothing listed after": {wayOn: true,
			refuse: func(ctx context.Context, hold *cost.BudgetHold, record func([]rootObject) bool) error {
				return refusedVersion(ctx, deniedEmptyRoot(t), "b", "p", "upload-11", []error{changed}, record, hold)
			}},
		"a sync whose leftovers' record counts what a listing found": {wayOn: true,
			refuse: func(ctx context.Context, hold *cost.BudgetHold, record func([]rootObject) bool) error {
				return refusedVersion(ctx, deniedRoot(t, true, http.StatusNotFound), "b", "p", "upload-11", []error{changed}, record, hold)
			}},
		"a resume of a ghostship cycle that found nothing left": {
			refuse: func(ctx context.Context, hold *cost.BudgetHold, record func([]rootObject) bool) error {
				return refusedRun(ctx, deletingRoot(t, false), "b", "p", "upload-11", []error{changed},
					parentRole{resumed: "upload-11", cycle: resume.CycleGhostship},
					&resume.UploadState{UploadID: "upload-11", Bucket: "b", Prefix: "p"}, record, hold)
			}},
		"a ghostship cycle that found nothing left": {
			refuse: func(ctx context.Context, hold *cost.BudgetHold, _ func([]rootObject) bool) error {
				return refusedCycleVersion(ctx, syncRunParams{s3Client: deletingRoot(t, false), bucket: "b", prefix: "p",
					hold: hold}, "upload-11", time.Time{}, []error{changed})
			}},
	} {
		for _, run := range []struct {
			name   string
			result *pipeline.Result
			left   bool
		}{
			{"S3 answered each write", storedRun, false},
			{"a write went unanswered", unansweredRun, true},
		} {
			t.Run(name+"/"+run.name, func(t *testing.T) {
				store, load := sharedCeiling(t)
				ctx := context.Background()
				mgr := gateManager(t, store)
				hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
				require.NoError(t, err)
				nameBudgetHold(io.Discard, hold, "upload-11")
				ranBudgetHold(io.Discard, hold, run.result, "")
				record := heldRecorder(ctx, io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD",
					region: "us-east-1", uploadID: "upload-11", location: "s3://b/p", hold: hold})
				refused := tc.refuse(ctx, hold, record)
				require.Error(t, refused)
				var warn strings.Builder
				endBudgetHold(&warn, hold)
				if !run.left {
					assert.Empty(t, heldUploads(t, store), "nothing it sent is left uncounted, so it goes")
					assert.NotContains(t, refused.Error(), "never answered")
					return
				}
				assert.Equal(t, []string{"upload-11"}, heldUploads(t, store),
					"S3 may store the write it never answered after the listing, so it stays")
				assert.Contains(t, warn.String(), "so its budget reservation stays")
				if tc.said {
					assert.Contains(t, refused.Error(), "were deleted, but S3 never answered a write it sent, which it may "+
						"store after the delete, so its budget reservation stays")
				}
				if tc.wayOn {
					dryRun := cost.CheckUploadCommand("s3://b/p", "upload-11")
					assert.Contains(t, warn.String(), dryRun, "the reservation names the delete's dry run")
					assert.Contains(t, refused.Error(), dryRun, "and so does the error (#3155 review, round 3)")
				}
			})
		}
	}
}

// deniedEmptyRoot is a client of an S3 endpoint that answers every delete
// with AccessDenied and lists nothing under p/uploads/upload-11/ but one
// object, the first time, for the delete's own listing.
func deniedEmptyRoot(t *testing.T) *s3.Client {
	t.Helper()
	const key = "p/uploads/upload-11/chunk-0001.tar.zst"
	var listed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
				`<Message>cargoship-test 2880 denied</Message></Error>`)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			contents := ""
			if strings.HasPrefix(key, r.URL.Query().Get("prefix")) && listed.Add(1) == 1 {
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
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })
}
