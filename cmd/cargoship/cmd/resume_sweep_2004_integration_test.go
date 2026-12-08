//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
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
	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
	ctx := context.Background()
	base := manifest.UploadKey(prefix, id, "")
	l := leftovers{objects: map[string]int64{base + "shard-1/chunk-999.tar.zst": 3000,
		base + "shard-0/chunk-998.tar.zst": 2000}, mpu: base + "shard-0/chunk-997.tar.zst"}
	for key, size := range l.objects {
		body := bytes.Repeat([]byte("cargoship-test 2004 leftover\n"), int(size)/29+1)[:size]
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
	part := []byte("cargoship-test 2004 part")
	l.partBytes = int64(len(part))
	open, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(l.mpu)})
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

// resumeOut runs `cargoship resume ID` and returns everything it printed,
// os.Stdout and os.Stderr too.
func resumeOut(t *testing.T, id string) (string, error) {
	t.Helper()
	var out string
	var err error
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { out, err = runResumeCmd(t, id) })
	})
	return out + stderr, err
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

// TestResume_TheSweepLeavesWhatIsNewerThanTheRun pins #2004's bound: an
// object, or a multipart upload, that S3 dates after the resume started is
// another run's, and stays, unnamed in what the resume says.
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
	for key := range l.objects {
		assert.NotContains(t, out, key)
	}
	assert.NotContains(t, out, l.mpu)
}

// TestResume_AGhostshipCycleDeletesNothing pins #2004's design call
// (issuecomment-7510809024). A fleet writer's role is delete-free by design,
// and may not list multipart uploads, so a sweep of a resumed cycle would
// warn on every resume of what that writer can never do. The resume of a
// cycle sends no delete, and no multipart listing or abort, for what a
// stopped cycle left; the bucket's lifecycle rule aborts the uploads. It
// says in one line what it found, naming each object, the ledger counts
// them, and it succeeds.
func TestResume_AGhostshipCycleDeletesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "fleetproj", "--volume", "1") // a budget store, which the resume records into
	p := fleetCycleParams(t, e, interruptedSource(t), e.s3)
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
	// The one delete a resume sends besides the sweep's is of its partial
	// manifest, once the final manifest is stored, which this role refuses
	// too (deletePartialManifest, before #2004).
	partial := []string{manifest.UploadKey(p.prefix, id, manifest.PartialManifestFileNameGZ),
		manifest.UploadKey(p.prefix, id, manifest.PartialEncryptedManifestFileNameGZ)}
	t.Logf("the writer role refused: %q", denied.list())
	for _, c := range denied.list() {
		path, _, _ := strings.Cut(c, "?")
		assert.True(t, strings.HasPrefix(c, "DELETE ") && (strings.HasSuffix(path, "/"+partial[0]) ||
			strings.HasSuffix(path, "/"+partial[1])), "a call the sweep of a cycle mustn't send: %s", c)
	}
	assert.NotContains(t, out, "Could not list the multipart uploads")
	assert.NotContains(t, out, "Could not delete")
	assert.Equal(t, 1, strings.Count(out, "A stopped cycle left"), out)
	assert.Contains(t, out, "⚠️  A stopped cycle left 2 objects (4.9 KiB) under upload "+id+" that no manifest "+
		"names. This writer's role can't delete them, by design: they stay billed, and the budget counts them. A "+
		"role with s3:DeleteObject can delete them: ")
	for key := range l.objects {
		assert.Contains(t, out, "s3://"+e.bucket+"/"+key)
	}
	assert.NotContains(t, out, l.mpu, "the lifecycle rule aborts it")
	assert.NotContains(t, out, "🧹 Removed")
	left, open := e.present(t, p.prefix, l)
	assert.Len(t, left, 2, "nothing is deleted")
	assert.True(t, open, "nor aborted")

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
}
