package cost

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestSettle_AWholeDeletionBeforeTheSnapshotKeepsItsCharge pins #3088's
// review, round 4. A whole deletion dated before the snapshot of an entry
// opened at it takes effect at the snapshot (timeline), its early deletion
// with it. A settlement whose boundary falls between the deletion's date
// and the snapshot folded none of that charge, but marked the close settled
// by its date, so the charge was booked in no window. Settled, every window
// bounded by UTC midnights keeps its total, and the early deletion is the
// same: for a boundary between them, past the snapshot, and the one then
// the other.
func TestSettle_AWholeDeletionBeforeTheSnapshotKeepsItsCharge(t *testing.T) {
	for name, open := range openedBeforeTheSnapshot(t) {
		t.Run(name, func(t *testing.T) {
			o := open(t)
			e := entryByID(t, o.out, o.id)
			snapDay := midnightOf(o.snap)
			at := snapDay.Add(-12 * time.Hour)
			require.True(t, o.start.Before(at), "or the case tests nothing")
			deleted, _, err := planDeletion(o.out, AccrualDeletion{UploadID: e.UploadID, Location: e.Location, Reason: ClosePrune, Whole: true}, at)
			require.NoError(t, err)
			require.NoError(t, deleted.Validate())
			x := entryByID(t, deleted, o.id)
			require.NotEmpty(t, x.Closes, "closed whole")
			between, after := snapDay, snapDay.AddDate(0, 0, 2)
			require.True(t, at.Before(between) && !between.After(o.snap) && after.After(o.snap), "or the boundaries test nothing")
			first, last := midnightOf(o.start).AddDate(0, 0, -1), midnightOf(x.minimumEnd()).AddDate(0, 0, 3)
			charge := deleted.TotalCost(first, last).EarlyDeletion
			if x.MinDays > 0 {
				require.Positive(t, charge.ListCost, "a class with a minimum is charged its early deletion")
				require.Positive(t, deleted.TotalCost(between, last).EarlyDeletion.ListCost, "at the snapshot, after the boundary")
			}

			for _, boundaries := range [][]time.Time{{between}, {after}, {between, after}} {
				settled := deleted
				for _, b := range boundaries {
					settled, err = settled.Settle(b, b.AddDate(0, 1, 0))
					require.NoError(t, err)
					require.NoError(t, settled.Validate())
				}
				msg := "settled at " + boundaries[len(boundaries)-1].Format(time.DateOnly)
				if len(boundaries) > 1 {
					msg = "settled at " + boundaries[0].Format(time.DateOnly) + " then " + boundaries[1].Format(time.DateOnly)
				}
				assertSameCost(t, deleted.TotalCost(first, last), settled.TotalCost(first, last), msg+", all of it")
				assertAmount(t, charge.ListCost, charge.NetCost, settled.TotalCost(first, last).EarlyDeletion, msg+": its early deletion")
				for _, b := range boundaries {
					assertSameCost(t, deleted.TotalCost(first, b), settled.TotalCost(first, b), msg+", before "+b.Format(time.DateOnly))
					assertSameCost(t, deleted.TotalCost(b, last), settled.TotalCost(b, last), msg+", from "+b.Format(time.DateOnly))
				}
				for d := first; d.Before(last); d = d.AddDate(0, 0, 1) {
					next := d.AddDate(0, 0, 1)
					if !assert.InDelta(t, deleted.TotalCost(d, next).Total().ListCost, settled.TotalCost(d, next).Total().ListCost, 1e-12,
						"%s, on %s", msg, d.Format(time.DateOnly)) {
						break
					}
				}
			}
		})
	}
}

// TestSettle_ClosesDatedBeforeAResumesRecordKeepTheirOrder pins #3088's
// review, round 5, findings 2 and 4. Two whole closes of a resume's entry
// dated before its record both take effect at the record. They apply in
// v0.56.0's order, the earlier-dated first, which books its early deletion
// for all of it, and a settlement whose boundary is between them and the
// record, which leaves them unsettled, doesn't change places: it folds the
// entry only to the day of the first (settledTo). So too with a partial
// close dated between, which a whole close placed at the boundary would
// otherwise follow, and close what its listing left.
func TestSettle_ClosesDatedBeforeAResumesRecordKeepTheirOrder(t *testing.T) {
	record := day(2027, 3, 1).Add(30 * time.Minute)
	whole := func(id string, at time.Time) AccrualClose {
		return AccrualClose{ID: id, At: at, Whole: true, Reason: ClosePrune}
	}
	duplicate := AccrualClose{ID: "a-reconcile", At: record.Add(-time.Hour), Whole: true, Reason: CloseReconcile, Duplicate: true}
	partial := AccrualClose{ID: "a-prune", At: record.Add(-time.Hour), Reason: ClosePrune,
		StoredBytes: 4 * gib, Objects: 4, RemainingBytes: 5 * gib, RemainingObjects: 5}
	for name, second := range map[string]AccrualClose{"a duplicate's": duplicate, "a partial prune's": partial} {
		t.Run(name, func(t *testing.T) {
			e := testEntry("r", "p", config.StorageClassGlacierIR, 10*gib, 10, day(2027, 1, 10))
			e.MinDays = 90
			e.Resumed = &AccrualResumed{At: record, StoredBytes: e.PricedBytes(), Objects: e.Objects}
			e.Closes = []AccrualClose{whole("z-prune", record.Add(-2*time.Hour)), second}
			l := AccrualLedger{Entries: []AccrualEntry{e}}
			require.NoError(t, l.Validate())

			first, last := day(2027, 1, 1), day(2027, 7, 1)
			months := storageMonths(e.Start, record)
			month := e.monthly(e.PricedBytes(), e.Objects)
			charge := month.Times(storageMonths(record, record.AddDate(0, 0, 90)))
			got := l.TotalCost(first, last)
			assertAmount(t, month.ListCost*months, month.NetCost*months, got.Storage, "its storage until its record, as v0.56.0 books it")
			assertAmount(t, charge.ListCost, charge.NetCost, got.EarlyDeletion, "the earlier close first, for all of it, as v0.56.0 books it")

			for _, boundaries := range [][]time.Time{{day(2027, 2, 28)}, {day(2027, 3, 1)}, {day(2027, 3, 1), day(2027, 4, 1)}} {
				settled := l
				for _, b := range boundaries {
					var err error
					settled, err = settled.Settle(b, b.AddDate(0, 1, 0))
					require.NoError(t, err)
					require.NoError(t, settled.Validate())
				}
				msg := "settled at " + boundaries[len(boundaries)-1].Format(time.DateOnly)
				assertSameCost(t, got, settled.TotalCost(first, last), msg)
				for _, b := range boundaries {
					assertSameCost(t, l.TotalCost(first, b), settled.TotalCost(first, b), msg+", before "+b.Format(time.DateOnly))
				}
				for d := first; d.Before(last); d = d.AddDate(0, 0, 1) {
					next := d.AddDate(0, 0, 1)
					if !assert.InDelta(t, l.TotalCost(d, next).Total().ListCost, settled.TotalCost(d, next).Total().ListCost, 1e-12,
						"%s, on %s", msg, d.Format(time.DateOnly)) {
						break
					}
				}
			}
		})
	}
}

