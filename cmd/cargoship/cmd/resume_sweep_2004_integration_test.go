//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// sweepEndpoint points the CLI at a proxy in front of the emulator that dates
// every listed object, multipart upload and part at when (S3's form), so the
// leftovers a test plants look as old, or as new, as it needs. denyDelete
// refuses every DeleteObjects and denyAbort every AbortMultipartUpload, as a
// policy without s3:DeleteObject or s3:AbortMultipartUpload answers.
func sweepEndpoint(t *testing.T, when string, denyDelete, denyAbort bool) {
	t.Helper()
	sweepEndpointDenying(t, when, func(r *http.Request) bool {
		q := r.URL.Query()
		return denyDelete && r.Method == http.MethodPost && q.Has("delete") ||
			denyAbort && r.Method == http.MethodDelete && q.Has("uploadId")
	})
}

// deniedCalls is the requests a sweepEndpointDenying refused, each as
// "METHOD /bucket/key?query".
type deniedCalls struct {
	mu    sync.Mutex
	calls []string
}

func (d *deniedCalls) list() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

// writerRoleDenies is what a fleet writer's minted policy refuses
// (fleet.WriterIAMPolicy) of the calls a resume could make: every delete,
// and listing multipart uploads or their parts. The policy also refuses an
// abort, as decided for a cycle (#2004 issuecomment-7510809024).
func writerRoleDenies(r *http.Request) bool {
	q := r.URL.Query()
	switch r.Method {
	case http.MethodDelete: // DeleteObject, AbortMultipartUpload
		return true
	case http.MethodPost: // DeleteObjects
		return q.Has("delete")
	case http.MethodGet: // ListMultipartUploads, ListParts
		return q.Has("uploads") || q.Has("uploadId")
	}
	return false
}

