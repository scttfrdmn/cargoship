package cost

import (
	"slices"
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
		"an adoption dated from its earliest LastModified": func(t *testing.T) openedBefore { // #3061
			listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-done": storedUpload(dataIn("STANDARD", 2*gib, 2))})}
			out, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing, Project: "p", Adopt: true})
			require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
			return openedBefore{out, rep.Changes[0].EntryID, recordedAt.Add(time.Hour), reconcileAt}
		},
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
// it, as it leaves any entry a listing measured after the deletion; a close
// by hand is refused an --at before it, naming budget entry reattribute; and
// a re-attribute may move its storage from as early as its start. The
// adoption dated from its earliest LastModified is #3061's.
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

			ran := o.snap.Add(time.Hour)
			cl := HandRequest{Op: HandClose, Project: e.Project, UploadID: e.UploadID, Location: e.Location, Class: e.listedClass(),
				Entry: e.ID, At: o.snap.Add(-time.Minute), Note: "deleted by hand"}
			_, _, _, err = planHand(o.out, cl, ran, handAll)
			if assert.Error(t, err, "a close by hand from before its snapshot, whose listing saw its data stored") {
				assert.Contains(t, err.Error(), "was opened ("+o.snap.Format(time.RFC3339)+")")
				assert.Contains(t, err.Error(), "budget entry reattribute", "it names the way to move its past to the project whose data it is")
				assert.Contains(t, err.Error(), "--at "+o.start.Format(time.RFC3339), "from its start")
			}
			cl.At = o.snap
			_, _, _, err = planHand(o.out, cl, ran, handAll)
			assert.NoError(t, err, "a close by hand from its snapshot")

			// #3088 review, round 2: a re-attribute moves whose its data was,
			// which the listing doesn't contradict, so from as early as its
			// start: q books what p booked from then.
			ra := cl
			ra.Op, ra.To, ra.At, ra.Note = HandReattribute, "q", o.start, "q's data all along"
			moved, _, _, err := planHand(o.out, ra, ran, handAll)
			if assert.NoError(t, err, "a re-attribute from its start") {
				require.NoError(t, moved.Validate())
				p, q := entryByID(t, moved, o.id), reattributedTo(t, moved, o.id)
				assert.Equal(t, "q", q.Project)
				assert.Zero(t, p.Cost(o.start, o.snap).Storage.ListCost, "p books none of it from its start")
				assertAmount(t, month.ListCost*months, month.NetCost*months, q.Cost(o.start, o.snap).Storage, "q books it from its start")
			}
			ra.At = o.start.Add(-time.Second)
			_, _, _, err = planHand(o.out, ra, ran, handAll)
			if assert.Error(t, err, "a re-attribute from before its start") {
				assert.Contains(t, err.Error(), "before entry "+`"`+o.id+`"`+" starts ("+o.start.Format(time.RFC3339)+")")
			}
		})
	}
}

// TestPlanHand_AContinuationOfAnEntryOpenedAtASnapshotMovesBack pins #3088's
// review, round 3, 1: a mistaken re-attribute to q is undone by one of q's
// continuation back to p from the entry's start, which books the data in p
// from then, once; q's continuation, like the entry, isn't closed before the
// snapshot, nor closed by a deletion dated before it, and is of a format no
// earlier release reads.
func TestPlanHand_AContinuationOfAnEntryOpenedAtASnapshotMovesBack(t *testing.T) {
	for name, open := range openedBeforeTheSnapshot(t) {
		t.Run(name, func(t *testing.T) {
			o := open(t)
			e := entryByID(t, o.out, o.id)
			ran := o.snap.Add(time.Hour)
			ra := HandRequest{Op: HandReattribute, Project: e.Project, To: "q", UploadID: e.UploadID, Location: e.Location,
				Class: e.listedClass(), Entry: e.ID, At: o.start, Note: "q's, by mistake"}
			once, _, _, err := planHand(o.out, ra, ran, handAll)
			require.NoError(t, err)
			q := reattributedTo(t, once, o.id)
			assert.Equal(t, 3, q.format(), "which no earlier release reads")

			back := HandRequest{Op: HandReattribute, Project: "q", To: e.Project, UploadID: e.UploadID, Location: e.Location,
				Class: e.listedClass(), Entry: q.ID, At: o.start, Note: "p's after all"}
			twice, _, _, err := planHand(once, back, ran.Add(time.Minute), handAll)
			if assert.NoError(t, err, "q's continuation moves back from the entry's start") {
				require.NoError(t, twice.Validate())
				bytes, objects, _ := e.openSize()
				month := e.monthly(bytes, objects)
				months := storageMonths(o.start, o.snap)
				var total AccrualCost
				for _, x := range twice.Entries {
					if x.UploadID == e.UploadID {
						total.Storage = total.Storage.Plus(x.Cost(o.start, o.snap).Storage)
					}
				}
				assertAmount(t, month.ListCost*months, month.NetCost*months, total.Storage, "the data once, from its start")
				p := reattributedTo(t, twice, q.ID)
				assert.Equal(t, e.Project, p.Project)
				assertAmount(t, month.ListCost*months, month.NetCost*months, p.Cost(o.start, o.snap).Storage, "in p")
			}

			cl := back
			cl.Op, cl.To, cl.At, cl.Note = HandClose, "", o.snap.Add(-time.Minute), "deleted by hand"
			_, _, _, err = planHand(once, cl, ran, handAll)
			if assert.Error(t, err, "q's continuation isn't closed before the snapshot, whose listing saw its data stored") {
				assert.Contains(t, err.Error(), "budget entry reattribute")
			}

			d := AccrualDeletion{UploadID: e.UploadID, Location: e.Location, Reason: ClosePrune, Classes: map[string]DeletedClass{
				e.listedClass(): {DeletedBytes: q.PricedBytes(), DeletedObjects: q.Objects},
			}}
			deleted, drep, err := planDeletion(once, d, o.snap.AddDate(0, 0, -1))
			require.NoError(t, err)
			assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(drep), "a listing after the deletion measured it")
			assert.Empty(t, entryByID(t, deleted, q.ID).Closes, "the data the listing saw stored is left")
		})
	}
}