// TestPlanHand_ARe_attributeBesideACloseBeforeTheSnapshot pins #3088's
// review, round 5, findings 1 and 3, for each entry a reconcile opens at its
// snapshot and dates before it. A close dated before the snapshot, a
// partial one as a merge may bring, takes effect at the snapshot; a
// re-attribute from before it is refused, as any entry's is before its
// record. From the snapshot, the re-attribute books the data and the
// close's early deletion once: p and q together book what the entry alone
// would. And a whole deletion a writer that hadn't seen the re-attribute
// dated before it, merged into the entry, still books its early deletion,
// once.
func TestPlanHand_ARe_attributeBesideACloseBeforeTheSnapshot(t *testing.T) {
	for name, open := range openedBeforeTheSnapshot(t) {
		t.Run(name, func(t *testing.T) {
			o := open(t)
			ran := o.snap.Add(48 * time.Hour)
			first, last := midnightOf(o.start).AddDate(0, 0, -1), o.snap.AddDate(1, 0, 0)

			// Finding 3: a partial close before the snapshot.
			pruned := o.out
			pruned.Entries = slices.Clone(o.out.Entries)
			i := slices.IndexFunc(pruned.Entries, func(x AccrualEntry) bool { return x.ID == o.id })
			require.GreaterOrEqual(t, i, 0)
			e := pruned.Entries[i]
			stored := e.PricedBytes()
			e.Closes = append(slices.Clone(e.Closes), AccrualClose{ID: "prune", At: o.snap.Add(-2 * time.Hour), Reason: ClosePrune,
				StoredBytes: stored * 2 / 5, RemainingBytes: stored - stored*2/5, Objects: e.Objects / 2, RemainingObjects: e.Objects - e.Objects/2})
			pruned.Entries[i] = e
			require.NoError(t, pruned.Validate())
			ra := HandRequest{Op: HandReattribute, Project: e.Project, To: "q", UploadID: e.UploadID, Location: e.Location,
				Class: e.listedClass(), Entry: e.ID, At: o.start, Note: "q's"}
			_, _, _, err := planHand(pruned, ra, ran, handAll)
			assert.ErrorContains(t, err, "was recorded (", "a re-attribute from before its snapshot")
			for _, at := range []time.Time{o.snap, o.snap.Add(24 * time.Hour)} {
				ra.At = at
				moved, _, _, err := planHand(pruned, ra, ran, handAll)
				require.NoError(t, err)
				require.NoError(t, moved.Validate())
				assertSameCost(t, pruned.TotalCost(first, last), moved.TotalCost(first, last), "p and q book once what it books, from "+at.Format(time.RFC3339))
				assertSameCost(t, pruned.TotalCost(first, at), moved.ProjectCost(e.Project, first, at), "p books it until the re-attribute")
			}

			// Finding 1: a stale whole deletion before the re-attribute.
			e = entryByID(t, o.out, o.id)
			at := midnightOf(o.snap).Add(-12 * time.Hour)
			ra.At = o.snap
			once, _, _, err := planHand(o.out, ra, ran, handAll)
			require.NoError(t, err)
			gone := AccrualDeletion{UploadID: e.UploadID, Location: e.Location, Reason: ClosePrune, Whole: true}
			stale, _, err := planDeletion(o.out, gone, at)
			require.NoError(t, err)
			merged := once
			merged.Entries = slices.Clone(once.Entries)
			j := slices.IndexFunc(merged.Entries, func(x AccrualEntry) bool { return x.ID == o.id })
			require.GreaterOrEqual(t, j, 0)
			merged.Entries[j], err = mergeEntry(merged.Entries[j], entryByID(t, stale, o.id))
			require.NoError(t, err)
			require.NoError(t, merged.Validate())
			assertAmount(t, stale.TotalCost(first, last).EarlyDeletion.ListCost, stale.TotalCost(first, last).EarlyDeletion.NetCost,
				merged.TotalCost(first, last).EarlyDeletion, "its early deletion, once")
			assertSameCost(t, stale.TotalCost(first, o.snap), merged.TotalCost(first, o.snap), "its storage until the snapshot, once")
		})
	}
}

// midnightOf is the UTC midnight that starts t's day.
func midnightOf(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}
