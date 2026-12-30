package cost

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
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

// TestSettle_AStaleDeletionBeforeARe_attributeClosesWhereItTakesEffect
// pins the order #3088's review, round 4, gives a whole close of such an
// entry: where it takes effect (takesEffectFrom), which settling the
// accrual before it doesn't move. A writer that hadn't seen the entry
// re-attributed deletes its data, dated before the re-attribute, and the
// two closes merge. The deletion takes effect at the snapshot, after the
// re-attribute's, so the entry is closed by the re-attribute and the data
// is the other project's from then. By the deletion's date, it closed the
// entry at the snapshot, and both projects counted the data until then.
// Settled between the re-attribute and the snapshot, no window changes.
func TestSettle_AStaleDeletionBeforeARe_attributeClosesWhereItTakesEffect(t *testing.T) {
	for name, open := range openedBeforeTheSnapshot(t) {
		t.Run(name, func(t *testing.T) {
			o := open(t)
			e := entryByID(t, o.out, o.id)
			snapDay := midnightOf(o.snap)
			moved := snapDay.Add(-12 * time.Hour)
			at := o.start.Add(moved.Sub(o.start) / 2)
			ra := HandRequest{Op: HandReattribute, Project: e.Project, To: "q", UploadID: e.UploadID, Location: e.Location,
				Class: e.listedClass(), Entry: e.ID, At: moved, Note: "q's"}
			once, _, _, err := planHand(o.out, ra, o.snap.Add(time.Hour), handAll)
			require.NoError(t, err)
			stale, _, err := planDeletion(o.out, AccrualDeletion{UploadID: e.UploadID, Location: e.Location, Reason: ClosePrune, Whole: true}, at)
			require.NoError(t, err)
			merged := once
			merged.Entries = slices.Clone(once.Entries)
			i := slices.IndexFunc(merged.Entries, func(x AccrualEntry) bool { return x.ID == o.id })
			require.GreaterOrEqual(t, i, 0)
			merged.Entries[i], err = mergeEntry(merged.Entries[i], entryByID(t, stale, o.id))
			require.NoError(t, err)
			require.NoError(t, merged.Validate())
			require.Len(t, merged.Entries[i].Closes, 2, "the re-attribute's and the deletion's")

			end, closed := merged.Entries[i].ClosedAt()
			require.True(t, closed)
			assert.Equal(t, moved, end, "closed by its re-attribute, before the deletion takes effect")
			bytes, objects, _ := e.openSize()
			month := e.monthly(bytes, objects)
			months := storageMonths(o.start, o.snap)
			var stored pricelist.Amount
			for _, x := range merged.Entries {
				if x.UploadID == e.UploadID {
					stored = stored.Plus(x.Cost(o.start, o.snap).Storage)
				}
			}
			assertAmount(t, month.ListCost*months, month.NetCost*months, stored, "the data once until the snapshot")

			settled, err := merged.Settle(snapDay, snapDay.AddDate(0, 1, 0))
			require.NoError(t, err)
			require.NoError(t, settled.Validate())
			first, last := midnightOf(o.start).AddDate(0, 0, -1), snapDay.AddDate(0, 6, 0)
			for _, w := range [][2]time.Time{{first, snapDay}, {snapDay, last}, {first, last}} {
				assertSameCost(t, merged.TotalCost(w[0], w[1]), settled.TotalCost(w[0], w[1]), w[0].Format(time.DateOnly)+" to "+w[1].Format(time.DateOnly))
			}
		})
	}
}

// midnightOf is the UTC midnight that starts t's day.
func midnightOf(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}
