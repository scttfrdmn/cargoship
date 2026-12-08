//go:build integration

package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_TheCapTheSyncRanWithApplies pins the rest of #1959 review round
// 2's guard: the resume state saves the cap the sync ran with, and a resume
// holds the deletions it works out again to that cap, not the default one.
func TestResume_TheCapTheSyncRanWithApplies(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("resume-cap60-1959-%d", time.Now().UnixNano())
	src, id, _ := interruptedTrackedSync(t, e, prefix, "", func(cfg *pipeline.PipelineConfig) {
		cfg.MaxDeletePercent = 60
	})
	loseOverTheCap(t, src)

	out, err := runResumeCmd(t, id)
	require.NoError(t, err, out)
	assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the deletions are recorded")
}

// TestSync_TheResumeStateSavesTheGuardItRanWith pins round 3's Low 1: the
// sync command hands its deletion guard to the pipeline config whose
// settings the resume state saves (syncPipelineParams). Dropped there, a
// sync run with a stricter cap than the default resumed at the default, and
// recorded deletions the sync would have refused. The real command runs,
// interrupted once it stored a chunk.
func TestSync_TheResumeStateSavesTheGuardItRanWith(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("sync-guard-1959-%d", time.Now().UnixNano())
	src := interruptedSource(t)
	id := e.interruptedCycle(t, prefix, func(ctx context.Context, endpoint string) error {
		return e.syncCmdIn(ctx, t, endpoint, src, prefix, "--track-deletes", "--max-delete-percent", "60",
			"--allow-empty-source")
	})
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.NotNil(t, st.Settings)
	assert.Equal(t, 60, st.Settings.MaxDeletePercent, "the cap the sync ran with")
	assert.True(t, st.Settings.AllowEmptySource, "--allow-empty-source")
	if assert.NotNil(t, st.Settings.TrackDeletes) {
		assert.True(t, *st.Settings.TrackDeletes)
	}
	assert.Equal(t, resume.CycleSync, st.Settings.Cycle)
}
