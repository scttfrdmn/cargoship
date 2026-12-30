//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// TestResume_OverAV056ReservationWithNoLocationPassesItsGateNearTheCap is
// #3018 review, round 6, case A, against the emulator, on a local budget
// store and an S3 one. An interrupted upload's v0.56.0 run left its
// reservation, which records no location, holding what the upload's gate
// counts. Round 5 kept a gate that records a location apart from it, so a
// v0.57.0 resume counted that reservation and its own stored part, the
// same data, twice: with the quota between the two, the resume was refused,
// and the refusal's ways on said to resume it. The resume's gate replaces
// it now, passes, and its record leaves nothing of the upload reserved.
func TestResume_OverAV056ReservationWithNoLocationPassesItsGateNearTheCap(t *testing.T) {
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("S3 store %v", s3Store), func(t *testing.T) {
			const project = "resume-3018-r6"
			ctx := context.Background()
			e := newUploadEmulator(t)
			if s3Store {
				useS3BudgetStore(t, e)
			} else {
				useBudgetStore(t)
			}
			t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
			prefix := fmt.Sprintf("resume-3018-r6-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261230-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, interruptedSource(t), prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.ProjectID = project })
			state, err := resume.LoadState(id)
			require.NoError(t, err)
			require.Positive(t, state.CompletedBytes, "the interrupted run stored a chunk")

			// What the resume's gate counts: a quota it can't hold refuses
			// it, before it stores anything, saying so.
			runBudgetCmd(t, "set", project, "--volume", "0.000000001")
			out, err := runResumeCmd(t, id)
			var probe *cost.VolumeQuotaExceededError
			require.True(t, errors.As(err, &probe), "%v\n%s", err, out)
			whole := probe.AdditionalGB
			require.Positive(t, whole)

			// v0.56.0's run of it left its reservation of the whole upload,
			// with no location.
			runBudgetCmd(t, "set", project, "--volume", strconv.FormatFloat(whole*10, 'g', -1, 64))
			mgr, err := loadCostManager(ctx)
			require.NoError(t, err)
			left, err := enforceBudgetCaps(ctx, io.Discard, mgr, project, cargoconfig.StorageClass(state.StorageClass), state.Region,
				budgetLoad{sizeGB: whole, objects: state.TotalFiles, uploadID: id})
			require.NoError(t, err)
			require.NotNil(t, left)
			ranBudgetHold(io.Discard, left, storedRun, "")
			endBudgetHold(io.Discard, left)
			require.Len(t, reservationsOf6(t, project), 1, "v0.56.0's run left its reservation, or the case tests nothing")

			// The quota holds the upload once, not twice.
			runBudgetCmd(t, "set", project, "--volume", strconv.FormatFloat(whole*1.5, 'g', -1, 64))
			out, err = runResumeCmd(t, id)
			t.Log(out)
			require.NoError(t, err, "the resume counts what the run stored once: %s", out)
			assert.NotContains(t, out, "upload ID was left at", out)
			assert.Empty(t, reservationsOf6(t, project), "the resume's record counts the whole upload")
		})
	}
}

// reservationsOf6 is the reservations of project's budget, as `budget
// status` reads them, from a fresh manager on the store the test uses.
func reservationsOf6(t *testing.T, project string) []cost.GateReservation {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	rs, err := mgr.GateReservations(project, true)
	require.NoError(t, err)
	return rs
}