// TestPlanHand_AnEntryNotStoredWholeFromItsStartIsntMovedBeforeItsRecord
// pins #3088's review, round 3, 2: a re-attribute may go back before an
// entry's record only where its timeline stores its whole size from its
// start. One a reconcile opened whose record (Resumed) stores less before
// it, as no reconcile writes but a ledger may hold, is refused, as any entry
// is, before its record.
func TestPlanHand_AnEntryNotStoredWholeFromItsStartIsntMovedBeforeItsRecord(t *testing.T) {
	o := openedBeforeTheSnapshot(t)["an --attribute entry"](t)
	i := slices.IndexFunc(o.out.Entries, func(e AccrualEntry) bool { return e.ID == o.id })
	require.GreaterOrEqual(t, i, 0)
	e := &o.out.Entries[i]
	e.Resumed.StoredBytes = e.PricedBytes() / 2
	require.NoError(t, e.Validate())
	ra := HandRequest{Op: HandReattribute, Project: e.Project, To: "q", UploadID: e.UploadID, Location: e.Location,
		Class: e.listedClass(), Entry: e.ID, At: o.start, Note: "q's"}
	_, _, _, err := planHand(o.out, ra, o.snap.Add(time.Hour), handAll)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "was recorded ("+o.snap.Format(time.RFC3339)+")")
	}
}

// TestPlanDeletion_AWholeDeletionBeforeTheSnapshotClosesAtIt pins #3088's
// review, round 3, 3: only a re-attribute's close of an entry a reconcile
// opened at its snapshot takes effect before the snapshot. A whole deletion
// dated before it, which closes every entry of the upload there, takes
// effect at the snapshot, as before: the entry books its storage until then,
// and no early deletion before it.
func TestPlanDeletion_AWholeDeletionBeforeTheSnapshotClosesAtIt(t *testing.T) {
	for name, open := range openedBeforeTheSnapshot(t) {
		t.Run(name, func(t *testing.T) {
			o := open(t)
			e := entryByID(t, o.out, o.id)
			at := o.snap.AddDate(0, 0, -1)
			require.True(t, o.start.Before(at), "or the case tests nothing")
			deleted, _, err := planDeletion(o.out, AccrualDeletion{UploadID: e.UploadID, Location: e.Location, Reason: ClosePrune, Whole: true}, at)
			require.NoError(t, err)
			x := entryByID(t, deleted, o.id)
			require.NotEmpty(t, x.Closes, "closed whole")
			bytes, objects, _ := e.openSize()
			month := e.monthly(bytes, objects)
			months := storageMonths(o.start, o.snap)
			c := x.Cost(o.start, o.snap)
			assertAmount(t, month.ListCost*months, month.NetCost*months, c.Storage, "its storage until the snapshot")
			assert.Zero(t, c.EarlyDeletion.ListCost, "no early deletion before the snapshot")
			assert.Zero(t, x.Cost(o.snap, o.snap.AddDate(1, 0, 0)).Storage.ListCost, "and none after it")
		})
	}
}

// reattributedTo is the continuation of entry id in l, a re-attribute's.
func reattributedTo(t *testing.T, l AccrualLedger, id string) AccrualEntry {
	t.Helper()
	for _, e := range l.Entries {
		if e.Origin == AccrualByHand && e.Hand.Op == HandReattribute && e.Hand.Entry == id {
			return e
		}
	}
	t.Fatalf("no continuation of entry %q in %d entries", id, len(l.Entries))
	return AccrualEntry{}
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