// sweepEndpointDenying is sweepEndpoint refusing each request deny takes,
// with AccessDenied, which it records.
func sweepEndpointDenying(t *testing.T, when string, deny func(*http.Request) bool) *deniedCalls {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		q := resp.Request.URL.Query()
		listing := q.Has("list-type") || q.Has("uploads") || resp.Request.Method == http.MethodGet && q.Has("uploadId")
		if !listing {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		body = lastModifiedRE.ReplaceAll(body, []byte("<LastModified>"+when+"</LastModified>"))
		body = initiatedRE.ReplaceAll(body, []byte("<Initiated>"+when+"</Initiated>"))
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	denied := &deniedCalls{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !deny(r) {
			proxy.ServeHTTP(w, r)
			return
		}
		denied.mu.Lock()
		denied.calls = append(denied.calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		denied.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>cargoship-test 2004 denied</Message></Error>`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	return denied
}

// leftovers is what a run killed while it stored chunks leaves under its
// upload that no manifest names: two chunk objects stored after its last
// partial-manifest save, and the multipart upload of one it was storing.
type leftovers struct {
	objects   map[string]int64 // key → size
	mpu       string           // the open multipart upload's key
	partBytes int64
}

// plantLeftovers stores leftovers under upload id at prefix, directly in the
// emulator.
func (e *uploadEmulator) plantLeftovers(t *testing.T, prefix, id string) leftovers {
	t.Helper()
	return e.plantLeftoversIn(t, prefix, id, "")
}

// plantLeftoversIn is plantLeftovers storing them in class ("" for S3's
// default).
func (e *uploadEmulator) plantLeftoversIn(t *testing.T, prefix, id string, class types.StorageClass) leftovers {
	t.Helper()
	ctx := context.Background()
	base := manifest.UploadKey(prefix, id, "")
	l := leftovers{objects: map[string]int64{base + "shard-1/chunk-999.tar.zst": 3000,
		base + "shard-0/chunk-998.tar.zst": 2000}, mpu: base + "shard-0/chunk-997.tar.zst"}
	for key, size := range l.objects {
		body := bytes.Repeat([]byte("cargoship-test 2004 leftover\n"), int(size)/29+1)[:size]
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(body), StorageClass: class})
		require.NoError(t, err)
	}
	part := []byte("cargoship-test 2004 part")
	l.partBytes = int64(len(part))
	open, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(l.mpu), StorageClass: class})
	require.NoError(t, err)
	_, err = e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(l.mpu),
		UploadId: open.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(part)})
	require.NoError(t, err)
	return l
}

// present reports which of l's objects are still stored, and whether its
// multipart upload is still open.
func (e *uploadEmulator) present(t *testing.T, prefix string, l leftovers) (objects []string, open bool) {
	t.Helper()
	for key := range l.objects {
		_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(key)})
		var notFound *types.NotFound
		switch {
		case err == nil:
			objects = append(objects, key)
		case !errors.As(err, &notFound):
			require.NoError(t, err, key)
		}
	}
	for _, k := range e.openMultipartKeys(t, prefix) {
		if k == l.mpu {
			open = true
		}
	}
	return objects, open
}

// resumeOut runs `cargoship resume ID` and returns everything it printed:
// to the command's output, and to os.Stdout and os.Stderr.
func resumeOut(t *testing.T, id string) (string, error) {
	t.Helper()
	var cmdOut, stdout string
	var err error
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { cmdOut, err = runResumeCmd(t, id) })
	})
	return cmdOut + stdout + stderr, err
}

// TestResumes_SweepWhatAStoppedRunLeft pins #2004. A run killed while it
// stored chunks (SIGKILL, a crash, a power loss) leaves objects under
// uploads/<id>/ that no manifest names, and multipart uploads open. A
// resume that succeeded left them there, billed and reported nowhere; only
// `cargoship delete` of the whole upload removed them. The resume now sweeps
// them once its manifest is stored, by delete's rules, says what it removed,
// and the budget ledger records what S3 holds.
func TestResumes_SweepWhatAStoppedRunLeft(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return resumeOut(t, id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			var out string
			var err error
			stderr := captureStderr(t, func() {
				out = captureStdout(t, func() { out, err = e.upload(t, src, prefix, "--resume", "--project", "sweepproj") })
			})
			return out + stderr, err
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			var out string
			var err error
			stderr := captureStderr(t, func() {
				out = captureStdout(t, func() {
					out, err = runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id,
						"--project", "sweepproj")
				})
			})
			return out + stderr, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-sweep-2004-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "sweepproj")
			runBudgetCmd(t, "set", "sweepproj", "--volume", "1")
			l := e.plantLeftovers(t, prefix, id)
			sweepEndpoint(t, "2026-01-01T00:00:00.000Z", false, false) // as if the run stopped long ago

			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			left, open := e.present(t, prefix, l)
			assert.Empty(t, left, "the objects a stopped run left are deleted")
			assert.False(t, open, "its open multipart upload is aborted")
			if tc.name == "cargoship resume" { // the helpers run the others with --quiet, which drops it
				assert.Contains(t, out, "🧹 Removed 2 objects (4.9 KiB) and 1 open multipart upload (24 B of parts) "+
					"that a stopped run left under upload "+id+", which no manifest names")
			}

			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			cargoconfig.ClearGlobalCache()
			assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the version restores the source")
			objects, held := e.heldUnder(t, prefix, id)
			var raw, recorded int64
			for _, en := range ledgerEntriesOf(t, id) {
				raw += en.RawBytes
				recorded += en.Objects
			}
			assert.Equal(t, held, raw, "the bytes the ledger records are those S3 holds")
			assert.Equal(t, objects, recorded, "the objects the ledger records are those S3 holds")
		})
	}
}

// TestResume_ASweepS3RefusesIsSaidAndCounted pins #2004's refusals: with
// DeleteObjects and AbortMultipartUpload refused, the resume still
// succeeds, names each leftover on stderr, and the budget ledger counts
// them, so it errs high.
func TestResume_ASweepS3RefusesIsSaidAndCounted(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-sweep-refused-2004-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedPipelineUpload(t, src, prefix, id, "sweepproj")
	runBudgetCmd(t, "set", "sweepproj", "--volume", "1")
	l := e.plantLeftovers(t, prefix, id)
	sweepEndpoint(t, "2026-01-01T00:00:00.000Z", true, true)

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	left, open := e.present(t, prefix, l)
	assert.Len(t, left, 2, "S3 refused to delete them")
	assert.True(t, open, "S3 refused to abort it")
	for key := range l.objects {
		assert.Contains(t, out, "Could not delete s3://"+e.bucket+"/"+key+", which a stopped run stored and no "+
			"manifest names")
	}
	assert.Contains(t, out, "Could not abort the multipart upload of s3://"+e.bucket+"/"+l.mpu+", which a stopped "+
		"run left open")
	assert.NotContains(t, out, "🧹 Removed")

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	var files int64
	for _, f := range m.Files {
		if !f.IsDuplicate {
			files += f.Size
		}
	}
	var raw, recorded int64
	for _, en := range ledgerEntriesOf(t, id) {
		raw += en.RawBytes
		recorded += en.Objects
	}
	assert.Equal(t, files+3000+2000+l.partBytes, raw, "the files, the objects left, and the open upload's parts")
	assert.Equal(t, int64(len(m.Chunks)+2), recorded, "the chunks and the objects left")
}

// TestResume_TheSweepBooksTheEarlyDeletionOfWhatItRemoves pins #2043 review
// M1. S3 bills an object deleted from a class with a minimum storage
// duration, as GLACIER_IR's 90 days, for the rest of it, and `cargoship
// delete` books that charge. The resume's sweep deleted such objects, which a
// stopped run stored, and booked nothing, so the budget recorded less than S3
// bills. Its record now counts them, and a deletion closes them as delete's
// does, booking the rest of the minimum.
func TestResume_TheSweepBooksTheEarlyDeletionOfWhatItRemoves(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-sweep-early-2004-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.ProjectID, cfg.S3StorageClass = "sweepproj", "GLACIER_IR"
	})
	runBudgetCmd(t, "set", "sweepproj", "--volume", "1")
	l := e.plantLeftoversIn(t, prefix, id, types.StorageClassGlacierIr)
	sweepEndpoint(t, "2026-01-01T00:00:00.000Z", false, false)

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	left, open := e.present(t, prefix, l)
	assert.Empty(t, left, "the objects a stopped run left are deleted")
	assert.False(t, open, "its open multipart upload is aborted")
	assert.Contains(t, out, "Budget store: closed 1 accrual entry of the objects the resume removed, booking $")

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	entries := ledgerEntriesOf(t, id)
	require.Len(t, entries, 1, "the upload's one class")
	en := entries[0]
	assert.Equal(t, cargoconfig.StorageClass("GLACIER_IR"), en.Class)
	require.Len(t, en.Closes, 1, "the sweep's deletion is closed")
	c := en.Closes[0]
	assert.False(t, c.Whole)
	assert.Equal(t, cost.CloseDelete, c.Reason)
	assert.Equal(t, int64(3000+2000), c.StoredBytes, "the bytes the sweep deleted")
	assert.Equal(t, int64(2), c.Objects, "the objects it deleted")
	// #1702: in the bytes S3 stores of it, which the entry accrues on.
	objects, stored := e.storedChunks(t, prefix, id)
	assert.Equal(t, stored, c.RemainingBytes, "what is left open is what S3 stores")
	assert.Equal(t, objects, c.RemainingObjects)
	booked := en.Cost(en.Start, en.Start.AddDate(1, 0, 0))
	assert.Positive(t, booked.EarlyDeletion.ListCost, "GLACIER_IR deleted at once books the rest of its 90 days")
}

// collapsingDoer sends each request with its key's empty segments removed
// (collapseKey), as a store that maps keys onto a filesystem, MinIO in FS
// mode for one, stores p//uploads/… as p/uploads/…. The emulator keeps the
// two apart, as S3 does.
type collapsingDoer struct{ next s3.HTTPClient }

func (d collapsingDoer) Do(r *http.Request) (*http.Response, error) {
	collapseKey(r.URL)
	return d.next.Do(r)
}

// collapseKey removes the empty segments of u's path, so a key such as
// p//uploads/… is p/uploads/….
func collapseKey(u *url.URL) {
	collapse := func(s string) string {
		for strings.Contains(s, "//") {
			s = strings.ReplaceAll(s, "//", "/")
		}
		return s
	}
	u.Path = collapse(u.Path)
	if u.RawPath != "" {
		u.RawPath = collapse(u.RawPath)
	}
}

// collapsingEndpoint points the CLI at a proxy in front of its endpoint
// (AWS_ENDPOINT_URL) that sends each request as collapsingDoer does.
func collapsingEndpoint(t *testing.T) {
	t.Helper()
	target, err := url.Parse(os.Getenv("AWS_ENDPOINT_URL"))
	require.NoError(t, err)
	require.NotEmpty(t, target.Host, "an endpoint to put the proxy in front of")
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		collapseKey(r.URL)
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	cargoconfig.ClearGlobalCache()
}

// TestResume_AStateWithATrailingSlashKeepsItsChunks pins #2043 review L2. A
// resume state saved before #1012 can carry a prefix typed "p/", whose chunks
// the run stores at p//uploads/<id>/…. A store that maps keys onto a
// filesystem stores and lists them as p/uploads/<id>/…, under the root the
// sweep lists, and the sweep, which kept p//uploads/<id>/…, deleted the
// manifest's own chunks, so the version restored nothing. It keeps each as it
// lists now.
func TestResume_AStateWithATrailingSlashKeepsItsChunks(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-sweep-slash-2004-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.S3Prefix = prefix + "/"
		c := cfg.S3Client.(*s3.Client)
		cfg.S3Client = s3.New(c.Options(), func(o *s3.Options) { o.HTTPClient = collapsingDoer{next: o.HTTPClient} })
	})
	state, err := resume.LoadState(id)
	require.NoError(t, err)
	require.Equal(t, prefix+"/", state.Prefix, "the state carries the prefix as typed, as one before #1012 does")
	sweepEndpoint(t, "2026-01-01T00:00:00.000Z", false, false)
	collapsingEndpoint(t)

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "🧹 Removed", "nothing a stopped run left: each chunk is the manifest's")

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	for _, c := range m.Chunks {
		_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(prefix + "/" + c.S3Key)})
		assert.NoError(t, err, "chunk %s is stored", c.S3Key)
	}
	assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the version restores the source")
}

