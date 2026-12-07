//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// failAfterFirstChunk is a transport in front of the emulator that stores
// the first chunk a run PUTs and refuses each one after it with 403
// AccessDenied, which the SDK doesn't retry: a cycle that fails after its
// first chunk is stored, as on a link that drops. It records the uploads it
// stored a chunk of. A cycle's state is saved once a chunk is stored, by the
// pipeline's savers, so a refusal waits for it: the failure the issue is
// about is one that left a state.
type failAfterFirstChunk struct {
	next   http.RoundTripper
	mu     sync.Mutex
	chunks int
	stored []string
}

func (f *failAfterFirstChunk) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/chunk-") {
		return f.next.RoundTrip(r)
	}
	f.mu.Lock()
	f.chunks++
	first := f.chunks == 1
	if first {
		f.stored = append(f.stored, uploadIDIn(r.URL.Path))
	}
	f.mu.Unlock()
	if first {
		return f.next.RoundTrip(r)
	}
	for deadline := time.Now().Add(30 * time.Second); !resume.StateExists(uploadIDIn(r.URL.Path)) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>cargoship-test 1907</Message></Error>`
	return &http.Response{
		StatusCode: http.StatusForbidden, Status: "403 Forbidden", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:  http.Header{"Content-Type": []string{"application/xml"}},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: r, ContentLength: int64(len(body)),
	}, nil
}

// retireAgent1907 runs `ghostship run --once` cycles of one watch path, as
// an agent's cycles, against the emulator. The test binary's state
// directory is shared, so each agent is a writer of its own.
type retireAgent1907 struct {
	e      *uploadEmulator
	src    string
	base   string
	writer string
	args   []string
}

func newRetireAgent1907(t *testing.T, name string) *retireAgent1907 {
	t.Helper()
	e := newUploadEmulator(t)
	a := &retireAgent1907{e: e, src: interruptedSource(t), base: "s3://" + e.bucket + "/" + name,
		writer: fmt.Sprintf("%s-%x", name, time.Now().UnixNano())}
	a.args = []string{"run", a.src, a.base, "--writer-id", a.writer, "--once", "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir()}
	return a
}

// prefix is where the agent's writer stores its uploads.
func (a *retireAgent1907) prefix() string {
	return strings.TrimPrefix(a.base, "s3://"+a.e.bucket+"/") + "/writers/" + a.writer
}

// cycle runs one cycle, through endpoint.
func (a *retireAgent1907) cycle(t *testing.T, endpoint string) error {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL", endpoint)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	out, err := runGhostship(t, a.args...)
	t.Log(out)
	return err
}

// failedCycle runs a cycle that stores its first chunk and fails, and
// returns its upload. Its state is then aged past retireQuietPeriod, as one
// a cycle left a while ago (ageStates1924).
func (a *retireAgent1907) failedCycle(t *testing.T) string {
	t.Helper()
	f := &failAfterFirstChunk{next: http.DefaultTransport}
	require.Error(t, a.cycle(t, proxiedEndpoint(t, f)), "the cycle fails after its first chunk")
	require.Len(t, f.stored, 1, "the cycle stored a chunk before it failed")
	ageStates1924(t, f.stored[0])
	return f.stored[0]
}

// ageStates1924 backdates the last save of upload ids' states past
// retireQuietPeriod, as for states that cycles left a while ago: SaveState
// stamps each save with the time, and the agent leaves a state saved lately
// alone (#1924 review round 2).
func ageStates1924(t *testing.T, ids ...string) {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	old, err := json.Marshal(time.Now().Add(-2 * retireQuietPeriod))
	require.NoError(t, err)
	for _, id := range ids {
		path := filepath.Join(dir, id+resume.StateFileExtension)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &fields))
		fields["last_save_time"] = old
		data, err = json.Marshal(fields)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
	}
}

// states returns the uploads of the failed-cycle states left for the agent's
// writer.
func (a *retireAgent1907) states(t *testing.T) []string {
	t.Helper()
	all, _, err := resume.ListStateSummaries()
	require.NoError(t, err)
	var ids []string
	for _, s := range all {
		if s.Cycle == resume.CycleGhostship && s.WriterID == a.writer {
			ids = append(ids, s.UploadID)
		}
	}
	return ids
}

// heartbeat1924 is what `fleet status --json` reports of a writer's failed
// cycles: their unfinished uploads, and the states the agent holds (#1924
// review round 2), nil when not reported.
type heartbeat1924 struct {
	WriterID              string   `json:"writer_id"`
	UnfinishedUploads     []string `json:"unfinished_uploads"`
	UnfinishedUploadCount *int     `json:"unfinished_upload_count"`
	FailedCycleStates     *int     `json:"failed_cycle_states"`
}

// heartbeat returns what `fleet status --json` reports of the writer.
func (a *retireAgent1907) heartbeat(t *testing.T) heartbeat1924 {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	out, _, err := runFleetStatus(t, a.base, "--json")
	require.NoError(t, err, out)
	var rows []heartbeat1924
	require.NoError(t, json.Unmarshal([]byte(out), &rows), out)
	require.Len(t, rows, 1, out)
	return rows[0]
}

// unfinished returns what `fleet status --json` reports of the writer's
// unfinished uploads.
func (a *retireAgent1907) unfinished(t *testing.T) (ids []string, count int) {
	t.Helper()
	hb := a.heartbeat(t)
	require.NotNil(t, hb.UnfinishedUploadCount, "the heartbeat reports the count")
	return hb.UnfinishedUploads, *hb.UnfinishedUploadCount
}

// held returns how many failed cycles' states `fleet status --json` reports
// the writer's agent holds.
func (a *retireAgent1907) held(t *testing.T) int {
	t.Helper()
	hb := a.heartbeat(t)
	require.NotNil(t, hb.FailedCycleStates, "the heartbeat reports the states it holds")
	return *hb.FailedCycleStates
}

// snapshotSaved reports whether upload id's parent snapshot is saved.
func snapshotSaved(t *testing.T, id string) bool {
	t.Helper()
	snap, err := resume.LoadParentSnapshot(id)
	require.NoError(t, err)
	return snap != nil
}

// TestGhostshipRun_RetiresTheStatesOfFailedCycles pins #1907. A ghostship
// cycle never cleaned up on failure: its writer can't delete what it stored,
// so it kept its resume state and the snapshot of the version it builds on,
// a full listing of it, for every cycle that failed after its first chunk.
// The agent never resumes one, and they piled up until someone ran `resume
// clean`. Now a cycle that completes retires the failed cycles' states and
// snapshots, and the heartbeat names their uploads, whose objects are billed
// until `cargoship delete` removes them. Once one is deleted, the agent's
// next check drops it.
func TestGhostshipRun_RetiresTheStatesOfFailedCycles(t *testing.T) {
	a := newRetireAgent1907(t, "gs-retire-1907")
	require.NoError(t, a.cycle(t, substrateURL), "the first version")
	rewriteVersion(t, a.src, "v2")

	failed := []string{a.failedCycle(t), a.failedCycle(t)}
	require.ElementsMatch(t, failed, a.states(t), "a failed cycle keeps its state")
	for _, id := range failed {
		require.True(t, snapshotSaved(t, id), "and its parent snapshot")
	}
	assert.Equal(t, 2, a.held(t), "the heartbeat counts the states it holds (#1924 review round 2)")

	require.NoError(t, a.cycle(t, substrateURL), "the cycle that completes")
	assert.Empty(t, a.states(t), "no failed cycle's state is left")
	assert.Zero(t, a.held(t))
	for _, id := range failed {
		assert.False(t, snapshotSaved(t, id), "nor its snapshot")
		assert.NotEmpty(t, a.e.keysUnder(t, a.prefix(), id), "what the failed cycle stored is left")
	}
	ids, count := a.unfinished(t)
	assert.ElementsMatch(t, failed, ids, "the heartbeat names their uploads")
	assert.Equal(t, 2, count)

	// Deleted, an upload is dropped at the agent's next check, its first
	// cycle. Its objects are minutes old here; the listing reports them
	// older, past delete's quiet period for an upload with no manifest.
	staleListing(t, nil)
	out, err := runOut(t, NewDeleteCmd(), "s3://"+a.e.bucket+"/"+a.prefix()+"/uploads/"+failed[0], "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	require.Empty(t, a.e.keysUnder(t, a.prefix(), failed[0]))
	require.NoError(t, a.cycle(t, substrateURL), "a cycle with nothing to back up")
	ids, count = a.unfinished(t)
	assert.Equal(t, []string{failed[1]}, ids, "a deleted upload is no longer named")
	assert.Equal(t, 1, count)
}

// TestGhostshipRun_KeepsTheNewestStatesOfFailingCycles pins #1907's bound:
// while cycles keep failing, with none completing, the agent keeps the
// states of the newest 3 and retires the rest, which the heartbeat names.
func TestGhostshipRun_KeepsTheNewestStatesOfFailingCycles(t *testing.T) {
	a := newRetireAgent1907(t, "gs-retire-bound-1907")
	require.NoError(t, a.cycle(t, substrateURL), "the first version")
	rewriteVersion(t, a.src, "v2")

	var failed []string
	for range 4 {
		failed = append(failed, a.failedCycle(t))
	}
	assert.ElementsMatch(t, failed[1:], a.states(t), "the newest 3 failed cycles' states are kept")
	assert.False(t, snapshotSaved(t, failed[0]), "the oldest one's snapshot is removed with its state")
	for _, id := range failed[1:] {
		assert.True(t, snapshotSaved(t, id))
	}
	ids, count := a.unfinished(t)
	assert.Equal(t, []string{failed[0]}, ids, "the heartbeat names the upload whose state was retired")
	assert.Equal(t, 1, count)
	assert.False(t, slices.Contains(ids, failed[3]), "not one whose state is kept")
	assert.Equal(t, 3, a.held(t), "and counts the states it holds (#1924 review round 2)")
}

// TestUnfinishedUploads_Recheck pins which unfinished uploads the agent's
// check drops (#1907): one nothing is left under, since it was deleted, and
// one with a final manifest, since an operator resumed it and it is a
// version. One with objects and no final manifest is kept, and so is one
// whose listing fails, which is named. #1924 review round 2: each is listed
// with the agent's client, whatever its bucket; one whose bucket no watch
// path named any longer was never checked. The ones checked go to the end of
// the list, which is saved.
func TestUnfinishedUploads_Recheck(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "base-1907/writers/w1"
	under := func(id string) string { return manifest.UploadsPrefix(prefix) + id + "/" }
	e.putObject(t, under("left")+"chunk-0000.tar.zst", "cargoship-test 1907 left")
	e.putObject(t, under("left")+manifest.PartialManifestFileNameGZ, "cargoship-test 1907 partial")
	e.putObject(t, under("resumed")+"chunk-0000.tar.zst", "cargoship-test 1907 resumed")
	e.putObject(t, under("resumed")+manifest.ManifestFileNameGZ, "cargoship-test 1907 final")
	retired := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	entry := func(id, bucket string) unfinishedUpload {
		return unfinishedUpload{UploadID: id, Bucket: bucket, Prefix: prefix, WriterID: "w1", RetiredAt: retired}
	}

	path := filepath.Join(t.TempDir(), "unfinished-uploads.json")
	u, _, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	u.writer = "w1"
	require.NoError(t, u.add(entry("left", e.bucket), entry("deleted", e.bucket), entry("resumed", e.bucket),
		entry("unlisted", "cargoship-test-1907-missing")))

	dropped, errs := u.recheck(context.Background(), e.s3)
	assert.Equal(t, 2, dropped, "the deleted one and the resumed one")
	require.Len(t, errs, 1, "the listing that failed is named")
	assert.ErrorContains(t, errs[0], "list s3://cargoship-test-1907-missing/"+under("unlisted"))
	want := []unfinishedUpload{entry("left", e.bucket), entry("unlisted", "cargoship-test-1907-missing")}
	assert.Equal(t, want, u.Uploads)
	saved, _, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	assert.Equal(t, want, saved.Uploads, "and saved")
}
