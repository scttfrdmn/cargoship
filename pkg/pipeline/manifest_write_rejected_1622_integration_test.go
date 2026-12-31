//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// manifestKeyHook answers the requests for the final manifest's key. put and
// read get the request and its number among the PUTs, or among the GETs and
// HEADs, counting from 1; they return S3's answer, or nil, nil to send the
// request on to S3.
type manifestKeyHook struct {
	next http.RoundTripper
	key  string
	put  func(n int, r *http.Request) (*http.Response, error)
	read func(n int, r *http.Request) (*http.Response, error)

	mu          sync.Mutex
	puts, reads int
}

func (h *manifestKeyHook) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/"+h.key) {
		return h.next.RoundTrip(r)
	}
	h.mu.Lock()
	var answer func(int, *http.Request) (*http.Response, error)
	var n int
	switch r.Method {
	case http.MethodPut:
		h.puts++
		n, answer = h.puts, h.put
	case http.MethodGet, http.MethodHead:
		h.reads++
		n, answer = h.reads, h.read
	}
	h.mu.Unlock()
	if answer != nil {
		if resp, err := answer(n, r); resp != nil || err != nil {
			if r.Body != nil {
				_, _ = io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
			}
			return resp, err
		}
	}
	return h.next.RoundTrip(r)
}

func (h *manifestKeyHook) counts() (puts, reads int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.puts, h.reads
}

// s3ErrorResponse is S3's error answer to r: status, with code in the body.
func s3ErrorResponse(r *http.Request, status int, code string) *http.Response {
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>cargoship-test #1622</Message></Error>`, code)
	if r.Method == http.MethodHead {
		body = ""
	}
	return &http.Response{
		StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: http.Header{"Content-Type": []string{"application/xml"}},
		Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
		Request: r, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}
}

// runWith runs upload u with rt in front of the emulator.
func (f *lostManifestFixture) runWith(t *testing.T, u lostManifestUpload, rt http.RoundTripper) *Result {
	t.Helper()
	client := s3.NewFromConfig(f.cfg, func(o *s3.Options) {
		o.UsePathStyle = substrateURL != ""
		o.HTTPClient = &http.Client{Transport: rt}
		o.RetryMaxAttempts = 3
	})
	p, err := NewPipeline(f.config(u, client))
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, u.src)
	require.NoError(t, err)
	require.NotNil(t, r)
	return r
}

// TestUpload_RejectedManifestWriteIsCleanedUp: an S3 error answer of 4xx to
// the final manifest's PUT (AccessDenied, a disabled KMS key, EntityTooLarge)
// means S3 didn't store it, so the run failed, and its cleanup deletes what it
// stored, as before #1622. The read-back is skipped: it can only be refused
// too, as a GET of a missing key is 403 without s3:ListBucket, and treating
// that as "can't be told" kept every chunk, billed, with no manifest (#1563).
//
// #3137: the cleanup HEADs the key first, as another run of the upload may
// have stored its manifest there, and deletes only once S3 says none is: the
// HEAD is answered as for a principal with s3:ListBucket. Without it the HEAD
// is refused, and the cleanup deletes nothing
// (TestCleanup_DeletesNothingWhenTheFinalManifestCantBeChecked).
func TestUpload_RejectedManifestWriteIsCleanedUp(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		code   string
		direct bool
	}{
		{"AccessDenied", http.StatusForbidden, "AccessDenied", false},
		{"a disabled KMS key", http.StatusBadRequest, "KMS.DisabledException", false},
		{"EntityTooLarge", http.StatusBadRequest, "EntityTooLarge", false},
		{"AccessDenied, a direct upload", http.StatusForbidden, "AccessDenied", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLostManifestFixture(t, false)
			u := newLostManifestUpload(t, "rejected", c.direct)
			var heads atomic.Int64
			hook := &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
				put: func(_ int, r *http.Request) (*http.Response, error) {
					return s3ErrorResponse(r, c.status, c.code), nil
				},
				// What S3 answers a GET of a missing key without s3:ListBucket.
				// #3137: the cleanup's HEAD goes to S3, which says no manifest is
				// stored, as it does with s3:ListBucket.
				read: func(_ int, r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodHead {
						heads.Add(1)
						return nil, nil
					}
					return s3ErrorResponse(r, http.StatusForbidden, "AccessDenied"), nil
				}}

			r := f.runWith(t, u, hook)
			puts, reads := hook.counts()
			require.Positive(t, puts, "the run must have written its final manifest")
			require.Positive(t, heads.Load(), "the cleanup checks no final manifest is stored first (#3137)")
			reads -= int(heads.Load())

			assert.False(t, r.Success)
			assert.False(t, r.Interrupted, "S3 refused the write, so the manifest is not stored: the run failed")
			assert.Contains(t, errorsText(r), c.code)
			assert.NotContains(t, errorsText(r), "may or may not be stored")
			assert.Equal(t, 1, strings.Count(errorsText(r), "failed to upload manifest"), "the cause is wrapped once: %s", errorsText(r))
			assert.Zero(t, reads, "a write S3 refused is not read back")
			assert.Empty(t, f.keys(t, u.prefix), "the failed upload deletes what it stored")
			// #2880 review, round 6: S3 answered each PUT of the run's data
			// as stored, and each delete is confirmed: S3 holds nothing of it.
			assert.True(t, r.Cleaned, "the cleanup deleted all the run stored")
			assert.False(t, r.SentUnanswered, "S3 answered each PUT of its data")
			assert.True(t, r.ResumeStateRemoved, "a fresh run's cleanup removes its resume state")
		})
	}
}