// TestResume_APrefixWithAnInnerDoubleSlashKeepsItsObjects pins #2043's
// round-1 delta review (issuecomment-7515563377). s3://b/x//y gives the
// prefix x//y, which NormalizePrefix keeps, and the emulator, as S3 does,
// lists the upload's objects as stored, under x//y/uploads/<id>/. Round 1
// kept each named key only collapsed, so none matched: a resume deleted every
// chunk the manifest names, this run's too, and said it removed what a
// stopped run left, and the version restored nothing. A cycle's resume named
// them as a stopped cycle's, counted them twice in the budget, and said a
// role that may delete can. Each is kept now, and nothing is named.
func TestResume_APrefixWithAnInnerDoubleSlashKeepsItsObjects(t *testing.T) {
	for i, tc := range []struct {
		name  string
		cycle string
		deny  func(*http.Request) bool
	}{
		{"an upload", "", func(*http.Request) bool { return false }},
		{"a ghostship cycle", resume.CycleGhostship, writerRoleDenies},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-sweep-inner-2004-%d-%d//inner", i, time.Now().UnixNano())
			id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
				cfg.ProjectID, cfg.SyncCycle = "innerproj", tc.cycle
			})
			runBudgetCmd(t, "set", "innerproj", "--volume", "1")
			// Every object dated before the resume, as the sweep takes one a
			// stopped run left.
			denied := sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", tc.deny)

			out, err := resumeOut(t, id)
			require.NoError(t, err, out)
			assert.Empty(t, denied.list(), "a call the role refuses")
			assert.NotContains(t, out, "🧹 Removed")
			assert.NotContains(t, out, "which a stopped run stored and no manifest names")
			assert.NotContains(t, out, "a stopped cycle stored that no manifest names")

			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			cargoconfig.ClearGlobalCache()
			ctx := context.Background()
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			require.NotEmpty(t, m.Chunks)
			for _, c := range m.Chunks {
				_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(prefix + "/" + c.S3Key)})
				assert.NoError(t, err, "chunk %s is stored", c.S3Key)
			}
			assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the version restores the source")
			var files, raw, recorded int64
			for _, f := range m.Files {
				if !f.IsDuplicate {
					files += f.Size
				}
			}
			for _, en := range ledgerEntriesOf(t, id) {
				raw += en.RawBytes
				recorded += en.Objects
			}
			assert.Equal(t, files, raw, "the budget counts the files once")
			assert.Equal(t, int64(len(m.Chunks)), recorded, "and each chunk once")
		})
	}
}

