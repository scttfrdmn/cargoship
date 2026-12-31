//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// heldPut is the first PUT of a final manifest that S3 got but didn't
// answer (#3136). Its request is kept, to send after the run, as S3 can
// store such a write after the run read the key back and found nothing.
type heldPut struct {
	mu   sync.Mutex
	req  *http.Request
	body []byte
}

// hold keeps r, the first PUT, and its body.
func (h *heldPut) hold(r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.req, h.body = r.Clone(context.Background()), body
	return nil
}

// land sends the held PUT, byte for byte, with its own headers: If-None-Match
// "*" among them, as the final manifest's write is CreateOnly. It returns
// S3's status.
func (h *heldPut) land(t *testing.T) int {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.NotNil(t, h.req, "the run must have sent its final manifest")
	require.Equal(t, "*", h.req.Header.Get("If-None-Match"), "the final manifest's write is CreateOnly")
	req := h.req.Clone(context.Background())
	req.Body = io.NopCloser(bytes.NewReader(h.body))
	req.ContentLength = int64(len(h.body))
	resp, err := http.DefaultTransport.RoundTrip(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// assertKept checks that a run whose final manifest may be stored deleted
// nothing and kept its resume state (#1622, #3136).
func (f *lostManifestFixture) assertKept(t *testing.T, u lostManifestUpload, r *Result) {
	t.Helper()
	assert.False(t, r.Success)
	assert.True(t, r.Interrupted, "a run whose final manifest may still be stored is interrupted, not failed")
	msg := errorsText(r)
	assert.Contains(t, msg, "may or may not be stored")
	assert.Contains(t, msg, "Nothing was deleted")
	assert.NotContains(t, msg, "wasn't written")
	assert.False(t, r.Cleaned, "nothing may be deleted")
	assert.Nil(t, r.CleanupError())
	assert.False(t, r.ResumeStateRemoved)
	var data int
	for _, k := range f.keys(t, u.prefix) {
		if strings.Contains(k, "/chunk-") || strings.Contains(k, "/files/") {
			data++
		}
	}
	assert.Positive(t, data, "every object the run stored is kept")
	assert.True(t, f.exists(f.partialKey(u)), "the partial manifest is kept")
	_, serr := resume.LoadState(u.uploadID)
	assert.NoError(t, serr, "the local resume state is kept")
}

// TestUpload_UnansweredManifestWriteThatLandsLateKeepsItsData pins #3136.
// Every attempt of the final manifest's PUT went unanswered, and the
// read-back found nothing at the key, so the run counted as failed and its
// cleanup deleted every chunk and direct object. S3 can still store a write
// it got without answering after that read, and when the first PUT landed,
// a manifest was published that named deleted data. Only a write S3 refused
// with a 4xx at each attempt stored nothing for sure; any other is settled
// as "may or may not be stored": nothing is deleted, and the resume state
// is kept. The late manifest restores, byte for byte, and a resume then says
// the upload completed; when it never lands, the resume finishes the upload
// with what the run kept. It replaces TestUpload_ManifestNeverStoredIsCleanedUp,
// which pinned the cleanup.
func TestUpload_UnansweredManifestWriteThatLandsLateKeepsItsData(t *testing.T) {
	for _, c := range []struct {
		name   string
		direct bool
		land   bool // the first PUT lands after the run
	}{
		{"chunked, the write lands after the run", false, true},
		{"direct, the write lands after the run", true, true},
		{"chunked, the write never lands", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLostManifestFixture(t, false)
			u := newLostManifestUpload(t, "unanswered-3136", c.direct)
			held := &heldPut{}
			hook := &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
				put: func(n int, r *http.Request) (*http.Response, error) {
					if n == 1 {
						if err := held.hold(r); err != nil {
							return nil, err
						}
					}
					return nil, errLostResponse
				}}

			r := f.runWith(t, u, hook)
			puts, reads := hook.counts()
			require.Greater(t, puts, 1, "the SDK must have retried the write that went unanswered")
			require.Positive(t, reads, "the run must have read the key back")
			assert.Equal(t, c.direct, r.DirectUpload)
			f.assertKept(t, u, r)

			u.resume = true
			if !c.land {
				r, err := f.run(t, u, nil)
				require.NoError(t, err)
				require.True(t, r.Success, "the resume must finish the upload: %v", r.Errors)
				assert.Zero(t, r.ChunksUploaded, "every chunk was kept, so the resume uploads none")
				f.assertRestores(t, u)
				return
			}
			require.Equal(t, http.StatusOK, held.land(t), "nothing is at the key, so the late PUT is stored")
			f.assertRestores(t, u)
			_, err := f.run(t, u, nil)
			require.Error(t, err, "the late manifest completes the upload; a resume must say so")
			assert.Contains(t, err.Error(), "already completed")
		})
	}
}

