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
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// holdingEndpointVia is an S3 endpoint in front of the emulator that holds
// every chunk PUT after the first (holdAfterFirstChunk) until release, and
// sends the requests it doesn't hold through next (#1848).
func holdingEndpointVia(t *testing.T, next http.RoundTripper) (endpoint string, hold *holdAfterFirstChunk, release func()) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	hold = &holdAfterFirstChunk{next: next}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = hold
	// A held request waits for its context, which the server doesn't cancel
	// when the client goes before the server read the body: release ends it.
	ch := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(ch) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-ch:
				cancel()
			case <-ctx.Done():
			}
		}()
		proxy.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(func() { release(); srv.Close() })
	return srv.URL, hold, release
}

// interruptedCycle runs a sync cycle under prefix through holdingEndpoint,
// and cancels run's context once the cycle stored its first chunk and saved
// its resume state, as stopping the process leaves it. It returns the
// cycle's upload ID. A cycle that doesn't stop is let finish, and fails the
// test.
func (e *uploadEmulator) interruptedCycle(t *testing.T, prefix string, run func(ctx context.Context, endpoint string) error) string {
	t.Helper()
	return e.interruptedCycleVia(t, prefix, http.DefaultTransport, run)
}

// interruptedCycleVia is interruptedCycle through holdingEndpointVia's next
// (#1848).
func (e *uploadEmulator) interruptedCycleVia(t *testing.T, prefix string, next http.RoundTripper,
	run func(ctx context.Context, endpoint string) error) string {
	t.Helper()
	endpoint, hold, release := holdingEndpointVia(t, next)
	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	done := make(chan error, 1)
	go func() { done <- run(ctx, endpoint) }()
	stateOf := func() string {
		states, _, err := resume.ListStates()
		if err != nil {
			return ""
		}
		for _, s := range states {
			if s.Bucket == e.bucket && s.Prefix == prefix {
				return s.UploadID
			}
		}
		return ""
	}
	var id string
	require.Eventually(t, func() bool { id = stateOf(); return hold.heldRequests() > 0 && id != "" }, 60*time.Second,
		20*time.Millisecond, "the cycle must store its first chunk, and save its state, with a second chunk to hold")
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	interrupt()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		release()
		err = <-done
		t.Fatalf("the cycle didn't stop when its context was cancelled, and ran on to %v", err)
	}
	release()
	require.Error(t, err, "the cycle was interrupted")
	require.True(t, resume.StateExists(id), "the interrupted cycle leaves its resume state: %v", err)
	return id
}

// syncCmdIn runs `cargoship sync SRC s3://bucket/prefix ARGS...` on ctx
// against endpoint.
func (e *uploadEmulator) syncCmdIn(ctx context.Context, t *testing.T, endpoint, src, prefix string, args ...string) error {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL", endpoint)
	// The commands cache their S3 client per bucket; a cached one skips the proxy.
	cargoconfig.ClearGlobalCache()
	defer cargoconfig.ClearGlobalCache()
	var out bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	return c.ExecuteContext(ctx)
}

// assertNoParentSnapshot checks that a cycle that completed, upload id, left
// no snapshot of the version it built on: there's no state to resume it from.
func assertNoParentSnapshot(t *testing.T, id string) {
	t.Helper()
	snap, err := resume.LoadParentSnapshot(id)
	require.NoError(t, err)
	assert.Nil(t, snap, "a cycle that completed leaves no snapshot")
}

