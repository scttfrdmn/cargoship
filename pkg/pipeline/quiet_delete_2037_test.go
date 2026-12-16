package pipeline

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// notConfirmed is how a key an empty answer doesn't confirm, and a HEAD
// finds still stored, is said (manifest.DeleteConfirmed).
const notConfirmed = "NotConfirmed: the answer to its DeleteObjects doesn't list it as deleted, and it is still stored, " +
	"so its delete isn't confirmed"

// TestDeleteReplaced_BooksNoCloseAnEmptyAnswerDoesntConfirm pins #2061 and
// #2037 for the delete of what a resume replaced. It sent a Quiet
// DeleteObjects, whose answer lists only the keys S3 couldn't delete, so a
// store that answered 200 with an empty body, and deleted nothing (#2015's
// shape), had each key read as deleted: "🧹 Deleted N stored objects", and
// each one's early deletion booked in the budget ledger (#2049), of objects
// still stored and billed. Each key's result is asked for now: one the
// answer doesn't list as deleted, which a HEAD finds still stored, is booked
// as left, not deleted, and said, with that it may still be stored and
// billed.
func TestDeleteReplaced_BooksNoCloseAnEmptyAnswerDoesntConfirm(t *testing.T) {
	store := &replacedStore{empty: true, held: map[string]types.ObjectStorageClass{
		"p/" + replacedChunk3: types.ObjectStorageClassGlacierIr, "p/" + replacedChunk4: types.ObjectStorageClassGlacierIr}}
	p := replacedPipeline(t, store, "p", "GLACIER_IR", map[string]int64{replacedChunk3: 4096, replacedChunk4: 512})
	p.config.Quiet = false
	var stdout string
	stderr := captureStderr(t, func() { stdout = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
	t.Log(stderr)
	assert.Empty(t, p.replacedDeleted, "no deletion is booked")
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassGlacierIr: {Bytes: 4608, Stored: 4608, Objects: 2,
		Estimated: true}}, p.undeleted, "each is counted left, at its files' bytes: no entry proves its size (#1702)")
	assert.NotContains(t, stdout, "🧹")
	for _, k := range []string{replacedChunk3, replacedChunk4} {
		assert.Contains(t, stderr, "⚠️  Could not delete s3://b/p/"+k+", a stored chunk this resume left out of the manifest: "+notConfirmed)
	}
	assert.Equal(t, 2, strings.Count(stderr, "it may still be stored and billed"))
}

// TestSweepObjects_BooksNoCloseAnEmptyAnswerDoesntConfirm pins #2061 and
// #2037 for the sweep of what a stopped run left (#2043): its Quiet
// DeleteObjects read an empty 200 as every object deleted, and booked each
// one swept, early deletion included. Each one the answer doesn't confirm,
// which a HEAD finds still stored, is booked as left now, and said.
func TestSweepObjects_BooksNoCloseAnEmptyAnswerDoesntConfirm(t *testing.T) {
	started := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	glacier := object("p/uploads/u/shard-1/chunk-998.tar.zst", 20, before)
	glacier.StorageClass = types.ObjectStorageClassGlacierIr
	f := &fakeSweep{empty: true, objects: []types.Object{object("p/uploads/u/shard-0/chunk-999.tar.zst", 10, before), glacier}}
	p := sweepPipeline(started)
	p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
	stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
	t.Log(stderr)
	assert.Zero(t, p.swept, "nothing is booked swept")
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10},
		types.StorageClassGlacierIr: {Objects: 1, Bytes: 20, Stored: 20}}, p.undeleted,
		"each is counted left, in its class, at the size S3 lists it at (#1702)")
	for _, k := range []string{"p/uploads/u/shard-0/chunk-999.tar.zst", "p/uploads/u/shard-1/chunk-998.tar.zst"} {
		assert.Contains(t, stderr, "⚠️  Could not delete s3://b/"+k+", which a stopped run stored and no manifest names: "+
			notConfirmed)
	}
	assert.Equal(t, 2, strings.Count(stderr, "It may still be stored and billed"))
}

