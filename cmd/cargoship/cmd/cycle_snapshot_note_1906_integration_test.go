//go:build integration

package cmd

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// onFinalManifest calls hook once, as the run stores its final manifest.
type onFinalManifest struct {
	next http.RoundTripper
	once sync.Once
	hook func(r *http.Request)
}

func (h *onFinalManifest) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ) {
		h.once.Do(func() { h.hook(r) })
	}
	return h.next.RoundTrip(r)
}

// TestRunOneSync_ACompletedCycleWhoseStateStaysIsntNamedAsResumable pins
// #1906: a cycle names a snapshot it couldn't save in its heartbeat only
// when it left a state a resume takes up. It counted any state file left,
// and a completed cycle whose state couldn't be deleted leaves one, marked
// completed (#1438) or unreadable, that nothing resumes. Its warning then
// told of "a resume of this cycle" that no command runs. The agent logs the
// note instead.
func TestRunOneSync_ACompletedCycleWhoseStateStaysIsntNamedAsResumable(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, files1906)
	p := fleetCycleParams(t, e, src, e.s3)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 1906 a, v2\n", time.Now().Add(-time.Hour))

	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	restore := breakStateDir1848(t) // the snapshot can't be saved
	var jammed string
	jam := func(r *http.Request) {
		// The state directory is back, and a non-empty directory where the
		// state goes, which the cycle can't remove, nor read or mark completed.
		restore()
		jammed = filepath.Join(dir, uploadIDIn(r.URL.Path)+resume.StateFileExtension)
		_ = os.Remove(jammed)
		if err := os.MkdirAll(filepath.Join(jammed, "cargoship-test-1906"), 0o700); err != nil {
			t.Errorf("jam the state's path: %v", err)
		}
	}
	t.Cleanup(func() {
		if jammed != "" {
			_ = os.RemoveAll(jammed)
		}
	})
	held := p
	endpoint := proxiedEndpoint(t, &onFinalManifest{next: http.DefaultTransport, hook: jam})
	held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
	res, err := runOneSync(ctx, held)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	require.NotEmpty(t, jammed, "the cycle stored its final manifest")
	require.True(t, resume.StateExists(res.Result.UploadID), "a state is left")
	assert.NotContains(t, res.ParentWarning, "couldn't be saved", "nothing resumes the state it left")
	assert.Contains(t, res.SnapshotNote, "couldn't be saved", "the agent logs it")
}

// TestRunOneSync_AnInterruptedCycleThatLeftNoStateNamesNoResume pins #1965
// review N1 and N2 at the cycle's failure exit. A cycle that couldn't save
// the snapshot of the version it builds on, and was interrupted with no state
// a resume takes up, here a non-empty directory where the state goes, has
// nothing to resume: its error doesn't tell of "a resume of this cycle". The
// note went nowhere then, so a state directory that stayed broken, which
// makes every interrupted cycle upload again what it stored, showed nowhere.
// The cycle's result carries it, for the agent to log.
func TestRunOneSync_AnInterruptedCycleThatLeftNoStateNamesNoResume(t *testing.T) {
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
	endpoint, hold, release := holdingEndpointVia(t, &onFirstChunk{next: http.DefaultTransport,
		hook: func(*http.Request) { restore() }})
	cycleCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	held := p
	held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
	type outcome struct {
		res *syncRunResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := runOneSync(cycleCtx, held)
		done <- outcome{res, err}
	}()
	var id string
	require.Eventually(t, func() bool {
		states, _, err := resume.ListStates()
		if err != nil {
			return false
		}
		for _, s := range states {
			if s.Bucket == e.bucket && s.Prefix == p.prefix {
				id = s.UploadID
			}
		}
		return hold.heldRequests() > 0 && id != ""
	}, 60*time.Second, 20*time.Millisecond, "the cycle must store its first chunk, and save its state, with a second chunk to hold")
	// A non-empty directory in the state's place, which the cycle can't read,
	// nor save the state over.
	jammed := filepath.Join(dir, id+resume.StateFileExtension)
	require.NoError(t, os.Remove(jammed))
	require.NoError(t, os.MkdirAll(filepath.Join(jammed, "cargoship-test-1965"), 0o700))
	t.Cleanup(func() { _ = os.RemoveAll(jammed) })
	interrupt()
	var o outcome
	select {
	case o = <-done:
	case <-time.After(30 * time.Second):
		release()
		o = <-done
		t.Fatalf("the cycle didn't stop when its context was cancelled, and ran on to %v", o.err)
	}
	release()
	require.Error(t, o.err, "the cycle was interrupted")
	require.False(t, resumableState(id), "it left no state a resume takes up")
	t.Log(o.err)
	assert.NotContains(t, o.err.Error(), "so a resume of this cycle", "nothing resumes it")
	assert.NotContains(t, o.err.Error(), snapshotNote1848)
	require.NotNil(t, o.res, "the note goes with the failure, for the agent to log")
	assert.Contains(t, o.res.SnapshotNote, "the snapshot of the version this cycle builds on (upload ")
	assert.Contains(t, o.res.SnapshotNote, snapshotNote1848)
	assert.Contains(t, o.res.SnapshotNote, "the cycle failed, and left no local resume state either")
	assert.NotContains(t, o.res.SnapshotNote, "so a resume of this cycle")
}

// failUploads answers every PUT of an object under an uploads/ root with a
// 400, which the SDK doesn't retry, so the cycle fails.
type failUploads struct{ next http.RoundTripper }

