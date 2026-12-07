//go:build integration

package cmd

import (
	"context"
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