// TestResume_TheSweepLeavesWhatIsNewerThanTheRun pins #2004's bound: an
// object, or a multipart upload, that S3 dates after the resume started may be
// another run's, and stays. #2203: it was left unnamed in what the resume
// said, and the budget didn't count it, so a stopped run's objects a host
// clock behind S3's dated after its cutoff stayed billed and counted nowhere.
// Each is named now, in the line that says why it is kept.
func TestResume_TheSweepLeavesWhatIsNewerThanTheRun(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-sweep-newer-2004-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedPipelineUpload(t, src, prefix, id, "")
	l := e.plantLeftovers(t, prefix, id)
	sweepEndpoint(t, time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z"), false, false)

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	left, open := e.present(t, prefix, l)
	assert.Len(t, left, 2, "an object dated after the run started stays")
	assert.True(t, open, "and so does a multipart upload initiated after")
	assert.NotContains(t, out, "🧹 Removed")
	assert.Contains(t, out, "⚠️  Kept 2 objects (")
	assert.Contains(t, out, "the second this resume started by S3's clock, or gives them no date, so they may be a "+
		"run's that started meanwhile")
	for key := range l.objects {
		assert.Contains(t, out, key, "said, and counted")
	}
	assert.Contains(t, out, "⚠️  Left the multipart upload of s3://"+e.bucket+"/"+l.mpu+": S3 dates its start from ")
}

// TestResume_AGhostshipCycleDeletesNothing pins #2004's design call
// (issuecomment-7510809024). A fleet writer's role is delete-free by design,
// and may not list multipart uploads, so a sweep of a resumed cycle would
// warn on every resume of what that writer can never do. The resume of a
// cycle sends no delete, and no multipart listing or abort, for what a
// stopped cycle left; the bucket's lifecycle rule aborts the uploads. Nor
// does it delete its partial manifest, which the role refused on every such
// resume. It says in one line what it leaves, naming the partial and each
// object, the ledger counts the objects, and it succeeds.
func TestResume_AGhostshipCycleDeletesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "fleetproj", "--volume", "1") // a budget store, which the resume records into
	src := interruptedSource(t)
	p := fleetCycleParams(t, e, src, e.s3)
	id := e.interruptedCycle(t, p.prefix, func(ctx context.Context, endpoint string) error {
		held := p
		held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
		_, err := runOneSync(ctx, held)
		return err
	})
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.Equal(t, resume.CycleGhostship, st.Settings.Cycle)
	l := e.plantLeftovers(t, p.prefix, id)
	denied := sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", writerRoleDenies)

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	assert.Empty(t, denied.list(), "a call the writer's role refuses")
	assert.NotContains(t, out, "Could not list the multipart uploads")
	assert.NotContains(t, out, "Could not delete")
	assert.NotContains(t, out, "Failed to delete partial manifest")
	assert.Equal(t, 1, strings.Count(out, "This writer's role can't delete"), out)
	partial := manifest.UploadKey(p.prefix, id, manifest.PartialManifestFileNameGZ)
	assert.Contains(t, out, "⚠️  This writer's role can't delete, by design, what upload "+id+" leaves under s3://"+
		e.bucket+"/"+manifest.UploadKey(p.prefix, id, "")+": its partial manifest, which its final manifest "+
		"supersedes, and 2 objects (4.9 KiB) a stopped cycle stored that no manifest names, which the budget counts. "+
		"They stay billed; a role with s3:DeleteObject can delete them: s3://"+e.bucket+"/"+partial+", ")
	for key := range l.objects {
		assert.Contains(t, out, "s3://"+e.bucket+"/"+key)
	}
	assert.NotContains(t, out, l.mpu, "the lifecycle rule aborts it")
	assert.NotContains(t, out, "🧹 Removed")
	left, open := e.present(t, p.prefix, l)
	assert.Len(t, left, 2, "nothing is deleted")
	assert.True(t, open, "nor aborted")
	assert.Contains(t, e.keys(t, p.prefix+"/uploads/"+id), partial, "the partial manifest is left")

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, p.prefix, id)
	require.NoError(t, err)
	var files int64
	for _, f := range m.Files {
		if !f.IsDuplicate {
			files += f.Size
		}
	}
	var raw, recorded int64
	for _, en := range ledgerEntriesOf(t, id) {
		raw += en.RawBytes
		recorded += en.Objects
	}
	assert.Equal(t, files+3000+2000, raw, "the files and the objects left")
	assert.Equal(t, int64(len(m.Chunks)+2), recorded, "the chunks and the objects left")

	// `list` and a later cycle take the upload as complete: its final
	// manifest is stored, and the partial left beside it is no upload in
	// progress.
	out, err = runOut(t, NewListCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+id, "--region", testRegion, "--json")
	require.NoError(t, err, out)
	var listed struct {
		UploadID    string     `json:"upload_id"`
		CompletedAt *time.Time `json:"completed_at"`
		TotalFiles  int        `json:"total_files"`
	}
	doc := strings.Index(out, "{") // after the progress line, which runOut keeps
	require.GreaterOrEqual(t, doc, 0, out)
	require.NoError(t, json.NewDecoder(strings.NewReader(out[doc:])).Decode(&listed))
	assert.Equal(t, id, listed.UploadID)
	assert.NotNil(t, listed.CompletedAt, "list takes the upload as complete")
	assert.Equal(t, interruptedFiles, listed.TotalFiles)

	rewriteVersion(t, src, "v2")
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.NotNil(t, res.Result, "the source changed")
	assert.Equal(t, id, res.PrevUploadID, "the next cycle builds on the resumed upload, as the dataset's latest version")
	assert.Equal(t, manifest.SyncTypeIncremental, res.SyncType)
}