func (f failUploads) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/uploads/") {
		return f.next.RoundTrip(r)
	}
	if r.Body != nil {
		_ = r.Body.Close()
	}
	const body = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidRequest</Code>` +
		`<Message>cargoship-test 1965: refused</Message></Error>`
	return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Proto: "HTTP/1.1",
		ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Type": []string{"application/xml"}},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
}

// TestGhostshipRun_AFailedCycleThatLeftNoStateLogsItsNoteAtWarn pins #1965
// review N2 in the agent: a cycle that failed, couldn't save the snapshot of
// the version it builds on, and left no state either, because the state
// directory stayed broken, logs the note at warn. That directory makes every
// interrupted cycle upload again what it stored. Its heartbeat's last_error
// says nothing of a resume.
func TestGhostshipRun_AFailedCycleThatLeftNoStateLogsItsNoteAtWarn(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, files1906)
	cache := t.TempDir()
	run := func() (string, error) {
		t.Helper()
		return runGhostship(t, "run", src, "s3://"+e.bucket+"/snap", "--writer-id", "w1", "--once",
			"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache)
	}
	out, err := run()
	require.NoError(t, err, out)
	touchFile(t, src, "a.txt", "cargoship-test 1906 a, v2\n", time.Now().Add(-time.Hour))
	breakStateDir1848(t)
	t.Setenv("AWS_ENDPOINT_URL", proxiedEndpoint(t, failUploads{next: http.DefaultTransport}))
	out, err = run()
	t.Log(out)
	require.Error(t, err, "the cycle failed")

	failed := logLine1854(out, "sync cycle failed")
	require.NotEmpty(t, failed, out)
	assert.NotContains(t, failed, "so a resume of this cycle", "nothing resumes it")
	line := logLine1854(out, "parent snapshot")
	require.NotEmpty(t, line, "the agent logs the note:\n%s", out)
	assert.Contains(t, line, "level=WARN")
	assert.Contains(t, line, "the snapshot of the version this cycle builds on (upload ")
	assert.Contains(t, line, snapshotNote1848)
	assert.Contains(t, line, "the cycle failed, and left no local resume state either")
	st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, pipeline.WriterPrefix("snap", "w1"))
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, st.Sources, 1)
	assert.NotEmpty(t, st.Sources[0].LastError)
	assert.NotContains(t, st.Sources[0].LastError, "so a resume of this cycle")
}

// files1906 is the source tree of #1906's tests.
var files1906 = map[string]string{"a.txt": "cargoship-test 1906 a\n", "b.txt": "cargoship-test 1906 b\n"}

// TestSync_AnUnsavedSnapshotIsASyncs pins #1906's K10 and K11 at sync's call
// of saveParentSnapshot: the note of a snapshot a sync couldn't save names
// the version the sync builds on and a resume of the sync, not an upload's
// (with its --prev-manifest) nor a cycle's. A sync prints it on stderr when
// it starts, so a sync that completes shows it too. A resume without the
// snapshot sees the version deleted, and its data objects gone (#1746); only
// a rewrite before the resume goes unseen, which the note says now.
func TestSync_AnUnsavedSnapshotIsASyncs(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, files1906)
	const prefix = "snapshot-1906"
	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
	require.NoError(t, err, out)
	v1 := syncUploadIDs(t, e, prefix)
	require.Len(t, v1, 1)

	touchFile(t, src, "a.txt", "cargoship-test 1906 a, v2\n", time.Now().Add(-time.Hour))
	breakStateDir1848(t)
	out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
	require.NoError(t, err, out)
	t.Log(out)
	require.Len(t, syncUploadIDs(t, e, prefix), 2, "the sync completes")
	assert.Contains(t, out, "⚠️  the snapshot of the version this sync builds on (upload "+v1[0]+") couldn't be saved (")
	assert.Contains(t, out, "), so a resume of this sync doesn't see a rewrite of it made before the resume, by "+
		"`dataset prune` or `balance --execute`\n")
}

// TestGhostshipRun_AnUnsavedSnapshotOfACompletedCycleIsLogged pins #1906's
// last item: a cycle that completes leaves nothing to resume, so its
// heartbeat says nothing of a snapshot it couldn't save (#1848). It dropped
// the note from the log too, so a state directory that stayed broken, where
// neither the snapshot nor the cycle's state could be saved, showed nowhere.
// The agent logs it at info.
func TestGhostshipRun_AnUnsavedSnapshotOfACompletedCycleIsLogged(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, files1906)
	cache := t.TempDir()
	run := func() string {
		t.Helper()
		out, err := runGhostship(t, "run", src, "s3://"+e.bucket+"/snap", "--writer-id", "w1", "--once",
			"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache)
		require.NoError(t, err, out)
		return out
	}
	run()
	touchFile(t, src, "a.txt", "cargoship-test 1906 a, v2\n", time.Now().Add(-time.Hour))
	breakStateDir1848(t)
	out := run()
	t.Log(out)

	line := logLine1854(out, "parent snapshot")
	require.NotEmpty(t, line, "the agent logs the note:\n%s", out)
	assert.Contains(t, line, "level=INFO")
	assert.Contains(t, line, "the snapshot of the version this cycle builds on (upload ")
	assert.Contains(t, line, "couldn't be saved")
	assert.Contains(t, line, "the cycle completed, so it left nothing to resume")
	assert.NotContains(t, line, "so a resume of this cycle", "there is no resume of a cycle that completed")
	st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, pipeline.WriterPrefix("snap", "w1"))
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, st.Sources, 1)
	assert.NotContains(t, st.Sources[0].Warning, "couldn't be saved", "the heartbeat says nothing of it, as before")
}
