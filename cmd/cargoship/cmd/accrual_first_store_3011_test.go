package cmd

import (
	"context"
	"io"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestRecordCompletedCost_BooksTheRunsStorageBeforeItsRecord is #3011's
// repro at the record the commands make: a 10 TiB STANDARD upload gated
// under a lifetime cost budget, its reservation marked stored, and recorded
// six days later (the issue's ten, less than LeftReservationTTL, which
// keeps the reservation counted though the test's clock runs no renewal).
// Before the record the gate counts the reservation from when it let the
// run through; the record's entry accrued from the record's time, so once
// the record released the reservation, the days of storage between them
// were booked nowhere, and the window's total dropped by them: $45.58 here
// at the fallback table's rate, $75.97 for the issue's ten days. The entry
// now accrues from when the gate let the run through, so the total neither
// drops nor rises at the release.
func TestRecordCompletedCost_BooksTheRunsStorageBeforeItsRecord(t *testing.T) {
	ctx := context.Background()
	store := filepath.Join(t.TempDir(), "budgets.json")
	var at atomic.Int64 // the managers' clock, as one host's
	now := time.Now().UTC().Truncate(time.Second)
	at.Store(now.AddDate(0, 0, -6).UnixNano()) // within LeftReservationTTL: kept for its data
	clocked := func() *cost.Manager {
		m := gateManager(t, store)
		m.SetAccrualClock(func() time.Time { return time.Unix(0, at.Load()).UTC() })
		return m
	}
	usd := 100000.0
	_, err := clocked().UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: &cost.WindowSpec{Type: cost.WindowLifetime}})
	require.NoError(t, err)

	const objects = 10240
	size := int64(10) << 40
	mgr := clocked()
	hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1",
		budgetLoad{sizeGB: float64(size) / (1 << 30), objects: objects})
	require.NoError(t, err)
	require.NotNil(t, hold, "a cost budget reserves what its gate lets through")
	nameBudgetHold(io.Discard, hold, "upload-3011")
	ranBudgetHold(io.Discard, hold, storedRun, "") // it stored data from the gate on

	// The window's total at now, without a probe's own upload: what the
	// ledger holds, and what the gate's reservations count.
	tiny := 1e-6
	_, err = clocked().UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &tiny})
	require.NoError(t, err)
	at.Store(now.UnixNano())
	est, err := mgr.EstimateOperationCost(ctx, "upload", 1e-6, 1, "STANDARD", "us-east-1")
	require.NoError(t, err)
	probe, err := cost.NewUploadOf("STANDARD", 1024, est)
	require.NoError(t, err)
	total := func(when string) (float64, float64) {
		t.Helper()
		_, err := clocked().ReserveWindowBudgets("a", "", []cost.NewUpload{probe})
		var over *cost.BudgetExceededError
		require.ErrorAs(t, err, &over, "%s: the probe is refused, so its projection is had", when)
		p := over.Projection
		return p.WithoutUpload().Plus(p.Reserved).NetCost, p.Reserved.NetCost
	}
	held, reserved := total("held")
	require.Greater(t, reserved, 270.0, "10 TiB counted from the gate: six days and the month ahead, or the case tests nothing")

	got := recordCompletedCost(ctx, io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD", region: "us-east-1",
		uploadID: "upload-3011", bytes: size, stored: size, objects: objects, location: "s3://bucket/prefix", hold: hold, completed: true})
	require.Equal(t, costRecorded, got)
	endBudgetHold(io.Discard, hold) // its record counts it: released
	assert.Empty(t, heldUploads(t, store), "its record released the reservation, or the case tests nothing")

	recorded, left := total("recorded")
	assert.Zero(t, left, "no reservation is left")
	assert.InDelta(t, held, recorded, 0.01, "the window's total is the same once the record releases the reservation: "+
		"neither the six days stored before the record dropped (%.2f then %.2f), nor counted twice", held, recorded)
}
