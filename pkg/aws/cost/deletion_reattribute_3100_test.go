package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3100, case 2: a re-attribute's continuation of an entry a reconcile
// opened at its snapshot, and dated before it, had no openedSince of its
// own, so a partial deletion dated before the snapshot, recorded after the
// re-attribute, closed part of the continuation from its start, though the
// listing at the snapshot measured what the deletion left. #3088 (#3065)
// leaves it, as it leaves the entry (openedSince, listedIn): this pins the
// totals that gives.

// TestPlanDeletion_APartialDeletionBeforeTheSnapshotLeavesTheContinuation:
// an adoption dated from its objects' LastModified, opened at the snapshot,
// re-attributed from p to q the day after; then a deletion of half of it,
// dated the day before the snapshot. Neither entry is closed, and each
// project's storage and early deletion over the year are as before the
// deletion: p books the whole size from its start to the re-attribute, q
// from then on, each once, and neither books early deletion.
func TestPlanDeletion_APartialDeletionBeforeTheSnapshotLeavesTheContinuation(t *testing.T) {
	listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-done": storedUpload(dataIn("GLACIER_IR", 2*gib, 2))})}
	opened, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing, Project: "p", Adopt: true})
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	p := entryByID(t, opened, rep.Changes[0].EntryID)
	require.True(t, p.Start.Before(reconcileAt), "dated before its snapshot, or the case tests nothing")

	from := reconcileAt.Add(24 * time.Hour)
	moved, _, _, err := planHand(opened, HandRequest{Op: HandReattribute, Project: "p", To: "q", UploadID: p.UploadID,
		Location: p.Location, Class: p.listedClass(), At: from, Note: "q's"}, from.Add(time.Hour), handAll)
	require.NoError(t, err)
	var q AccrualEntry
	for _, e := range moved.Entries {
		if e.Origin == AccrualByHand && e.Hand.Entry == p.ID {
			q = e
		}
	}
	require.Equal(t, "q", q.Project, "the continuation")

	end := from.AddDate(1, 0, 0)
	costs := func(l AccrualLedger) map[string]AccrualCost {
		out := map[string]AccrualCost{}
		for _, e := range l.Entries {
			out[e.Project] = out[e.Project].Plus(e.Cost(p.Start, end))
		}
		return out
	}
	before := costs(moved)

	bytes, objects, _ := q.openSize()
	require.Equal(t, int64(2), objects)
	d := AccrualDeletion{UploadID: q.UploadID, Location: q.Location, Reason: ClosePrune, Classes: map[string]DeletedClass{
		q.listedClass(): {DeletedBytes: bytes / 2, DeletedObjects: 1, RemainingBytes: bytes - bytes/2, RemainingObjects: 1},
	}}
	deleted, drep, err := planDeletion(moved, d, reconcileAt.AddDate(0, 0, -1))
	require.NoError(t, err)
	assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(drep), "a listing after the deletion measured what it left")
	assert.Empty(t, drep.Closed)
	assert.Empty(t, entryByID(t, deleted, q.ID).Closes, "q is left")
	assert.Len(t, entryByID(t, deleted, p.ID).Closes, 1, "p keeps only its re-attribute's close")

	after := costs(deleted)
	month := p.monthly(bytes, objects)
	for _, c := range []struct {
		project    string
		from, till time.Time
	}{{"p", p.Start, from}, {"q", from, end}} {
		months := storageMonths(c.from, c.till)
		got := after[c.project]
		assertAmount(t, month.ListCost*months, month.NetCost*months, got.Storage, c.project+"'s storage, its whole size, once")
		assertAmount(t, 0, 0, got.EarlyDeletion, c.project+"'s early deletion")
		assertAmount(t, before[c.project].Storage.ListCost, before[c.project].Storage.NetCost, got.Storage, c.project+"'s storage, as before the deletion")
	}
}
