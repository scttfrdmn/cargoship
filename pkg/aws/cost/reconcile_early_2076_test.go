package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// earlyDeletionAt is every early-deletion charge e books at at, whichever
// close books it. A change reports its own close's (earlyDeletionBy), since
// another close may book a charge at the same instant (#2076).
func (e *AccrualEntry) earlyDeletionAt(at time.Time) pricelist.Amount {
	_, charges := e.timeline()
	var a pricelist.Amount
	for _, c := range charges {
		if c.at.Equal(at) {
			a = a.Plus(c.amount)
		}
	}
	return a
}

// TestPlanReconcile_AMovesCloseReportsOnlyItsOwnEarlyDeletion (#2076): "a",
// 2 GiB of GLACIER_IR, was copied to movedTo, and a correction since saw
// half of it deleted and half stored, after the copy, so the move's close
// is dated at that correction's snapshot. The close reports what it books
// itself, the rest of the minimum for the half the correction left, not
// the correction's charge too. Before, it reported both, twice what the
// ledger books for it; the ledger and the totals were right. (A close as
// gone, or a correction, is at the snapshot, and an entry closed at or
// after the cutoff is held back, so neither meets another close's
// instant.)
func TestPlanReconcile_AMovesCloseReportsOnlyItsOwnEarlyDeletion(t *testing.T) {
	gir := config.StorageClassGlacierIR
	seen := daysBefore(25)
	a := locatedEntry("a", "p", gir, 2*gib, 2*gib, 2)
	a.Start, a.AccrueFrom = daysBefore(40), daysBefore(40)
	a.Closes = []AccrualClose{{ID: "seen", At: seen, StoredBytes: gib, Objects: 1, RemainingBytes: gib, RemainingObjects: 1, Reason: CloseReconcile}}
	require.NoError(t, AccrualLedger{Entries: []AccrualEntry{a}}.Validate())
	other := earlyDeletion(a, gib, 1, seen)
	require.Positive(t, other.ListCost, "the correction books a charge, or the case tests nothing")

	listings := movedFrom(movedUploadAt(dataIn(string(gir), gib, 1), daysBefore(30), daysBefore(30)))
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	c := rep.Changes[0]
	require.Equal(t, seen, c.At, "closed at the correction's snapshot, or the case tests nothing")
	want := earlyDeletion(a, gib, 1, seen)
	assertAmount(t, want.ListCost, want.NetCost, c.EarlyDeletion, "its own, for the half the correction left")
	got := entryByID(t, out, "a")
	booked := got.earlyDeletionBy(c.CloseID)
	assertAmount(t, booked.ListCost, booked.NetCost, c.EarlyDeletion, "what the ledger books for it")
	assertAmount(t, want.ListCost+other.ListCost, want.NetCost+other.NetCost, got.earlyDeletionAt(seen),
		"both are booked at the instant, or the case tests nothing")
}
