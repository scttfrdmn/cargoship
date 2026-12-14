//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_TheGateCountsWhatTheInterruptedRunStored pins #2199 against the
// emulator: `cargoship resume` gated only what was left to upload, though it
// records the whole upload, so what the interrupted run stored was booked
// without ever being checked against the budget. A volume quota, and a cost
// budget, that hold what is left but not the whole upload refuse the resume
// now, before it stores anything.
func TestResume_TheGateCountsWhatTheInterruptedRunStored(t *testing.T) {
	const project = "resume-2199"
	for _, tc := range []struct {
		name string
		// set sets project's budget between what is left and the whole
		// upload, and refused checks the resume's refusal.
		set     func(t *testing.T, state *resume.UploadState, left, stored *budgetLoad)
		refused func(t *testing.T, err error, out string)
	}{
		{name: "volume quota", set: func(t *testing.T, state *resume.UploadState, left, stored *budgetLoad) {
			gb := left.sizeGB + stored.sizeGB/2
			runBudgetCmd(t, "set", project, "--volume", strconv.FormatFloat(gb, 'g', -1, 64))
		}, refused: func(t *testing.T, err error, out string) {
			var quota *cost.VolumeQuotaExceededError
			require.True(t, errors.As(err, &quota), "the whole upload is over the quota, got %v\n%s", err, out)
		}},
		{name: "cost budget", set: func(t *testing.T, state *resume.UploadState, left, stored *budgetLoad) {
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			now := cost.Projection{Window: cost.Window{Type: cost.WindowLifetime}, At: time.Now()}
			rest := gatedCost(t, mgr, cargoconfig.StorageClassStandard, now, project, *left)
			part := gatedCost(t, mgr, cargoconfig.StorageClassStandard, now, project, *stored)
			require.Positive(t, part)
			runBudgetCmd(t, "set", project, "--period", "lifetime", "--cost", strconv.FormatFloat(rest+part/2, 'g', -1, 64))
		}, refused: func(t *testing.T, err error, out string) {
			var over *cost.BudgetExceededError
			require.True(t, errors.As(err, &over), "the whole upload is over the cost budget, got %v\n%s", err, out)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
			prefix := fmt.Sprintf("resume-2199-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, interruptedSource(t), prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.ProjectID = project })
			state, err := resume.LoadState(id)
			require.NoError(t, err)
			require.Positive(t, state.CompletedBytes, "the interrupted run stored a chunk")
			require.Greater(t, state.TotalBytes, state.CompletedBytes, "and left the rest")
			left := &budgetLoad{sizeGB: float64(state.TotalBytes-state.CompletedBytes) / (1 << 30), members: resumeGateMembers(t, state)}
			stored := resumeGateStored(t, state)
			assert.False(t, stored.since.IsZero(), "the state says when the first run started")
			tc.set(t, state, left, stored)

			before, _ := e.storedUnder(t, prefix)
			out, err := runResumeCmd(t, id)
			tc.refused(t, err, out)
			after, _ := e.storedUnder(t, prefix)
			assert.Equal(t, before, after, "a refused resume stores nothing")
		})
	}
}
