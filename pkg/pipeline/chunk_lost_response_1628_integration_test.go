//go:build integration

package pipeline

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loseChunkResponse stores the first chunk PUT, then loses its response, and
// every retry's, which never reaches S3: S3 holds the chunk, and the upload
// counts it as failed.
type loseChunkResponse struct {
	next http.RoundTripper

	mu     sync.Mutex
	victim string // the chunk's URL path
	puts   int
	stored bool
}

func (l *loseChunkResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/chunk-") {
		return l.next.RoundTrip(r)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.victim == "" {
		l.victim = r.URL.Path
	}
	if r.URL.Path != l.victim {
		return l.next.RoundTrip(r)
	}
	l.puts++
	if l.puts == 1 {
		resp, err := l.next.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		l.stored = resp.StatusCode == http.StatusOK
	} else if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	return nil, errLostResponse
}

// TestCleanupOnFailure_DeletesAChunkWhoseResponseWasLost pins #1628 (item 3),
// the chunk side of #1622: S3 stored a chunk, but the response to its PUT was
// lost, and to every retry. The chunk counted as failed, so the uploader never
// tracked its key; only a stored chunk's key was tracked. The failed run's
// cleanup then deleted every other object and said "Cleanup complete", and
// the stored chunk stayed in S3, billed, with no manifest to find it by.
func TestCleanupOnFailure_DeletesAChunkWhoseResponseWasLost(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "lost-chunk", false)
	lose := &loseChunkResponse{next: http.DefaultTransport}
	client := s3.NewFromConfig(f.cfg, func(o *s3.Options) {
		o.UsePathStyle = substrateURL != ""
		o.HTTPClient = &http.Client{Transport: lose}
		o.RetryMaxAttempts = 3
	})
	p, err := NewPipeline(f.config(u, client))
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, u.src)
	require.NoError(t, err)
	require.NotNil(t, r)
	lose.mu.Lock()
	stored, puts, victim := lose.stored, lose.puts, lose.victim
	lose.mu.Unlock()
	require.True(t, stored, "the test must have stored the first chunk PUT")
	require.Greater(t, puts, 1, "the SDK must have retried the PUT whose response was lost")

	assert.False(t, r.Success, "the chunk's upload failed, as far as the run can tell")
	assert.False(t, r.Interrupted)
	assert.Nil(t, r.CleanupError())
	assert.Empty(t, f.keys(t, u.prefix), "the failed upload's cleanup must delete the chunk S3 stored too (%s)", victim)
	// #2880 review, round 6: a PUT whose response was lost can be stored
	// after the cleanup's listing and delete, so the run isn't counted as
	// cleaned, and its budget reservation stays.
	assert.False(t, r.Cleaned, "a PUT S3 never answered may land after the cleanup")
	// Round 6 follow-up: so the run may have stored data, though as far as
	// it knows it stored none, and its cleanup removed its resume state.
	assert.True(t, r.SentUnanswered, "the chunk's PUT was never answered as stored")
	assert.True(t, r.ResumeStateRemoved, "a fresh run's cleanup removes its resume state")
}