// TestResume_AGhostshipCycleThatReplacedAChunkDeletesNothing pins #2004's
// design call for #1959's deleteReplaced. A resume that finds a file of a
// chunk it stored changed since stores that chunk's files again, and deleted
// the stored chunk once its manifest was stored. A fleet writer's role can't
// delete, so each such resume of a cycle warned of each chunk. The resume of
// a cycle deletes none of them now: the one line it says what it leaves in
// names the chunk too, and the ledger counts it.
func TestResume_AGhostshipCycleThatReplacedAChunkDeletesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-sweep-replaced-2004-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	// A cycle's resume, interrupted once it stored a chunk and saved its
	// partial manifest: a resume runs with partial manifests on.
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncCycle, cfg.ProjectID = resume.CycleGhostship, "fleetproj"
	})
	runBudgetCmd(t, "set", "fleetproj", "--volume", "1")
	ctx := context.Background()
	partial, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.NotEmpty(t, partial.Chunks, "the interrupted run stored a chunk")
	replaced := partial.Chunks[0]
	var victim string
	var chunkBytes int64
	for _, f := range partial.Files {
		if f.S3Key != replaced.S3Key {
			continue
		}
		chunkBytes += f.Size
		if victim == "" {
			victim = f.Path
		}
	}
	require.NotEmpty(t, victim, "the stored chunk holds a file")
	path := filepath.FromSlash(victim)
	if !filepath.IsAbs(path) {
		path = filepath.Join(src, path)
	}
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 2004 changed since the cycle stored it\n"), 0o600))
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(path, later, later))
	denied := sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", writerRoleDenies)

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	assert.Empty(t, denied.list(), "a call the writer's role refuses")
	assert.NotContains(t, out, "Could not delete")
	assert.NotContains(t, out, "🧹 Deleted")
	assert.Equal(t, 1, strings.Count(out, "This writer's role can't delete"), out)
	key := manifest.NormalizePrefix(prefix) + "/" + replaced.S3Key
	assert.Contains(t, out, "and 1 stored object (")
	assert.Contains(t, out, ") this resume left out of its manifest, which the budget counts")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+key)

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	assert.NoError(t, err, "the replaced chunk stays")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	for _, c := range m.Chunks {
		assert.NotEqual(t, replaced.S3Key, c.S3Key, "the manifest leaves the replaced chunk out")
	}
	var files int64
	for _, f := range m.Files {
		if !f.IsDuplicate {
			files += f.Size
		}
	}
	var raw, recorded int64
	for _, en := range ledgerEntriesOf(t, id) {
		raw += en.RawBytes
		recorded += en.Objects
	}
	assert.Equal(t, files+chunkBytes, raw, "the files and the replaced chunk's")
	assert.Equal(t, int64(len(m.Chunks)+1), recorded, "the chunks and the replaced one")
}

