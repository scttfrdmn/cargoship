package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #2880 review, round 15: a reservation that holds data its run stored,
// which no record counts, is kept, and counted, once its run stops renewing
// it, for as long as a left one would be. budget status lists it as such,
// with the ways on, not as an upload in flight.

func TestBudgetStatus_ListsAReservationWhoseRunStoppedRenewingIt(t *testing.T) {
	store, load := sharedCeiling(t)
	ctx := context.Background()
	usd := 1.0
	_, err := gateManager(t, store).UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &usd})
	require.NoError(t, err)
	small := load
	small.sizeGB /= 4
	dead, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", small)
	require.NoError(t, err)
	defer func() { require.NoError(t, dead.Release()) }()
	nameBudgetHold(io.Discard, dead, "upload-dead")
	ranBudgetHold(io.Discard, dead, storedRun, "")

	// Its run dies: its last renewal lapses, ReservationTTL on.
	path := filepath.Join(filepath.Dir(store), "budgets.reservations.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	rs := doc["reservations"].([]any)
	require.Len(t, rs, 1)
	now := time.Now().UTC()
	rs[0].(map[string]any)["made"] = now.Add(-30 * time.Minute).Format(time.RFC3339Nano)
	rs[0].(map[string]any)["expires"] = now.Add(-10 * time.Minute).Format(time.RFC3339Nano)
	data, err = json.MarshalIndent(doc, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	stdout, stderr, err := runSplit(t, "budget", "status", "a", "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "Reserved:          1 by the budget gate")
	assert.Contains(t, stdout, "upload upload-dead's reservation, made by a run on ")
	assert.Contains(t, stdout, ": the run stopped renewing it")
	assert.Contains(t, stdout, "(`cargoship resume upload-dead` there)")
	assert.Contains(t, stdout, "`cargoship budget release upload-dead` removes the reservation")
	assert.NotContains(t, stdout, "in flight", "its run no longer renews it")

	stdout, stderr, err = runSplit(t, "budget", "status", "a", "--store", store, "--json")
	require.NoError(t, err, stderr)
	var status struct {
		Reservations []cost.GateReservation `json:"reservations"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &status))
	require.Len(t, status.Reservations, 1)
	assert.True(t, status.Reservations[0].Stopped)
	assert.True(t, status.Reservations[0].Keep.After(now.Add(cost.LeftReservationTTL-time.Hour)), "kept as long as a left one")
}