// TestUpload_ServerErrorOnAStoredManifestIsReadBack: a 5xx answer doesn't say
// whether S3 stored the write, so it is read back, and a manifest S3 stored
// before answering 500 is this run's.
func TestUpload_ServerErrorOnAStoredManifestIsReadBack(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "server-error", false)
	hook := &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u)}
	hook.put = func(n int, r *http.Request) (*http.Response, error) {
		if n == 1 {
			resp, err := hook.next.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("the emulator refused the first PUT: %s", resp.Status)
			}
		}
		return s3ErrorResponse(r, http.StatusInternalServerError, "InternalError"), nil
	}

	r := f.runWith(t, u, hook)
	_, reads := hook.counts()
	assert.Positive(t, reads, "a 5xx is read back")
	assert.True(t, r.Success, "the stored manifest is this run's: %v", r.Errors)
	f.assertRestores(t, u)
}

// TestUpload_ManifestKeyTakenIsNotReadBackAgain: when the write's own check
// found another upload's manifest at the key (manifest.ErrManifestExists,
// #1436), the ID is taken. The run fails as taken and keeps that upload's
// objects; it doesn't read the key again. A second read that failed used to
// make the run "may or may not be stored", whose advice (--resume, "already
// completed") is about the other upload's manifest.
func TestUpload_ManifestKeyTakenIsNotReadBackAgain(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "taken", false)
	foreign := []byte("cargoship-test #1622: another upload's manifest")
	hook := &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
		put: func(n int, _ *http.Request) (*http.Response, error) {
			if n == 1 { // another upload of this ID stores its manifest first; S3 answers 412
				_, err := f.plain.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(f.bucket),
					Key: aws.String(f.manifestKey(u)), Body: bytes.NewReader(foreign)})
				return nil, err
			}
			return nil, nil
		},
		read: func(n int, _ *http.Request) (*http.Response, error) {
			if n == 1 {
				return nil, nil // the write's own check reads the other upload's bytes
			}
			return nil, errLostResponse
		}}

	r := f.runWith(t, u, hook)
	_, reads := hook.counts()
	assert.Equal(t, 1, reads, "the key is read once, by the write's own check")

	assert.False(t, r.Success)
	assert.False(t, r.Interrupted, "the ID is taken: the run failed")
	msg := errorsText(r)
	assert.Contains(t, msg, "taken by another upload")
	assert.NotContains(t, msg, "may or may not be stored")
	assert.Equal(t, 1, strings.Count(msg, "failed to upload manifest"), "the cause is wrapped once: %s", msg)
	var data int
	for _, k := range f.keys(t, u.prefix) {
		if strings.Contains(k, "/chunk-") {
			data++
		}
	}
	assert.Positive(t, data, "the objects at this upload ID's keys must be kept")
	assert.Equal(t, foreign, f.object(t, f.manifestKey(u)), "the other upload's manifest must be untouched")
}

// object reads the object at key.
func (f *lostManifestFixture) object(t *testing.T, key string) []byte {
	t.Helper()
	out, err := f.plain.GetObject(f.ctx, &s3.GetObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	return b
}
