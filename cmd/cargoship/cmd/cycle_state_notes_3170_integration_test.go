//go:build integration

package cmd

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRunOneSync_ASettledVersionsStateRemovalSaysWhatItDidInTheCycle pins
// #3170 review, round 6: a cycle that settles the version the last one
// couldn't confirm it stored removes that version's local resume state,
// and the parent snapshot beside it, which DeleteState removes with the
// state when it is damaged (round 4, finding 4). It said so on stderr, raw,
// which is neither the heartbeat nor the agent's log. The note is the
// cycle's now: in its CacheReplaced, its heartbeat's warning, and the
// agent's log at warn.
func TestRunOneSync_ASettledVersionsStateRemovalSaysWhatItDidInTheCycle(t *testing.T) {
	e := newUploadEmulator(t)
	p, src, want, v1 := unconfirmedWriter(t, e, nil)
	changeA(t, src, want)
	v2, _ := loseVersion(t, e, p, nil, v1)
	require.True(t, resumableState(v2), "the lost version's state is kept for the next cycle")
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	snap := filepath.Join(dir, v2+resume.ParentSnapshotExtension)
	require.NoError(t, os.WriteFile(snap, []byte("{"), 0o600)) // damaged
	t.Cleanup(func() { _ = os.Remove(snap) })

	next, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, v2, next.PrevUploadID, "the cycle builds on the version it settled")
	assert.False(t, resumableState(v2), "its state is removed")
	assert.NoFileExists(t, snap, "with the damaged snapshot beside it")
	note := "removed the parent snapshot of upload " + v2 + ", " + snap + ", which was damaged"
	assert.Contains(t, next.CacheReplaced, note)
	assert.Equal(t, 1, strings.Count(heartbeatWarning(next), note), "the heartbeat says it once: %s",
		heartbeatWarning(next))
	var log bytes.Buffer
	logEveryCycle(slog.New(slog.NewTextHandler(&log, nil)), next)
	line := logLine1854(log.String(), "manifest cache")
	assert.Contains(t, line, "level=WARN")
	assert.Contains(t, line, note, "the agent logs it")
}
