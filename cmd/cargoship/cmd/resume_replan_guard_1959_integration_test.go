//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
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
