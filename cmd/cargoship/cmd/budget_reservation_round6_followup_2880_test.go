package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// #2880 review, round 6 follow-up: a run that sent a PUT S3 never answered
// may have stored it, though it stored nothing as far as it knows, so its
// reservation is left, erring high; and one whose failure's cleanup removed
// its resume state gives no resume as the way on.

func TestRanBudgetHold_ARunThatMayHaveStoredData(t *testing.T) {
	noState := "Its failure's cleanup removed its resume state, so no resume can finish it. To delete what it stored: " +
		"`cargoship delete s3://b/p/uploads/upload-9 --dry-run` lists what S3 holds of it; delete that " +
		deleteRestFor("s3://b/p/uploads/upload-9", "upload-9")
	for name, tc := range map[string]struct {
		result *pipeline.Result
		left   bool
		says   string
	}{
		"its only PUT went unanswered, and it was interrupted": {&pipeline.Result{SentUnanswered: true}, true,
			"(`cargoship resume upload-9`)"},
		"its only PUT went unanswered, and its cleanup removed its resume state": {
			&pipeline.Result{SentUnanswered: true, ResumeStateRemoved: true}, true,
			// #3018, and its review, round 2: what it may have stored, which a
			// first dry run that finds nothing releases.
			"Its failure's cleanup removed its resume state, so no resume can finish it. To delete what it may have stored: " +
				"`cargoship delete s3://b/p/uploads/upload-9 --dry-run` lists what S3 holds of it; delete that " +
				deleteRestUnconfirmedFor("s3://b/p/uploads/upload-9", "upload-9")},
		"it stored data, and its cleanup removed its resume state": {
			&pipeline.Result{StoredData: true, ResumeStateRemoved: true}, true, noState},
		"its cleanup removed its resume state and deleted what it stored": {
			&pipeline.Result{StoredData: true, Cleaned: true, ResumeStateRemoved: true}, false, ""},
		"its cleanup removed its resume state, and it sent nothing": {
			&pipeline.Result{ResumeStateRemoved: true}, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			store, load := sharedCeiling(t)
			hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			nameBudgetHold(io.Discard, hold, "upload-9")
			ranBudgetHold(io.Discard, hold, tc.result, "s3://b/p")
			var warn bytes.Buffer
			endBudgetHold(&warn, hold)
			if !tc.left {
				assert.Empty(t, heldUploads(t, store), "S3 holds nothing of it, so its reservation goes")
				assert.Empty(t, warn.String())
				return
			}
			assert.Equal(t, []string{"upload-9"}, heldUploads(t, store), "S3 may hold what it sent, so its reservation stays")
			assert.Contains(t, warn.String(), tc.says)
			if tc.result.ResumeStateRemoved {
				assert.NotContains(t, warn.String(), "cargoship resume")
			}
		})
	}
}

func TestBudgetStatus_SaysHowAReservationWithNoResumeStateEnds(t *testing.T) {
	store, load := sharedCeiling(t)
	usd := 1.0
	_, err := gateManager(t, store).UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &usd})
	require.NoError(t, err)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, "upload-9")
	ranBudgetHold(io.Discard, hold, &pipeline.Result{SentUnanswered: true, ResumeStateRemoved: true}, "s3://b/p")
	endBudgetHold(io.Discard, hold)

	stdout, stderr, err := runSplit(t, "budget", "status", "a", "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "upload upload-9: failed on ")
	// #3018: its run stored nothing S3 confirmed.
	assert.Contains(t, stdout, "Its cleanup removed its resume state, so no resume can finish it. To delete what it may have "+
		"stored, first check that it is your stopped run's")
	assert.Contains(t, stdout, "Then `cargoship delete s3://b/p/uploads/upload-9 --dry-run` reads it as the delete would")
	assert.Contains(t, stdout, "For one that didn't complete, delete what it lists "+
		deleteRestUnconfirmedFor("s3://b/p/uploads/upload-9", "upload-9"))
	assert.NotContains(t, stdout, "cargoship resume")

	stdout, stderr, err = runSplit(t, "budget", "status", "a", "--store", store, "--json")
	require.NoError(t, err, stderr)
	var status struct {
		Reservations []cost.GateReservation `json:"reservations"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &status))
	require.Len(t, status.Reservations, 1)
	assert.True(t, status.Reservations[0].StateRemoved)
	assert.True(t, status.Reservations[0].NoResume, "its upload can't be resumed")
}
