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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// sweepEndpoint points the CLI at a proxy in front of the emulator that dates
// every listed object, multipart upload and part at when (S3's form), so the
// leftovers a test plants look as old, or as new, as it needs. denyDelete
// refuses every DeleteObjects and denyAbort every AbortMultipartUpload, as a
// policy without s3:DeleteObject or s3:AbortMultipartUpload answers.
func sweepEndpoint(t *testing.T, when string, denyDelete, denyAbort bool) {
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
	deny := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>cargoship-test 2004 denied</Message></Error>`))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case denyDelete && r.Method == http.MethodPost && q.Has("delete"):
			deny(w)
		case denyAbort && r.Method == http.MethodDelete && q.Has("uploadId"):
			deny(w)
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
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