// emptyAnswerStore is an S3 endpoint that holds held, lists it, answers
// each DeleteObjects 200 with an empty body and deletes nothing (#2015's
// shape), and answers a HEAD of a key it holds 200 and of any other 404.
func emptyAnswerStore(t *testing.T, held []string) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodHead:
			if !slices.Contains(held, strings.TrimPrefix(r.URL.Path, "/b/")) {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			var b strings.Builder
			b.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated>`)
			for _, k := range held {
				fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>1</Size></Contents>", k)
			}
			b.WriteString(`</ListBucketResult>`)
			_, _ = io.WriteString(w, b.String())
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`)
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// TestCleanupPartialUpload_CountsNothingAnEmptyAnswerDoesntConfirm pins
// #2037 for a failed upload's cleanup. Its Quiet DeleteObjects read an
// empty 200 as every key deleted: "✅ Cleanup complete: N objects deleted",
// and no error, of chunks still stored and billed, with no manifest to find
// them by. A key the answer doesn't list as deleted is HEADed now: one S3
// doesn't hold, as a chunk whose PUT never landed or a partial manifest
// never saved, is gone; one still stored is left, said, and returned.
func TestCleanupPartialUpload_CountsNothingAnEmptyAnswerDoesntConfirm(t *testing.T) {
	held := []string{"p/uploads/u/shard-0/chunk-1.tar.zst", "p/uploads/u/shard-1/chunk-2.tar.zst"}
	p := &Pipeline{config: &PipelineConfig{S3Client: emptyAnswerStore(t, held), S3Bucket: "b", S3Prefix: "p", UploadID: "u",
		UseRealS3: true, CleanupOnFailure: true},
		uploadedKeys: []string{"uploads/u/shard-0/chunk-1.tar.zst", "uploads/u/shard-1/chunk-2.tar.zst",
			"uploads/u/shard-2/chunk-3.tar.zst"}} // chunk-3's PUT never landed
	var err error
	var out string
	// #2420: the cleanup's warnings are on stderr, its progress on stdout.
	warn := captureStderr(t, func() {
		out = captureStdout2004(t, func() { err = p.cleanupPartialUpload(context.Background()) })
	})
	t.Log(out, warn)
	var ci *CleanupIncompleteError
	require.ErrorAs(t, err, &ci)
	assert.Equal(t, 2, ci.Total, "the objects S3 held")
	assert.Zero(t, ci.Deleted)
	assert.Zero(t, ci.Unlisted)
	got := map[string]string{}
	for _, f := range ci.Failed {
		got[f.Key] = f.Code
	}
	assert.Equal(t, map[string]string{held[0]: manifest.NotConfirmed, held[1]: manifest.NotConfirmed}, got,
		"what S3 still holds is left; chunk-3 and the partial manifest, which it never held, are gone")
	assert.NotContains(t, out, "Cleanup complete")
	for _, k := range held {
		assert.Contains(t, warn, "⚠️  Could not delete s3://b/"+k+": "+notConfirmed+". It may still be stored and billed")
	}
	assert.Contains(t, warn, "⚠️  Cleanup incomplete: deleted 0 of 2 objects")
	assert.NotContains(t, out, "⚠️", "a warning on stdout")
}

