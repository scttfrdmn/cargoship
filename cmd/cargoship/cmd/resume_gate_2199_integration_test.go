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
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumes_TheGateCountsTheStoredPartFromTheFirstRun pins #2199 for the
// commands that resume an upload under the gate of a new one: upload
// --resume and create upload --resume priced their whole source from now.
// The resume's record books what the interrupted runs stored from when the
// first started, so a lifetime cost budget that held the upload from now let
// through a resume whose record then booked more. The gate prices that part
// from the first run's start now, and refuses before the resume stores
// anything.
func TestResumes_TheGateCountsTheStoredPartFromTheFirstRun(t *testing.T) {
	const project = "resume-gate-2199"
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) error
	}{
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) error {
			return e.gatedUploadOf(t, src, prefix, "--resume", "--project", project)
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) error {
			out, err := runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id, "--project", project)
			return wrapOut(err, out)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-gate-2199-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, project)
			state, err := resume.LoadState(id)
			require.NoError(t, err)
			require.Positive(t, state.CompletedBytes, "the interrupted run stored a chunk")
			state.StartTime = time.Now().UTC().AddDate(0, 0, -300)
			require.NoError(t, resume.SaveState(state))

			// The gate's load of the whole source, as it was priced, and as
			// the resume's record books it.
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			now := cost.Projection{Window: cost.Window{Type: cost.WindowLifetime}, At: time.Now()}
			whole := budgetLoad{sizeGB: treeGB(t, src), members: treeMembers(t, src)}
			fromNow := gatedCost(t, mgr, cargoconfig.StorageClassStandard, now, project, whole)
			booked := gatedCost(t, mgr, cargoconfig.StorageClassStandard, now, project, resumedLoad(whole, state))
			require.Greater(t, booked, 2*fromNow, "300 days of the stored chunk are more than the upload's first month")
			runBudgetCmd(t, "set", project, "--period", "lifetime", "--cost", strconv.FormatFloat((fromNow+booked)/2, 'g', -1, 64))

			before, _ := e.storedUnder(t, prefix)
			err = tc.resume(t, e, src, prefix, id)
			var over *cost.BudgetExceededError
			require.True(t, errors.As(err, &over), "the stored chunk's storage since the first run is over the budget, got %v", err)
			after, _ := e.storedUnder(t, prefix)
			assert.Equal(t, before, after, "a refused resume stores nothing")
		})
	}
}
