//go:build integration && unix

package cmd

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// lockStateDir1965 makes the resume state directory one the cycle can't
// remove a file from, from now until the test ends. SaveState makes it the
// user's again (0700) before it writes, so a mark of a state completed
// (#1438) works, unless tmp, the state's temp file, is jammed too.
func lockStateDir1965(t *testing.T, dir, tmp string) {
	t.Helper()
	if tmp != "" {
		if err := os.MkdirAll(filepath.Join(tmp, "cargoship-test-1965"), 0o700); err != nil {
			t.Errorf("jam the state's temp file: %v", err)
		}
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Errorf("lock the state directory: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
		if tmp != "" {
			_ = os.RemoveAll(tmp)
		}
	})
}

// afterStateSaved sends every chunk PUT on through next, but holds the
// chunks after the first until the cycle saved its resume state in dir,
// which it does once it stored its first chunk (#1244). #3098: the cycle
// stores this source's chunks in little time, and halts its saver once
// every chunk is in (haltSavers); a saver the runner hadn't run by then
// never saved the state, so the cycle completed with no state for the test
// to lock in. held is set once a chunk waited.
type afterStateSaved struct {
	t     *testing.T
	dir   string
	next  http.RoundTripper
	mu    sync.Mutex
	first string // the first chunk's path
	held  atomic.Bool
}

func (h *afterStateSaved) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunk-") {
		h.mu.Lock()
		if h.first == "" {
			h.first = r.URL.Path // and its parts', if it has any
		}
		later := r.URL.Path != h.first
		h.mu.Unlock()
		if later {
			h.held.Store(true)
			state := filepath.Join(h.dir, uploadIDIn(r.URL.Path)+resume.StateFileExtension)
			assert.Eventually(h.t, func() bool {
				_, err := os.Stat(state) // renamed into place whole
				return err == nil
			}, time.Minute, 5*time.Millisecond, "the cycle saves its state once it stored its first chunk")
		}
	}
	return h.next.RoundTrip(r)
}

// stateSaved1965 reports whether upload id's state file is in dir.
func stateSaved1965(dir, id string) bool {
	_, err := os.Stat(filepath.Join(dir, id+resume.StateFileExtension))
	return err == nil
}

// TestRunOneSync_ACompletedCycleWhoseStateCantBeRemovedNorMarkedNamesNoResume
// pins #1965 review I1. A cycle that completed, but could neither delete its
// state nor mark it completed (#1438), as when Windows AV holds the file or
// it is immutable, leaves a state that reads as one to resume. The cycle
// asked resumableState on every exit, success too, so it named the snapshot
// it couldn't save in its heartbeat, "so a resume of this cycle … doesn't
// see a rewrite of it", and the agent logged nothing. A cycle that completed
// left nothing to resume, whatever its state file says.
func TestRunOneSync_ACompletedCycleWhoseStateCantBeRemovedNorMarkedNamesNoResume(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes a file from a directory it can't write")
	}
	ctx := context.Background()
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	p := fleetCycleParams(t, e, src, e.s3)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	rewriteVersion(t, src, "v2")

	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	// The snapshot is saved before the cycle stores anything, and the state
	// once it stored its first chunk: the directory is back by then.
	restore := breakStateDir1848(t)
	var id string
	var stated bool
	lock := func(r *http.Request) {
		id = uploadIDIn(r.URL.Path)
		stated = stateSaved1965(dir, id)
		lockStateDir1965(t, dir, filepath.Join(dir, id+resume.StateTempExtension))
	}
	t.Cleanup(func() {
		if id != "" {
			_ = os.Chmod(dir, 0o700)
			_ = resume.RemoveStateAsAsked(id, io.Discard)
		}
	})
	// #3098: the lock comes after the state's save.
	gate := &afterStateSaved{t: t, dir: dir, next: &onFinalManifest{next: http.DefaultTransport, hook: lock}}
	rt := &onFirstChunk{hook: func(*http.Request) { restore() }, next: gate}
	held := p
	held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(proxiedEndpoint(t, rt)) })
	res, err := runOneSync(ctx, held)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	require.Equal(t, res.Result.UploadID, id, "the cycle stored its final manifest")
	require.True(t, gate.held.Load(), "a chunk after the first waited for the state's save")
	require.True(t, stated, "the cycle saved its state before it stored its final manifest")
	st, err := resume.LoadState(id)
	require.NoError(t, err, "the state stays, readable")
	require.False(t, st.IsComplete(), "neither deleted nor marked completed")
	assert.Empty(t, res.ParentWarning, "the heartbeat says nothing of a resume of a cycle that completed")
	assert.Contains(t, res.SnapshotNote, "the snapshot of the version this cycle builds on (upload ")
	assert.Contains(t, res.SnapshotNote, snapshotNote1848, "the agent logs it")
	assert.Contains(t, res.SnapshotNote, "the cycle completed, so it left nothing to resume")
}

// TestRunOneSync_ASnapshotBesideAStateMarkedCompletedIsRemoved pins #1965
// review N3. A cycle that completed but couldn't delete its state marks it
// completed (#1438), and nothing resumes it, so the snapshot of the version
// the cycle builds on goes when the cycle ends. It was kept for as long as
// any state file was, as if a resume would compare the version with it.
func TestRunOneSync_ASnapshotBesideAStateMarkedCompletedIsRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes a file from a directory it can't write")
	}
	ctx := context.Background()
	e := newUploadEmulator(t)
	// Chunked, so the cycle saves its state once it stored its first chunk.
	src := interruptedSource(t)
	p := fleetCycleParams(t, e, src, e.s3)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	rewriteVersion(t, src, "v2")

	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	var id string
	var saved, stated bool
	lock := func(r *http.Request) {
		id = uploadIDIn(r.URL.Path)
		snap, err := resume.LoadParentSnapshot(id)
		saved = err == nil && snap != nil
		stated = stateSaved1965(dir, id)
		lockStateDir1965(t, dir, "")
	}
	t.Cleanup(func() {
		if id != "" {
			_ = os.Chmod(dir, 0o700)
			_ = resume.RemoveStateAsAsked(id, io.Discard)
		}
	})
	// #3098: the lock comes after the state's save.
	gate := &afterStateSaved{t: t, dir: dir, next: &onFinalManifest{next: http.DefaultTransport, hook: lock}}
	held := p
	held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) {
		o.BaseEndpoint = aws.String(proxiedEndpoint(t, gate))
	})
	res, err := runOneSync(ctx, held)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	require.Equal(t, res.Result.UploadID, id, "the cycle stored its final manifest")
	require.True(t, saved, "the cycle saved the snapshot")
	require.True(t, gate.held.Load(), "a chunk after the first waited for the state's save")
	require.True(t, stated, "the cycle saved its state before it stored its final manifest")
	st, err := resume.LoadState(id)
	require.NoError(t, err, "the state couldn't be deleted")
	require.True(t, st.IsComplete(), "and was marked completed")
	snap, err := resume.LoadParentSnapshot(id)
	require.NoError(t, err)
	assert.Nil(t, snap, "nothing resumes a state marked completed, so its snapshot goes with the cycle")
	assert.NotContains(t, res.ParentWarning, "failed to delete parent snapshot")
}
