package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #3065: an entry a reconcile opens from a listing, but dates before it, as
// #3011's review, round 2, found of an adoption dated from its earliest
// object's LastModified. An adoption dated from its first sighting, a move
// dated from its copy's LastModified or by --moved-at, and an --attribute
// entry each started there, and nothing said when it was opened, so what
// asks that read its start: a reconcile within --min-age of it closed it as
// gone from a listing that didn't show it yet, and a deletion dated before
// it closed data the listing saw stored, both erring low. Each is opened at
// the snapshot now (Resumed), and is format 3, which no earlier release
// reads.

// openedBefore is how a reconcile opened an entry that starts before its
// snapshot: the ledger it opened it in, the entry's id, its start, and the
// snapshot.
type openedBefore struct {
	out         AccrualLedger
	id          string
	start, snap time.Time
}

// openedBeforeTheSnapshot is each such entry, as a reconcile opens it.
func openedBeforeTheSnapshot(t *testing.T) map[string]func(t *testing.T) openedBefore {
	t.Helper()
	return map[string]func(t *testing.T) openedBefore{
		"an adoption dated from its first sighting": func(t *testing.T) openedBefore {
			entries, listings := uncountedAt(reconcileAt)
			seen, _ := planLedger(t, AccrualLedger{Entries: entries}, ReconcileRequest{Listings: listings})
			require.Len(t, seen.Sightings, 1)
			later := day(2027, 5, 2)
			settled, err := seen.Settle(SettlementBoundary(later), later)
			require.NoError(t, err)
			out, rep := planLedger(t, settled, ReconcileRequest{At: later, Project: "p", Adopt: true, Listings: listings})
			require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
			return openedBefore{out, rep.Changes[0].EntryID, reconcileAt, later}
		},
		"an --attribute entry": func(t *testing.T) openedBefore {
			entries, listings := uncountedAt(reconcileAt)
			seen, _ := planLedger(t, AccrualLedger{Entries: entries}, ReconcileRequest{Project: "q", Listings: listings})
			req := attributeReq(listings, daysBefore(5))
			req.At = reconcileAt.Add(24 * time.Hour)
			out, rep := planLedger(t, seen, req)
			require.Equal(t, []ReconcileCode{ReconcileAttributed}, codesOf(rep))
			return openedBefore{out, rep.Changes[0].EntryID, daysBefore(5), req.At}
		},
		"a move dated from its copy's LastModified": func(t *testing.T) openedBefore {
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			a.Start, a.AccrueFrom = daysBefore(40), daysBefore(40)
			listings := movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 1), daysBefore(30), daysBefore(30)))
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			return openedBefore{out, rep.Changes[1].EntryID, daysBefore(30), reconcileAt}
		},
		"a move --moved-at dates": func(t *testing.T) openedBefore {
			a, listings := replicatedA()
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings,
				MovedAt: map[string]time.Time{"up-a": daysBefore(30)}}, a)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			return openedBefore{out, rep.Changes[1].EntryID, daysBefore(30), reconcileAt}
		},
		"a replica of closed entries --moved-at dates": func(t *testing.T) openedBefore {
			a, listings := replicatedA()
			gone := AccrualLedger{Entries: []AccrualEntry{goneAt(a, daysBefore(10))}}
			out, rep := planLedger(t, gone, ReconcileRequest{Project: "p", Adopt: true, Listings: listings,
				MovedAt: map[string]time.Time{"up-a": daysBefore(5)}})
			require.Equal(t, []ReconcileCode{ReconcileMovedOpened}, codesOf(rep))
			return openedBefore{out, rep.Changes[0].EntryID, daysBefore(5), reconcileAt}
		},
	}
}

// TestPlanReconcile_AnEntryDatedBeforeItsSnapshotIsOpenedAtIt pins #3065:
// each entry a reconcile opens from a listing, but dates before it, starts
// there, books its whole size from then, and was opened at the snapshot,
// which what asks when it was opened reads. Within --min-age of it, a
// second reconcile takes it for recent; a deletion dated before it leaves
// it, as it leaves any entry a listing measured after the deletion; and a
// close by hand is refused an --at before it.
func TestPlanReconcile_AnEntryDatedBeforeItsSnapshotIsOpenedAtIt(t *testing.T) {
	for name, open := range openedBeforeTheSnapshot(t) {
		t.Run(name, func(t *testing.T) {
			o := open(t)
			e := entryByID(t, o.out, o.id)
			require.Equal(t, o.start, e.Start, "it books its data from before the snapshot")
			require.True(t, e.Start.Before(o.snap), "or the case tests nothing")
			assert.Equal(t, o.snap, e.recordedAt(), "opened at the snapshot")
			assert.Equal(t, 3, e.format(), "which no earlier release reads")
			bytes, objects, _ := e.openSize()
			month := e.monthly(bytes, objects)
			months := storageMonths(o.start, o.snap)
			assertAmount(t, month.ListCost*months, month.NetCost*months, e.Cost(o.start, o.snap).Storage, "its storage before the snapshot")

			gone := []ReconcileListing{{Location: e.Location, Region: e.Region, Uploads: map[string]ListedUpload{}}}
			again, _ := planLedger(t, o.out, ReconcileRequest{At: o.snap.Add(5 * time.Minute), Listings: gone})
			assert.Empty(t, entryByID(t, again, o.id).Closes, "recent for --min-age from its snapshot, not its start")

			d := AccrualDeletion{UploadID: e.UploadID, Location: e.Location, Reason: ClosePrune, Classes: map[string]DeletedClass{
				e.listedClass(): {DeletedBytes: bytes, DeletedObjects: objects},
			}}
			deleted, drep, err := planDeletion(o.out, d, o.snap.AddDate(0, 0, -1))
			require.NoError(t, err)
			assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(drep), "a listing after the deletion measured it")
			assert.Empty(t, entryByID(t, deleted, o.id).Closes, "the data the listing saw stored is left")

			cl := HandRequest{Op: HandClose, Project: e.Project, UploadID: e.UploadID, Location: e.Location, Class: e.listedClass(),
				Entry: e.ID, At: o.snap.Add(-time.Minute), Note: "deleted by hand"}
			_, _, _, err = planHand(o.out, cl, o.snap.Add(time.Hour), handAll)
			if assert.Error(t, err, "a close by hand from before its snapshot") {
				assert.Contains(t, err.Error(), "was recorded ("+o.snap.Format(time.RFC3339)+")")
			}
			cl.At = o.snap
			_, _, _, err = planHand(o.out, cl, o.snap.Add(time.Hour), handAll)
			assert.NoError(t, err, "a close by hand from its snapshot")
		})
	}
}

// TestPlanReconcile_AnEntryOpenedAtItsSnapshotIsNoNewFormat: an entry a
// reconcile dates at its snapshot, as a move --moved-at dates then, was
// opened when it starts, and is the format it was.
func TestPlanReconcile_AnEntryOpenedAtItsSnapshotIsNoNewFormat(t *testing.T) {
	a, listings := replicatedA()
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings,
		MovedAt: map[string]time.Time{"up-a": reconcileAt}}, a)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	e := entryByID(t, out, rep.Changes[1].EntryID)
	assert.Nil(t, e.Resumed)
	assert.Equal(t, reconcileAt, e.recordedAt())
	assert.Equal(t, 1, e.format())
	assert.Equal(t, 1, docFormat(accrualDoc{Entries: out.Entries}), "nor is the ledger")
}