// misreadStore is an S3 endpoint that holds held, lists it, and answers each
// DeleteObjects as S3 does: a key with a code in refuse is refused under
// Errors, held or not, and any other is deleted, and listed under Deleted
// unless the request is Quiet. Each key goes into the answer raw, as S3 sends
// it, so a CR in one reads back as an LF (#2035 review, M1). A HEAD of a key
// it holds answers 200, and of any other 404.
func misreadStore(t *testing.T, held []string, refuse map[string]string) *s3.Client {
	t.Helper()
	var mu sync.Mutex
	holds := make(map[string]bool, len(held))
	for _, k := range held {
		holds[k] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodHead:
			if !holds[strings.TrimPrefix(r.URL.Path, "/b/")] {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			var b strings.Builder
			b.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated>`)
			for k := range holds {
				b.WriteString("<Contents><Key>")
				_ = xml.EscapeText(&b, []byte(k)) // a listing's keys read back as stored
				b.WriteString("</Key><Size>1</Size></Contents>")
			}
			b.WriteString(`</ListBucketResult>`)
			_, _ = io.WriteString(w, b.String())
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			var req struct {
				Quiet   bool `xml:"Quiet"`
				Objects []struct {
					Key string `xml:"Key"`
				} `xml:"Object"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
			for _, o := range req.Objects {
				if code, ok := refuse[o.Key]; ok {
					fmt.Fprintf(&b, "<Error><Key>%s</Key><Code>%s</Code><Message>refused</Message></Error>", o.Key, code)
					continue
				}
				delete(holds, o.Key)
				if !req.Quiet {
					fmt.Fprintf(&b, "<Deleted><Key>%s</Key></Deleted>", o.Key)
				}
			}
			b.WriteString("</DeleteResult>")
			_, _ = io.WriteString(w, b.String())
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// TestCleanupPartialUpload_CountsEachKeySentOnce pins #2089's review for a
// failed upload's cleanup: it counted each error DeleteConfirmed reported,
// not each key it sent. A refusal of a direct upload's "Icon\r" reads back
// "Icon\n" (#2035 review, M1), no key sent, so DeleteConfirmed HEADs
// "Icon\r" and reports both errors. Cleanup took the misread one as a key S3
// refused to delete: "Cleanup incomplete" when "Icon\r" was gone (round 3,
// Low 2), a second failure, unlisted, when it was still stored, and a
// failure of a real "Icon\n" another batch had deleted. Each key sent that
// isn't confirmed is one failure now, as delete, prune and scuttle count
// them.
func TestCleanupPartialUpload_CountsEachKeySentOnce(t *testing.T) {
	const (
		icon   = "p/uploads/u/files/Icon\r"
		iconLF = "p/uploads/u/files/Icon\n"
		a      = "p/uploads/u/files/a.txt"
	)
	refused := map[string]string{icon: "AccessDenied"}
	others := []string{iconLF} // a batch of its own: iconLF, then 999 more
	for i := range manifest.DeleteBatch - 1 {
		others = append(others, fmt.Sprintf("p/uploads/u/files/f%03d", i))
	}
	for _, tc := range []struct {
		name       string
		sent, held []string
		wantFailed map[string]string // key → code; none is a complete cleanup
		wantTotal  int
	}{
		{"a refused key that is gone", []string{a, icon}, []string{a}, nil, 1},
		{"a refused key still stored", []string{a, icon}, []string{a, icon},
			map[string]string{icon: manifest.NotConfirmed}, 2},
		{"a refusal naming another batch's key", append(slices.Clone(others), icon), append(slices.Clone(others), icon),
			map[string]string{icon: manifest.NotConfirmed}, manifest.DeleteBatch + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{S3Client: misreadStore(t, tc.held, refused), S3Bucket: "b", S3Prefix: "p",
				UploadID: "u", UseRealS3: true, CleanupOnFailure: true},
				directUploader: &DirectUploaderStage{sent: tc.sent}}
			var err error
			var out string
			// #2420: the cleanup's warnings are on stderr.
			warn := captureStderr(t, func() {
				out = captureStdout2004(t, func() { err = p.cleanupPartialUpload(context.Background()) })
			})
			t.Log(out, warn)
			assert.NotContains(t, out+warn, "AccessDenied", "no line names the misread refusal")
			if tc.wantFailed == nil {
				require.NoError(t, err)
				assert.Contains(t, out, fmt.Sprintf("✅ Cleanup complete: %d objects deleted", tc.wantTotal))
				return
			}
			var ci *CleanupIncompleteError
			require.ErrorAs(t, err, &ci)
			got := map[string]string{}
			for _, f := range ci.Failed {
				got[f.Key] = f.Code
			}
			assert.Equal(t, tc.wantFailed, got)
			assert.Len(t, ci.Failed, len(tc.wantFailed), "each key once")
			assert.Zero(t, ci.Unlisted, "a refusal naming no key left isn't one the listing didn't show")
			assert.Equal(t, tc.wantTotal, ci.Total)
			assert.Equal(t, tc.wantTotal-1, ci.Deleted)
		})
	}
}