// syncCycles1773 are the cycles #1773 covers: sync's and ghostship run's,
// one that reads S3 and, since #1848, a write-only one on its manifest cache.
// Each stores a source as two versions and interrupts a third on the second,
// and returns the prefix, the second version and the interrupted cycle's
// upload ID.
var syncCycles1773 = []struct {
	name string
	run  func(t *testing.T, e *uploadEmulator, n int) (prefix, parent, id string)
}{
	{"cargoship sync", func(t *testing.T, e *uploadEmulator, n int) (string, string, string) {
		prefix := fmt.Sprintf("sync-1773-%d", n)
		src := interruptedSource(t)
		require.NoError(t, e.sync(t, src, prefix))
		rewriteVersion(t, src, "v2")
		require.NoError(t, e.sync(t, src, prefix))
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 2)
		assertNoParentSnapshot(t, vs[1].UploadID)
		rewriteVersion(t, src, "v3")
		id := e.interruptedCycle(t, prefix, func(ctx context.Context, endpoint string) error {
			return e.syncCmdIn(ctx, t, endpoint, src, prefix)
		})
		t.Setenv("AWS_ENDPOINT_URL", substrateURL)
		return prefix, vs[1].UploadID, id
	}},
	{"a ghostship cycle", func(t *testing.T, e *uploadEmulator, _ int) (string, string, string) {
		ctx := context.Background()
		src := interruptedSource(t)
		p := fleetCycleParams(t, e, src, e.s3)
		_, err := runOneSync(ctx, p)
		require.NoError(t, err)
		rewriteVersion(t, src, "v2")
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.Equal(t, deltaSourceS3, res.DeltaSource)
		assert.Empty(t, res.ParentWarning)
		assertNoParentSnapshot(t, res.Result.UploadID)
		rewriteVersion(t, src, "v3")
		id := e.interruptedCycle(t, p.prefix, func(ctx context.Context, endpoint string) error {
			held := p
			held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
			_, err := runOneSync(ctx, held)
			return err
		})
		return p.prefix, res.Result.UploadID, id
	}},
	// #1848 item 5: a write-only writer's cycle, which diffs against its
	// manifest cache since it can't read its manifests, snapshots the version
	// it builds on by listing its own prefix.
	{"a write-only ghostship cycle on its manifest cache", func(t *testing.T, e *uploadEmulator, _ int) (string, string, string) {
		ctx := context.Background()
		src := interruptedSource(t)
		p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
		_, err := runOneSync(ctx, p)
		require.NoError(t, err)
		rewriteVersion(t, src, "v2")
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.Equal(t, deltaSourceCache, res.DeltaSource)
		assert.Empty(t, res.ParentWarning)
		assertNoParentSnapshot(t, res.Result.UploadID)
		rewriteVersion(t, src, "v3")
		id := e.interruptedCycle(t, p.prefix, func(ctx context.Context, endpoint string) error {
			held := p
			held.s3Client = fleetRoleS3(s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) }),
				"writers/w1", nil)
			_, err := runOneSync(ctx, held)
			return err
		})
		return p.prefix, res.Result.UploadID, id
	}},
}

// TestResume_AnInterruptedSyncCycleComparesItsParentWithTheCycles pins
// #1773: a sync cycle took a snapshot of the version it builds on when it
// started, as `upload --incremental` does, and didn't save it. A
// `cargoship resume` of the interrupted cycle could only take one of its own
// and warn that the cycle saved none, so a prune that rewrote the version
// between the interruption and the resume wasn't seen, and the resume
// recorded a version on it. The cycle saves its snapshot now, and the resume
// compares the version with it.
func TestResume_AnInterruptedSyncCycleComparesItsParentWithTheCycles(t *testing.T) {
	n := 0
	for _, c := range syncCycles1773 {
		t.Run(c.name+"/the parent as the cycle found it", func(t *testing.T) {
			e := newUploadEmulator(t)
			n++
			prefix, parent, id := c.run(t, e, n)
			snap, err := resume.LoadParentSnapshot(id)
			require.NoError(t, err)
			require.NotNil(t, snap, "the interrupted cycle saved the version it builds on as it found it")
			assert.Equal(t, parent, snap.UploadID)
			assert.False(t, snap.TakenByResume)

			out, err := runResumeCmd(t, id)
			t.Log(out)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "no snapshot of the version it builds on")
			assert.NotContains(t, out, "isn't seen")
			assert.Contains(t, versionsUnder(t, e, prefix), id, "the resume records the version")
		})
		for i, change := range parentChanges {
			t.Run(c.name+"/"+change.name+" before the resume", func(t *testing.T) {
				e := newUploadEmulator(t)
				n++
				prefix, parent, id := c.run(t, e, n)
				require.NoError(t, change.act(t, e, prefix, parent)())

				out, err := runResumeCmd(t, id)
				t.Log(out)
				require.Error(t, err, "a resume must not record a version on a parent that changed since the cycle started: %s", out)
				assert.NotContains(t, versionsUnder(t, e, prefix), id, "no version is recorded")
				if i == 0 {
					// A deleted parent's manifest is gone, which a resume sees
					// without a snapshot.
					return
				}
				var changed *parentChangedError
				assert.True(t, errors.As(err, &changed), "%v", err)
				assert.ErrorContains(t, err, parent)
				assert.NotContains(t, out, "no snapshot of the version it builds on")
			})
		}
	}
}
