//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// completedCycle3170 runs two cycles of a watch path: the first stores v1,
// and the second, after a change, builds on it, with damage done to the
// snapshot of v1 it saves (saveSnapshot) before its run completes, whose
// removal of its local resume state then finds it. It returns the second
// cycle's result, which completed, and the snapshot's file.
func completedCycle3170(t *testing.T, damage func(t *testing.T, path string)) (*syncRunResult, string) {
	t.Helper()
	ctx := context.Background()
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3170 a\n", "b.txt": "cargoship-test 3170 b\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 3170 a, v2\n", time.Now().Add(-time.Hour))

	var snap string
	save := saveSnapshot
	saveSnapshot = func(id string, s *resume.ParentSnapshot) (string, error) {
		note, err := save(id, s)
		dir, derr := resume.GetStateDir()
		if err == nil && derr == nil {
			snap = filepath.Join(dir, id+resume.ParentSnapshotExtension)
			damage(t, snap)
		}
		return note, err
	}
	t.Cleanup(func() { saveSnapshot = save })
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	require.True(t, res.Result.Success)
	require.NotEmpty(t, snap, "the cycle built on v1, and saved its snapshot")
	t.Cleanup(func() { _ = os.Remove(snap); _ = resume.RemoveStateAsAsked(res.Result.UploadID, io.Discard) })
	return res, snap
}

// cycleLog3170 is what the agent logs of res, each record by its message.
func cycleLog3170(t *testing.T, res *syncRunResult) map[string]map[string]any {
	t.Helper()
	var log bytes.Buffer
	logEveryCycle(slog.New(slog.NewJSONHandler(&log, nil)), res)
	out := map[string]map[string]any{}
	for line := range strings.Lines(log.String()) {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), line)
		out[rec["msg"].(string)] = rec
	}
	return out
}

// TestRunOneSync_ACompletedRunsStateRemovalSaysWhatItDidInTheCycle pins
// #3170 review, round 7, finding 2: a cycle's run that completes removes
// its local resume state, and the parent snapshot beside it, which it
// removes with the state when it is damaged (round 4, finding 4), and says
// so in the run's StateNotes, which the cycle wires to its notes
// (newSyncPipelineConfig). Nothing pinned that wiring: without it the note
// went to stderr, which is neither the heartbeat nor the agent's log. The
// note is in the cycle's CacheReplaced, once in its heartbeat, and logged
// at warn.
func TestRunOneSync_ACompletedRunsStateRemovalSaysWhatItDidInTheCycle(t *testing.T) {
	res, snap := completedCycle3170(t, func(t *testing.T, path string) {
		require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	})
	id := res.Result.UploadID
	assert.False(t, resume.StateExists(id), "the completed run's state is removed")
	assert.NoFileExists(t, snap, "with the damaged snapshot beside it")
	note := "removed the parent snapshot of upload " + id + ", " + snap + ", which was damaged: "
	assert.Contains(t, res.CacheReplaced, note, "the cycle's note:\n%s", res.CacheReplaced)
	assert.Empty(t, res.StateWarning)
	hb := heartbeatWarning(res)
	assert.Equal(t, 1, strings.Count(hb, note), "the heartbeat says it once: %s", hb)
	rec := cycleLog3170(t, res)["manifest cache"]
	require.NotNil(t, rec, "the agent logs it")
	assert.Equal(t, "WARN", rec["level"])
	assert.Contains(t, rec["replaced"], note)
}

// TestRunOneSync_AStateACompletedRunCouldntRemoveIsAWarningOfItsOwn pins
// #3170 review, round 7, finding 5: the warnings of a completed run's
// removal of its local resume state that failed ("Warning: Failed to delete
// local state…") went into the one sink of the cycle's notes, and the agent
// logged them as msg="manifest cache" replaced=…, a cache replacement. Here
// the snapshot beside the state is a later release's, which keeps both. The
// warning is the cycle's StateWarning now, in the CLI's warning form's
// text, logged under its own label and field, and in the heartbeat; it is
// no cache replacement.
func TestRunOneSync_AStateACompletedRunCouldntRemoveIsAWarningOfItsOwn(t *testing.T) {
	res, snap := completedCycle3170(t, func(t *testing.T, path string) {
		data, err := os.ReadFile(path) // #nosec G304 -- the test's own snapshot
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(data, &m))
		m["format_floor"] = "v0.99" // a later release's
		data, err = json.Marshal(m)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
	})
	id := res.Result.UploadID
	assert.FileExists(t, snap, "a later release's snapshot is kept")
	warning := "the local resume state of upload " + id + " couldn't be removed: kept the parent snapshot of upload " +
		id + ", " + snap + ", as it is, not removed"
	assert.True(t, strings.HasPrefix(res.StateWarning, warning), "the cycle's warning:\n%s", res.StateWarning)
	assert.NotContains(t, res.CacheReplaced, "couldn't be removed", "no cache replacement")
	hb := heartbeatWarning(res)
	assert.Equal(t, 1, strings.Count(hb, warning), "the heartbeat says it once: %s", hb)
	logged := cycleLog3170(t, res)
	rec := logged["local resume state"]
	require.NotNil(t, rec, "the agent logs it, as a local resume state's: %v", logged)
	assert.Equal(t, "WARN", rec["level"])
	assert.Equal(t, res.StateWarning, rec["warning"])
	if cache := logged["manifest cache"]; cache != nil {
		assert.NotContains(t, cache["replaced"], "couldn't be removed", "not as a cache's")
	}
}
