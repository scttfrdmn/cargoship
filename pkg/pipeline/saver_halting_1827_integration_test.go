//go:build integration

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// partialPuts counts the PUTs of the partial manifest that reach it, and
// sends each on.
type partialPuts struct {
	next http.RoundTripper
	n    atomic.Int32
}

func (c *partialPuts) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.PartialManifestFileNameGZ) {
		c.n.Add(1)
	}
	return c.next.RoundTrip(r)
}

// haltingRuns is how many times TestSavers_NoSaveOnceHalting runs a saver's
// loop. Without the check after its select, each run saves with probability
// about one half, as select picks among ready cases at random, so all of
// them missing one is a chance of 2^-100.
const haltingRuns = 100

// saverPipeline is a pipeline with one stored file recorded, so its savers
// have something to save, and its first stored chunk already marked: the
// select of a saver's loop then has the first-stored case ready.
func saverPipeline(t *testing.T, f *modeFixture, rt http.RoundTripper) *Pipeline {
	t.Helper()
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })
	p, err := NewPipeline(&PipelineConfig{
		S3Bucket: f.bucket, S3Prefix: fmt.Sprintf("savers-halting-1827-%d", time.Now().UnixNano()), S3Region: f.region,
		UseRealS3: true, S3Client: f.client(rt), S3PartSize: 5 * 1024 * 1024, UploadID: uploadID, SourcePath: t.TempDir(),
		EnableManifest: true, EnablePartialManifest: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
	})
	require.NoError(t, err)
	require.NotNil(t, p.uploadState, "the run saves a local state")
	// A direct file's key, the one form a file entry records (#3168).
	p.manifestBuilder.(*manifest.Builder).AddFile(manifest.FileEntry{Path: "a.txt", Size: 1,
		S3Key: manifest.UploadKey(p.config.S3Prefix, uploadID, DirectFilesSegment+"/a.txt")})
	p.markFirstStored()
	return p
}

// TestSavers_NoSaveOnceHalting pins the #1789 review's nits (#1827 items 1
// and 2). A saver's select can pick the first-stored case, or a tick, while
// haltSavers has begun or the run is cancelled, as it picks among ready cases
// at random. #1779 review round 2 made the partial-manifest saver check both
// after its select, so no save starts then, and nothing pinned the check:
// without it, every test passed. The local-state saver had no such check.
// Each saver's loop runs haltingRuns times here with the first-stored case
// ready and the saver halting or the run cancelled, and must save nothing.
// The control is the same loop, live, which saves.
func TestSavers_NoSaveOnceHalting(t *testing.T) {
	f := newModeFixture(t)
	puts := &partialPuts{next: http.DefaultTransport}
	p := saverPipeline(t, f, puts)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	halted := make(chan struct{})
	close(halted)
	open := p.saversStop

	for _, tc := range []struct {
		name string
		ctx  context.Context
		stop chan struct{}
	}{
		{"halting", context.Background(), halted},
		{"cancelled", cancelled, open},
	} {
		t.Run("partial manifest, "+tc.name, func(t *testing.T) {
			p.saversStop = tc.stop
			before := puts.n.Load()
			for i := 0; i < haltingRuns; i++ {
				p.savePartialManifestPeriodically(tc.ctx)
			}
			assert.Zero(t, puts.n.Load()-before, "no partial-manifest save starts once the savers halt or the run is cancelled")
		})
		t.Run("local state, "+tc.name, func(t *testing.T) {
			_ = resume.DeleteState(p.config.UploadID) // none yet, or a failed subtest's
			p.saversStop = tc.stop
			for i := 0; i < haltingRuns; i++ {
				p.saveLocalStatePeriodically(tc.ctx)
			}
			_, err := resume.LoadState(p.config.UploadID)
			assert.True(t, errors.Is(err, resume.ErrStateNotFound),
				"no local-state save starts once the savers halt or the run is cancelled: %v", err)
		})
	}

	// The control: live, each loop saves at the first stored chunk.
	p.saversStop = make(chan struct{})
	before := puts.n.Load()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.savePartialManifestPeriodically(context.Background())
	}()
	require.Eventually(t, func() bool { return puts.n.Load() > before }, 30*time.Second, 10*time.Millisecond,
		"a live saver saves the partial manifest")
	close(p.saversStop)
	<-done
	_ = resume.DeleteState(p.config.UploadID)
	p.saversStop = make(chan struct{})
	done = make(chan struct{})
	go func() {
		defer close(done)
		p.saveLocalStatePeriodically(context.Background())
	}()
	require.Eventually(t, func() bool {
		_, err := resume.LoadState(p.config.UploadID)
		return err == nil
	}, 30*time.Second, 10*time.Millisecond, "a live saver saves the local state")
	close(p.saversStop)
	<-done
}

// heldSaves is a transport in front of the emulator that holds every PUT of
// the partial manifest until the client gives up on it, and every direct
// file's PUT after the first until the first save's PUT arrives, so that save
// is in flight before the run can end.
type heldSaves struct {
	next  http.RoundTripper
	files atomic.Int32
	saves atomic.Int32
	sent  chan struct{} // closed once the first save's PUT arrives
	once  sync.Once
}

func (h *heldSaves) RoundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/"+DirectFilesSegment+"/"):
		if h.files.Add(1) > 1 {
			select {
			case <-h.sent:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return h.next.RoundTrip(r)
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.PartialManifestFileNameGZ):
		h.saves.Add(1)
		h.once.Do(func() { close(h.sent) })
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return h.next.RoundTrip(r)
}

// TestInterrupt_TakesTwoSaveBoundsAtMost pins the #1789 review's third nit
// (#1827 item 3). interruptSaveTimeout's comment says an interrupt can take up
// to twice the bound to save its state and return: haltSavers waits for the
// save in flight, abandoned at the bound, before the interrupt's own save,
// bounded too, starts. TestInterrupt_ASaveAbandonedAtTheBoundIsWarned held
// only the save in flight, and its took < 2*bound+5s told the bound apart
// only from the 30 s default. Here both saves are held to their bounds, so
// the run takes both, one after the other, and not much more.
//
// #1860: not much more is under half a bound more. It was under three bounds,
// which a run bounding the interrupt's own save at 1.5 bounds passed, at
// 2.51 s. The slowest run measured took 2.032 s, under -race at a load
// average of 30.
func TestInterrupt_TakesTwoSaveBoundsAtMost(t *testing.T) {
	const bound = time.Second
	f := newModeFixture(t)
	held := &heldSaves{next: http.DefaultTransport, sent: make(chan struct{})}
	p, src := periodicSavePipeline(t, f, held, 4, bound)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var took time.Duration
	_ = stdoutOf(t, func() {
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, _ = runClosed(ctx, p, src)
		}()
		select {
		case <-held.sent:
		case <-time.After(30 * time.Second):
			t.Error("the first save of the partial manifest was never sent")
			return
		}
		start := time.Now()
		cancel()
		select {
		case <-finished:
			took = time.Since(start)
		case <-time.After(30 * time.Second):
			t.Error("Run did not return after its context was cancelled")
		}
	})
	t.Logf("the interrupt took %s, at a bound of %s", took, bound)
	assert.Equal(t, int32(2), held.saves.Load(), "the save in flight, then the interrupt's own")
	assert.GreaterOrEqual(t, took, 2*bound, "the interrupt's save starts once the save in flight is abandoned")
	assert.Less(t, took, 2*bound+bound/2, "and the run returns at the second bound")
}