// TestUpload_ManifestWriteAnsweredWithAServerErrorThenRefusedIsUnconfirmed
// pins #3136's mixed case. The first attempt of the final manifest's PUT got
// a 5xx, which doesn't say whether S3 stored it, and the retry got a 403.
// The run took the 403 for the write's answer: nothing stored, so it
// cleaned up without reading the key back. A retry's refusal doesn't undo an
// earlier attempt, so the run reads the key back, and finding nothing, keeps
// everything: the first attempt can still be stored.
func TestUpload_ManifestWriteAnsweredWithAServerErrorThenRefusedIsUnconfirmed(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "mixed-3136", false)
	hook := &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
		put: func(n int, r *http.Request) (*http.Response, error) {
			if n == 1 {
				return s3ErrorResponse(r, http.StatusServiceUnavailable, "SlowDown"), nil
			}
			return s3ErrorResponse(r, http.StatusForbidden, "AccessDenied"), nil
		}}

	r := f.runWith(t, u, hook)
	puts, reads := hook.counts()
	require.Equal(t, 2, puts, "the SDK retries the 5xx, and not the 403")
	assert.Positive(t, reads, "an attempt S3 didn't refuse is read back")
	f.assertKept(t, u, r)
	assert.Contains(t, errorsText(r), "AccessDenied")

	u.resume = true
	r, err := f.run(t, u, nil)
	require.NoError(t, err)
	require.True(t, r.Success, "the resume must finish the upload: %v", r.Errors)
	f.assertRestores(t, u)
}

// TestUpload_ManifestWriteRefusedAtEachAttemptIsCleanedUp: S3 answered each
// attempt of the final manifest's PUT with a 4xx, a retried one too
// (RequestTimeout), so nothing is stored and none can be later. The run
// failed, and its cleanup deletes what it stored, as before #3136, without
// reading the key back. So does a store that answers each conditional write
// 501 NotImplemented, as one without conditional writes does: it stored
// nothing either (#3138).
//
// #3137: before it deletes anything, the cleanup HEADs the final manifest's
// keys, as another run of the upload may have stored its manifest there,
// whose objects are at this run's keys. It deletes only once S3 says none
// is: the HEAD is answered as for a principal with s3:ListBucket, and that
// HEAD is the one read of the key. A read-back of the write would be a
// second.
func TestUpload_ManifestWriteRefusedAtEachAttemptIsCleanedUp(t *testing.T) {
	for _, c := range []struct {
		name    string
		status  int
		code    string
		retried bool // the SDK retries the answer
	}{
		{"RequestTimeout, at each attempt", http.StatusBadRequest, "RequestTimeout", true},
		{"501 NotImplemented, a store without conditional writes", http.StatusNotImplemented, "NotImplemented", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLostManifestFixture(t, false)
			u := newLostManifestUpload(t, "refused-3136", false)
			hook := &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
				put: func(_ int, r *http.Request) (*http.Response, error) {
					return s3ErrorResponse(r, c.status, c.code), nil
				},
				// What S3 answers a GET of a missing key without s3:ListBucket.
				// #3137: the cleanup's HEAD goes to S3, which says no manifest is
				// stored, as it does with s3:ListBucket.
				read: func(_ int, r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodHead {
						return nil, nil
					}
					return s3ErrorResponse(r, http.StatusForbidden, "AccessDenied"), nil
				}}

			r := f.runWith(t, u, hook)
			puts, reads := hook.counts()
			if c.retried {
				require.Greater(t, puts, 1, "the SDK must have retried the %s", c.code)
			} else {
				require.Positive(t, puts)
			}
			assert.Equal(t, 1, reads, "a write S3 refused at each attempt is not read back: the one read is the "+
				"cleanup's check for another run's final manifest (#3137)")
			assert.False(t, r.Success)
			assert.False(t, r.Interrupted, "S3 refused each attempt, so the manifest is not stored: the run failed")
			assert.Contains(t, errorsText(r), c.code)
			assert.NotContains(t, errorsText(r), "may or may not be stored")
			assert.Empty(t, f.keys(t, u.prefix), "the failed upload deletes what it stored")
			assert.True(t, r.Cleaned)
		})
	}
}

// closedAddr is the address of a TCP port nothing listens on, so a dial of
// it is refused.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

// refusedDial dials addr, which nothing listens on, for r, and returns the
// dial's error: a request whose connection was never made.
func refusedDial(t *testing.T, r *http.Request, addr string) error {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(r.Context(), "tcp", addr)
	if err == nil {
		_ = conn.Close()
		t.Errorf("a dial of %s must be refused", addr)
		return errLostResponse
	}
	return err
}

