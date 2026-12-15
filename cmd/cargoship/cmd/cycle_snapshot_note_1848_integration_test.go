//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// snapshotNote1848 is what a cycle says of a snapshot of the version it
// builds on that it couldn't save, past the version's name.
const snapshotNote1848 = "couldn't be saved"

// onFirstChunk runs hook once, on the first chunk PUT, before it sends the
// request on through next.
type onFirstChunk struct {
	next http.RoundTripper
	once sync.Once
	hook func(r *http.Request)
}

func (h *onFirstChunk) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunk-") {
		h.once.Do(func() { h.hook(r) })
	}
	return h.next.RoundTrip(r)
}

// proxiedEndpoint is an S3 endpoint in front of the emulator that sends
// every request through rt.
func proxiedEndpoint(t *testing.T, rt http.RoundTripper) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = rt
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv.URL
}

// uploadIDIn is the upload ID in an object key's path, after "/uploads/".
func uploadIDIn(path string) string {
	_, rest, _ := strings.Cut(path, "/uploads/")
	id, _, _ := strings.Cut(rest, "/")
	return id
}

// TestRunOneSync_AnUnsavedSnapshotIsNamedWhenTheCycleCanBeResumed pins #1848
// item 2. A ghostship cycle saves a snapshot of the version it builds on, so
// a `cargoship resume` of the cycle, if it is interrupted, compares the
// version with it (#1773). When the snapshot couldn't be saved, the cycle
// said so in its heartbeat warning, "a resume of this upload doesn't see a
// change to it", but only when it completed, which leaves nothing to resume.
// The cycle that can be resumed, the one that failed, dropped the note with
// its result. The note now goes with the failure of a cycle that left a state
// to resume from, and a cycle that completed doesn't make it.
func TestRunOneSync_AnUnsavedSnapshotIsNamedWhenTheCycleCanBeResumed(t *testing.T) {
	ctx := context.Background()
	cycle := func(t *testing.T, e *uploadEmulator) syncRunParams {
		t.Helper()
		src := interruptedSource(t)
		p := fleetCycleParams(t, e, src, e.s3)
		_, err := runOneSync(ctx, p)
		require.NoError(t, err)
		rewriteVersion(t, src, "v2")
		return p
	}

	t.Run("a cycle that completes", func(t *testing.T) {
		e := newUploadEmulator(t)
		p := cycle(t, e)
		restore := breakStateDir1848(t)
		res, err := runOneSync(ctx, p)
		restore()
		require.NoError(t, err)
		require.NotNil(t, res.Result)
		assert.NotContains(t, res.ParentWarning, snapshotNote1848, "a cycle that completed can't be resumed")
		assert.False(t, resume.StateExists(res.Result.UploadID))
	})

	t.Run("an interrupted cycle", func(t *testing.T) {
		e := newUploadEmulator(t)
		p := cycle(t, e)
		// The snapshot is saved before the cycle stores anything, and the
		// state once it stored its first chunk: the directory is back by then.
		restore := breakStateDir1848(t)
		var cycleErr error
		id := e.interruptedCycleVia(t, p.prefix, &onFirstChunk{next: http.DefaultTransport, hook: func(*http.Request) { restore() }},
			func(ctx context.Context, endpoint string) error {
				held := p
				held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
				_, cycleErr = runOneSync(ctx, held)
				return cycleErr
			})
		snap, err := resume.LoadParentSnapshot(id)
		require.NoError(t, err)
		require.Nil(t, snap, "the snapshot couldn't be saved")
		require.Error(t, cycleErr)
		// #2314: an interrupted cycle's error says so, and what the agent does next.
		assert.Regexp(t, `^cycle upload `+id+` interrupted \(context canceled\): `, cycleErr.Error(), "still the cycle's error, first")
		assert.ErrorContains(t, cycleErr, snapshotNote1848, "the heartbeat's last_error says what a resume won't see")
		assert.ErrorContains(t, cycleErr, "the snapshot of the version this cycle builds on (upload ")
		assert.ErrorContains(t, cycleErr, "so a resume of this cycle (upload "+id+") doesn't see a rewrite of it made "+
			"before the resume, by `dataset prune` or `balance --execute`", "named as a cycle's, whose resume is the agent's upload")
		assert.NotContains(t, cycleErr.Error(), "--prev-manifest", "an upload's flag, which a cycle doesn't take")
	})

	t.Run("a cycle that completes, whose snapshot couldn't be removed", func(t *testing.T) {
		e := newUploadEmulator(t)
		p := cycle(t, e)
		dir, err := resume.GetStateDir()
		require.NoError(t, err)
		// A non-empty directory in the snapshot's place, which a remove of
		// the file can't take.
		var stuck string
		jam := func(r *http.Request) {
			stuck = filepath.Join(dir, uploadIDIn(r.URL.Path)+resume.ParentSnapshotExtension)
			if err := os.Remove(stuck); err != nil {
				t.Errorf("the snapshot the cycle saved: %v", err)
			}
			if err := os.MkdirAll(filepath.Join(stuck, "cargoship-test-1848"), 0o700); err != nil {
				t.Errorf("jam the snapshot's path: %v", err)
			}
		}
		t.Cleanup(func() {
			if stuck != "" {
				_ = os.RemoveAll(stuck)
			}
		})
		endpoint := proxiedEndpoint(t, &onFirstChunk{next: http.DefaultTransport, hook: jam})
		held := p
		held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
		res, err := runOneSync(ctx, held)
		require.NoError(t, err)
		require.NotNil(t, res.Result)
		require.NotEmpty(t, stuck, "the cycle stored a chunk")
		assert.Contains(t, res.ParentWarning, "failed to delete parent snapshot",
			"what's left behind is named either way, in the heartbeat's warning")
		assert.NotContains(t, res.ParentWarning, snapshotNote1848)
	})
}