// TestPrune_DeletesAPrunedVersionsPartialManifest pins #2004's reader audit.
// A resume that can't delete its partial manifest, as a ghostship cycle's
// can't, leaves it beside the final one. Every reader takes the final
// manifest, but `dataset prune` deleted only a pruned version's final
// manifest names, so the partial outlived it, and the version's root then
// held a partial manifest and no final one: an upload still in progress, to
// `delete`, `create upload --resume` and `fleet status`. Prune now deletes
// the partial too.
func TestPrune_DeletesAPrunedVersionsPartialManifest(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("prune-partial-2004-%d", time.Now().UnixNano())
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	partial := manifest.UploadKey(prefix, ids[0], manifest.PartialManifestFileNameGZ)
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(partial),
		Body: strings.NewReader("cargoship-test 2004 stray partial manifest")})
	require.NoError(t, err)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	left := e.keys(t, prefix+"/uploads/"+ids[0])
	assert.NotContains(t, left, partial, "the pruned version's partial manifest is deleted with it")
	for _, k := range left {
		name := k[strings.LastIndex(k, "/")+1:]
		assert.NotContains(t, name, "manifest", "no manifest of the pruned version is left: %s", k)
	}
}

// TestCreateUploadResume_ACompletedUploadsPartialManifestIsNoResume pins
// #2004's reader audit for `create upload --resume --upload-id`. A resume
// that can't delete its partial manifest, as a ghostship cycle's can't,
// leaves it beside the final one. create upload read that partial first and
// refused a run from another directory for its source, "resuming it would
// add this run's files to it", where the same completed upload with no
// partial manifest left is settled as completed: from another directory, a
// new upload. It finds the upload completed first now, whatever is left
// beside its final manifest.
func TestCreateUploadResume_ACompletedUploadsPartialManifestIsNoResume(t *testing.T) {
	for i, tc := range []struct {
		name  string
		other bool // run from another directory than the upload's
	}{
		{"the same directory, unchanged", false},
		{"another directory", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("create-completed-partial-2004-%d-%d", i, time.Now().UnixNano())
			src, id := completedWithLeftState(t, e, prefix)
			require.NoError(t, resume.DeleteState(id), "as on another host: a cycle ran in its container")
			// The partial a cycle's resume leaves records what its final
			// manifest does.
			ctx := context.Background()
			final, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))})
			require.NoError(t, err)
			body, err := io.ReadAll(final.Body)
			_ = final.Body.Close()
			require.NoError(t, err)
			_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(body)})
			require.NoError(t, err)
			dir := src
			if tc.other {
				dir = t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "other-2004.dat"), []byte("cargoship-test 2004 other\n"), 0o600))
			}
			before := e.keys(t, prefix)

			out, err := e.createUpload(t, dir, "--prefix", prefix, "--resume", "--upload-id", id)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "refusing to resume")
			if !tc.other {
				assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")
				assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
				return
			}
			assert.Contains(t, out, "upload "+id+" is complete, and ")
			other, holds := e.otherUpload(t, prefix, id, "other-2004.dat")
			assert.True(t, holds, "new upload %s stores the other directory", other)
		})
	}
}
