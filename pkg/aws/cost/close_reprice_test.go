package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1962 review F1: a planner closes an entry at a time it took before its
// fresh read of the store, and that read can hold a re-pricing a reconcile
// saved after that time (store times are to the second). A close that ends
// the entry keeps the close and drops the re-pricings at or after it, as a
// merge drops them. They failed Validate, so the whole deletion, reconcile
// or rebalance was lost.

// repricedAround is a GLACIER_IR entry of upload "up-a", re-priced an hour
// before at, at at, and a minute after it.
func repricedAround(t *testing.T, at time.Time) AccrualEntry {
	t.Helper()
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	for i, d := range []time.Duration{-time.Hour, 0, time.Minute} {
		e = repricedAt(e, at.Add(d), scaledRate(e.Rate, 1+0.1*float64(i+1), at.Add(d)))
	}
	require.NoError(t, e.Validate())
	return e
}

// requireClosedBeforeItsRepricings: in out, the entry e closes whole at at,
// with only its re-pricing before at kept, and out validates.
func requireClosedBeforeItsRepricings(t *testing.T, out AccrualLedger, e AccrualEntry, at time.Time) {
	t.Helper()
	require.NoError(t, out.Validate())
	got := entryByID(t, out, e.ID)
	require.Len(t, got.Closes, 1)
	end, closed := got.ClosedAt()
	assert.True(t, closed)
	assert.Equal(t, at, end)
	require.Len(t, got.Repricings, 1, "the re-pricings at and after the close price nothing")
	assert.Equal(t, e.Repricings[0], got.Repricings[0], "the one before it is kept")
	assert.Len(t, e.Repricings, 3, "the ledger planned from is unchanged")
}

func TestPlanDeletion_AWholeCloseDropsTheRepricingsAfterIt(t *testing.T) {
	at := reconcileAt
	e := repricedAround(t, at)
	out, rep, err := planDeletion(AccrualLedger{Entries: []AccrualEntry{e}},
		AccrualDeletion{UploadID: e.UploadID, Location: testLocation, Reason: CloseDelete, Whole: true}, at)
	require.NoError(t, err)
	require.Len(t, rep.Closed, 1)
	assert.Equal(t, DeletionClosed, rep.Closed[0].Code)
	requireClosedBeforeItsRepricings(t, out, e, at)
	want := pricedAt(e, e.Repricings[0].Rate)
	want.Closes = []AccrualClose{{At: at, Whole: true}}
	assert.InDelta(t, want.earlyDeletionBooked().NetCost, rep.Closed[0].EarlyDeletion.NetCost, 1e-12,
		"its early deletion is at the rate in force at the close")
}

func TestPlanDeletion_APartialCloseOfAllOfItDropsTheRepricingsAfterIt(t *testing.T) {
	at := reconcileAt
	e := repricedAround(t, at)
	out, rep, err := planDeletion(AccrualLedger{Entries: []AccrualEntry{e}}, AccrualDeletion{
		UploadID: e.UploadID, Location: testLocation, Reason: ClosePrune,
		Classes: map[string]DeletedClass{"GLACIER_IR": {DeletedBytes: gib, DeletedObjects: 1}},
	}, at)
	require.NoError(t, err)
	require.Len(t, rep.Closed, 1)
	requireClosedBeforeItsRepricings(t, out, e, at)
}

func TestPlanReconcile_AGoneUploadDropsTheRepricingsAfterItsClose(t *testing.T) {
	at := reconcileAt
	e := repricedAround(t, at)
	out, rep := planOf(t, ReconcileRequest{At: at, Listings: []ReconcileListing{listingAt(testLocation, nil)}}, e)
	assert.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
	requireClosedBeforeItsRepricings(t, out, e, at)
}

// TestPlanRebalance_AVacatedCloseDropsTheRepricingsAfterIt: a balance that
// vacates all of the upload's own chunks closes its entry, as a deletion of
// all of it does, and drops the re-pricings at or after the balance.
func TestPlanRebalance_AVacatedCloseDropsTheRepricingsAfterIt(t *testing.T) {
	primary, w := primaryOf()
	at := recordedAt.AddDate(0, 0, 10)
	for i, d := range []time.Duration{-time.Hour, 0, time.Minute} {
		primary = repricedAt(primary, at.Add(d), scaledRate(primary.Rate, 1+0.1*float64(i+1), at.Add(d)))
	}
	require.NoError(t, primary.Validate())
	r, _ := rebalanceOf(t, w, balanceRun{at: at, from: 500, sizes: []int64{2000}, vacate: []string{"shard-0/chunk-0.tar.zst", "shard-0/chunk-1.tar.zst"}})
	out, rep := rebalance(t, AccrualLedger{Entries: []AccrualEntry{primary}}, r, at)
	require.NotNil(t, rep.Vacated)
	require.Len(t, rep.Vacated.Closed, 1)
	assert.NotNil(t, rep.Opened, "the new chunks' entry")
	requireClosedBeforeItsRepricings(t, out, primary, at)
}
