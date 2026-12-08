//go:build integration && unix

package cmd

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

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
	lock := func(r *http.Request) {
		id = uploadIDIn(r.URL.Path)
		lockStateDir1965(t, dir, filepath.Join(dir, id+resume.StateTempExtension))
	}
	t.Cleanup(func() {
		if id != "" {
			_ = os.Chmod(dir, 0o700)
			_ = resume.DeleteState(id)
		}
	})
	rt := &onFirstChunk{hook: func(*http.Request) { restore() },
		next: &onFinalManifest{next: http.DefaultTransport, hook: lock}}
	held := p
	held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(proxiedEndpoint(t, rt)) })
	res, err := runOneSync(ctx, held)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	require.Equal(t, res.Result.UploadID, id, "the cycle stored its final manifest")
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
	var saved bool
	lock := func(r *http.Request) {
		id = uploadIDIn(r.URL.Path)
		snap, err := resume.LoadParentSnapshot(id)
		saved = err == nil && snap != nil
		lockStateDir1965(t, dir, "")
	}
	t.Cleanup(func() {
		if id != "" {
			_ = os.Chmod(dir, 0o700)
			_ = resume.DeleteState(id)
		}
	})
	held := p
	held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) {
		o.BaseEndpoint = aws.String(proxiedEndpoint(t, &onFinalManifest{next: http.DefaultTransport, hook: lock}))
	})
	res, err := runOneSync(ctx, held)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	require.Equal(t, res.Result.UploadID, id, "the cycle stored its final manifest")
	require.True(t, saved, "the cycle saved the snapshot")
	st, err := resume.LoadState(id)
	require.NoError(t, err, "the state couldn't be deleted")
	require.True(t, st.IsComplete(), "and was marked completed")
	snap, err := resume.LoadParentSnapshot(id)
	require.NoError(t, err)
	assert.Nil(t, snap, "nothing resumes a state marked completed, so its snapshot goes with the cycle")
	assert.NotContains(t, res.ParentWarning, "failed to delete parent snapshot")
}