// TestUpload_ManifestWriteThatNeverConnectedIsCleanedUp pins the #3136
// review's first finding. Each attempt of the final manifest's PUT failed to
// dial, so none of it was sent, and nothing can be stored. #3136 counted
// such an attempt as one S3 didn't refuse, so the run said the manifest
// "may yet appear" and kept what it stored, which nothing then cleaned up.
// The run failed, and its cleanup deletes what it stored, as before #3136,
// without reading the key back: a network that dropped before the write
// fails the read too, which made the run "may or may not be stored".
//
// #3137: before it deletes anything, the cleanup HEADs the final manifest's
// keys, as another run of the upload may have stored its manifest there,
// whose objects are at this run's keys. That HEAD is the one read of the
// key; a read-back of the write would be a second. When the HEAD can't
// connect either, the cleanup can't tell, so it deletes nothing, and keeps
// the objects and the resume state a resume finishes the upload from.
func TestUpload_ManifestWriteThatNeverConnectedIsCleanedUp(t *testing.T) {
	for _, c := range []struct {
		name      string
		readsFail bool // a read of the key can't connect either
	}{
		{"the key would read back as absent", false},
		{"a read of the key can't connect either", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLostManifestFixture(t, false)
			u := newLostManifestUpload(t, "never-connected-3136", false)
			addr := closedAddr(t)
			hook := &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
				put: func(_ int, r *http.Request) (*http.Response, error) { return nil, refusedDial(t, r, addr) }}
			if c.readsFail {
				hook.read = func(_ int, r *http.Request) (*http.Response, error) { return nil, refusedDial(t, r, addr) }
			}

			r := f.runWith(t, u, hook)
			puts, reads := hook.counts()
			require.Equal(t, 3, puts, "the SDK retries a dial that failed")
			assert.False(t, r.Success)
			assert.False(t, r.Interrupted, "no attempt of the manifest's write was sent: the run failed")
			assert.Contains(t, errorsText(r), "connection refused")
			assert.NotContains(t, errorsText(r), "may or may not be stored")
			if c.readsFail {
				// #3137: the cleanup can't tell whether another run of the
				// upload stored its manifest at the key, so it deletes
				// nothing, and keeps what a resume finishes the upload from.
				assert.Positive(t, reads, "the cleanup checks for another run's final manifest")
				assert.Contains(t, errorsText(r), "cleanup skipped")
				assert.NotEmpty(t, f.keys(t, u.prefix), "a cleanup that can't check deletes nothing")
				assert.True(t, f.exists(f.partialKey(u)), "the partial manifest is kept")
				assert.False(t, r.Cleaned)
				_, serr := resume.LoadState(u.uploadID)
				assert.NoError(t, serr, "and the local resume state is kept")
				return
			}
			assert.Equal(t, 1, reads, "a write that sent nothing is not read back: the one read is the cleanup's "+
				"check for another run's final manifest (#3137)")
			assert.Empty(t, f.keys(t, u.prefix), "the failed upload deletes what it stored")
			assert.True(t, r.Cleaned)
		})
	}
}

// TestUpload_ManifestWriteThatConflictedIsUnconfirmed pins the #3136
// review's second finding. S3 answered the final manifest's CreateOnly PUT
// with 409 ConditionalRequestConflict, another conditional write to the key
// in progress, or 412, an object at the key, and nothing was there when the
// key was read back. #3136 counted each answer as a refusal, and the 404 of
// the write's own read-back as one too, so the run took the write for one
// that stored nothing and cleaned up. Neither is: the object the answer
// says is there, or is about to be, can be this run's manifest, or another
// upload's under this upload ID, which names objects at this run's keys
// (#1436). Nothing is deleted, the resume state is kept, and a resume
// finishes the upload.
func TestUpload_ManifestWriteThatConflictedIsUnconfirmed(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		code   string
	}{
		{"409 ConditionalRequestConflict", http.StatusConflict, "ConditionalRequestConflict"},
		{"412 PreconditionFailed", http.StatusPreconditionFailed, "PreconditionFailed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLostManifestFixture(t, false)
			u := newLostManifestUpload(t, "conflicted-3136", false)
			hook := &manifestKeyHook{next: http.DefaultTransport, key: f.manifestKey(u),
				put: func(_ int, r *http.Request) (*http.Response, error) {
					return s3ErrorResponse(r, c.status, c.code), nil
				}}

			r := f.runWith(t, u, hook)
			puts, reads := hook.counts()
			require.Positive(t, puts)
			require.Positive(t, reads, "the write reads the key back to tell whether the object there is its own")
			f.assertKept(t, u, r)
			assert.Contains(t, errorsText(r), c.code)

			u.resume = true
			r, err := f.run(t, u, nil)
			require.NoError(t, err)
			require.True(t, r.Success, "the resume must finish the upload: %v", r.Errors)
			f.assertRestores(t, u)
		})
	}
}
