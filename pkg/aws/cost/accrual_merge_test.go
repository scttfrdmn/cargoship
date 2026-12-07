package cost

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// The accrual ledger's copies (#1747's review, round 3): what two copies of
// a ledger, an entry or a close can disagree on, and what Settle, Validate
// and the merge make of it.

// TestAccrualLedger_SettleValidatesFirst: with a stale copy of an entry
// (before its settlement) ahead of the settled one, Validate refused the
// ledger but Settle took it: it kept the stale copy, folded January to March
// into the digest a second time and dropped the settled copy's delete, and
// its result passed Validate. Settle now refuses what Validate refuses.
func TestAccrualLedger_SettleValidatesFirst(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassStandard, 10*gib, 10, day(2027, 1, 1))
	fresh := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{e}}, day(2027, 3, 1))
	fresh.Entries[0].Closes = []AccrualClose{{ID: "delete", At: day(2027, 3, 10), Whole: true, Reason: CloseDelete}}
	require.NoError(t, fresh.Validate())

	stale := fresh
	stale.Entries = []AccrualEntry{e, fresh.Entries[0]}
	require.ErrorContains(t, stale.Validate(), "twice")
	_, err := stale.Settle(day(2027, 4, 1), day(2027, 5, 15))
	assert.ErrorContains(t, err, "twice", "Settle refuses what Validate refuses")
}

// TestMergeAccrualClose: two copies of a close differ only in whether, and
// from where, it is settled; the fresh read's copy's is kept, since its
// digest is the one kept and a re-price replays the close as that digest
// folded it (the #1768 review, round 9: a writer's copy settled, or settled
// from earlier, won, so the replay wasn't the digest's). Copies that differ
// in anything else are refused.
func TestMergeAccrualClose(t *testing.T) {
	c := AccrualClose{ID: "c", At: day(2027, 1, 20), Reason: ClosePrune, StoredBytes: 1, Objects: 1, RemainingBytes: 2, RemainingObjects: 2}
	from := c
	from.Settled, from.SettledFrom = true, day(2027, 1, 1)
	later := from
	later.SettledFrom = day(2027, 2, 1)
	for _, tt := range []struct {
		name         string
		fresh, other AccrualClose
	}{
		{"unsettled, a settled copy", c, from},
		{"settled, an unsettled copy", from, c},
		{"settled, a copy settled from earlier", later, from},
		{"settled, a copy settled from later", from, later},
		{"the same", c, c},
	} {
		got, err := mergeClose(tt.fresh, tt.other)
		require.NoError(t, err, tt.name)
		assert.Equal(t, tt.fresh, got, tt.name)
	}

	other := c
	other.At = day(2027, 1, 21)
	_, err := mergeClose(c, other)
	assert.ErrorContains(t, err, "differ")
}

// TestAccrualLedger_SettleRecordsWhereEachCloseWasSettledFrom: Settle marks
// each close it folds with the entry's accrual start then, which a close
// dated before it took effect at: Start for one in time, the boundary
// before for one merged after a settlement. Settling again leaves it.
func TestAccrualLedger_SettleRecordsWhereEachCloseWasSettledFrom(t *testing.T) {
	start := day(2027, 1, 10).Add(5 * time.Hour)
	e := testEntry("e", "p", config.StorageClassStandard, 10*gib, 10, start)
	e.Closes = []AccrualClose{{ID: "in time", At: day(2027, 1, 20), StoredBytes: gib, RemainingBytes: 9 * gib, Objects: 1, RemainingObjects: 9, Reason: ClosePrune}}
	l := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{e}}, day(2027, 2, 1))
	l.Entries[0].Closes = append(l.Entries[0].Closes,
		AccrualClose{ID: "late", At: day(2027, 1, 25), StoredBytes: gib, RemainingBytes: 8 * gib, Objects: 1, RemainingObjects: 8, Reason: ClosePrune})
	l = mustSettle(t, l, day(2027, 3, 1))
	again := mustSettle(t, l, day(2027, 4, 1))
	for _, l := range []AccrualLedger{l, again} {
		byID := map[string]AccrualClose{}
		for _, c := range l.Entries[0].Closes {
			byID[c.ID] = c
		}
		assert.True(t, byID["in time"].Settled)
		assert.Equal(t, start, byID["in time"].SettledFrom, "folded from the entry's start")
		assert.True(t, byID["late"].Settled)
		assert.Equal(t, day(2027, 2, 1), byID["late"].SettledFrom, "folded from the boundary before")
	}
}

// TestMergeAccrualEntry: a union-by-id merge that keeps a stale copy of an
// entry counts its settled stretch again (AccrueFrom back at Start), and one
// that keeps a stale close books its early deletion again. A writer's copy
// merges into the fresh read's with the fresh copy's settlement, its
// AccrueFrom and its closes', and the union of their closes, each merged by
// id, a close only the writer's copy holds unsettled. The store applies
// each writer's changes to a fresh read and settles again (#1472's second
// half); this is the safety net.
func TestMergeAccrualEntry(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassStandardIA, 10*gib, 100, day(2027, 1, 1))
	e.MinDays = 30
	e.Closes = []AccrualClose{{
		ID: "prune", At: day(2027, 1, 20), Reason: ClosePrune,
		StoredBytes: 4 * gib, Objects: 40, RemainingBytes: 6 * gib, RemainingObjects: 60,
	}}
	fresh := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{e}}, day(2027, 3, 1))
	require.Len(t, fresh.Entries, 1)
	later := fresh.Entries[0]
	require.True(t, later.Closes[0].Settled)
	stale := e // before the settlement, with another writer's delete
	stale.Closes = append(stale.Closes, AccrualClose{ID: "delete", At: day(2027, 5, 1), Whole: true, Reason: CloseDelete})

	want := fresh
	want.Entries = []AccrualEntry{later}
	want.Entries[0].Closes = append(slices.Clone(later.Closes), stale.Closes[1])
	got, err := mergeEntry(later, stale)
	require.NoError(t, err)
	assert.Equal(t, later.AccrueFrom, got.AccrueFrom, "the fresh copy's AccrueFrom")
	require.Len(t, got.Closes, 2)
	assert.Equal(t, later.Closes[0], got.Closes[0], "the prune stays settled, from where it was")
	merged := fresh
	merged.Entries = []AccrualEntry{got}
	require.NoError(t, merged.Validate())
	for _, w := range [][2]time.Time{{day(2027, 1, 1), day(2027, 3, 1)}, {day(2027, 3, 1), day(2027, 6, 1)}, lifetime} {
		assertSameCost(t, want.TotalCost(w[0], w[1]), merged.TotalCost(w[0], w[1]), w[0].Format(time.DateOnly))
	}

	// A writer's copy settled further than the fresh read's was settled into
	// a digest that isn't kept: the fresh copy's settlement is kept, so the
	// next settlement books what the kept digest hasn't (the #1768 review,
	// round 9).
	ahead := later
	ahead.Closes = append(slices.Clone(later.Closes), AccrualClose{ID: "late", At: day(2027, 2, 10), StoredBytes: gib, Objects: 10,
		RemainingBytes: 5 * gib, RemainingObjects: 50, Reason: ClosePrune, Settled: true, SettledFrom: day(2027, 3, 1)})
	ahead.AccrueFrom = day(2027, 4, 1)
	got, err = mergeEntry(e, ahead)
	require.NoError(t, err)
	assert.Equal(t, e.AccrueFrom, got.AccrueFrom, "the fresh copy's AccrueFrom")
	require.Len(t, got.Closes, 2)
	assert.Equal(t, e.Closes[0], got.Closes[0], "the fresh copy's prune, unsettled")
	assert.False(t, got.Closes[1].Settled, "a close the fresh copy doesn't hold, unsettled")
	assert.True(t, got.Closes[1].SettledFrom.IsZero())
	require.NoError(t, AccrualLedger{Entries: []AccrualEntry{got}}.Validate())

	// Two adoptions of one record can price it differently: the higher net
	// rate wins (errs high), whichever copy is first.
	cheap, dear := e, e
	dear.Rate = tableRate(config.StorageClassStandardIA, 0.9)
	for _, pair := range [][2]AccrualEntry{{cheap, dear}, {dear, cheap}} {
		got, err := mergeEntry(pair[0], pair[1])
		require.NoError(t, err)
		assert.Equal(t, dear.Rate, got.Rate)
	}

	// The copy written with the upload's record keeps its rate, frozen at the
	// upload (P11), and its location, over an adoption of the same record by a
	// writer that loaded between the record's save and the entry's, at any
	// rate.
	recorded := e
	recorded.Location = "s3://b/p"
	adopted := e
	adopted.Origin = AccrualAdopted
	adopted.Rate = tableRate(config.StorageClassStandardIA, 0.95)
	for _, pair := range [][2]AccrualEntry{{recorded, adopted}, {adopted, recorded}} {
		got, err := mergeEntry(pair[0], pair[1])
		require.NoError(t, err)
		assert.Equal(t, AccrualFromRecord, got.Origin)
		assert.Equal(t, recorded.Rate, got.Rate, "the rate frozen at the upload")
		assert.Equal(t, "s3://b/p", got.Location)
	}

	// What became of the record is the ledger's copy's: an adoption marked as
	// carried keeps the mark when the copy written with the record takes it
	// over (a writer's own never says). Two copies that say differently are
	// refused.
	carried := adopted
	carried.Left = AccrualLeftCarried
	for _, pair := range [][2]AccrualEntry{{recorded, carried}, {carried, recorded}} {
		got, err := mergeEntry(pair[0], pair[1])
		require.NoError(t, err)
		assert.Equal(t, AccrualFromRecord, got.Origin)
		assert.Equal(t, AccrualLeftCarried, got.Left, "the mark is kept")
	}
	gone := recorded
	gone.Left = AccrualLeftGone
	_, err = mergeEntry(carried, gone)
	assert.ErrorContains(t, err, "what became of its record")

	conflict := stale
	conflict.Closes = slices.Clone(stale.Closes)
	conflict.Closes[0].RemainingBytes++
	_, err = mergeEntry(later, conflict)
	assert.ErrorContains(t, err, "differ")
	_, err = mergeEntry(e, testEntry("other", "p", config.StorageClassStandardIA, gib, 1, day(2027, 1, 1)))
	assert.ErrorContains(t, err, "id")
}

// TestAccrualLedger_SettleDropsALeftRecordsEntryWhole: a fully closed entry
// settles into its digest and is dropped. Its id is kept, so its record
// isn't adopted again, while the record is in the legacy ledger; one whose
// record has left (Left) isn't, as adoption has accounted for the record
// and no adoption can find it again (it would be a leaver again).
func TestAccrualLedger_SettleDropsALeftRecordsEntryWhole(t *testing.T) {
	closed := func(id string, left AccrualLeft) AccrualEntry {
		e := testEntry(id, "p", config.StorageClassStandard, gib, 1, day(2027, 1, 1))
		e.Closes = []AccrualClose{{ID: "c-" + id, At: day(2027, 1, 20), Whole: true, Reason: CloseDelete}}
		e.Left = left
		return e
	}
	for _, left := range []AccrualLeft{AccrualLeftCarried, AccrualLeftGone} {
		got := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{closed("there", ""), closed("left", left)}}, day(2027, 3, 1))
		assert.Empty(t, got.Entries, "both settled away")
		var ids []string
		for _, x := range got.Digests["p"].Dropped {
			ids = append(ids, x.ID)
		}
		assert.Equal(t, []string{"there"}, ids, "%s: only the id of the entry whose record is there", left)
	}
}

// TestAccrualEntry_PruneOfEmptyObjects: a prune of zero-byte objects lists
// objects and no bytes. Validate refused it ("must list both"), which would
// refuse the store. A dimension the entry itself has none of needn't be
// listed.
func TestAccrualEntry_PruneOfEmptyObjects(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassStandard, 0, 5, day(2027, 1, 1))
	e.Closes = []AccrualClose{{ID: "c", At: day(2027, 2, 1), Reason: ClosePrune, Objects: 3, RemainingObjects: 2}}
	require.NoError(t, e.Validate())
	_, closed := e.ClosedAt()
	assert.False(t, closed, "two empty objects are left")

	e.RawBytes = gib // the entry has bytes, so the prune must list them
	assert.ErrorContains(t, e.Validate(), "both")

	// What counts is what is open at the close: after a prune that took all
	// the bytes, a prune of the empty objects left lists none.
	e.Closes = []AccrualClose{
		{ID: "bytes", At: day(2027, 2, 1), Reason: ClosePrune, StoredBytes: gib, Objects: 2, RemainingObjects: 3},
		{ID: "empty", At: day(2027, 3, 1), Reason: ClosePrune, Objects: 1, RemainingObjects: 2},
	}
	require.NoError(t, e.Validate())
	_, closed = e.ClosedAt()
	assert.False(t, closed, "two empty objects are left")
}

// TestAccrualEntry_ValidateRecordedClassSpelling: a recorded class is one
// CargoShip doesn't model, however it is spelled: deep_archive is
// DEEP_ARCHIVE.
func TestAccrualEntry_ValidateRecordedClassSpelling(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassStandard, gib, 1, day(2027, 1, 1))
	e.RecordedClass = "EXPRESS_ONEZONE"
	require.NoError(t, e.Validate())
	for _, spelling := range []string{"DEEP_ARCHIVE", "deep_archive", "deep-archive"} {
		e.RecordedClass = spelling
		assert.ErrorContains(t, e.Validate(), "recorded class", spelling)
	}
}

// TestNewAccrualEntry_UnpricedClass: a class the table has no price for at
// all is adopted at the table's highest storage price, which errs high, and
// says so. EXPRESS_ONEZONE has its own, above every class CargoShip models.
func TestNewAccrualEntry_UnpricedClass(t *testing.T) {
	highest := 0.0
	for _, c := range append(pricingfallback.Classes(), "REDUCED_REDUNDANCY", "EXPRESS_ONEZONE") {
		price, own := pricingfallback.StoragePriceErringHigh(c)
		assert.True(t, own, c)
		highest = max(highest, price)
	}
	express, _ := pricingfallback.StoragePriceErringHigh("EXPRESS_ONEZONE")
	assert.InDelta(t, 0.11, express, 1e-12, "EXPRESS_ONEZONE's own price, not STANDARD's")

	price, own := pricingfallback.StoragePriceErringHigh("SOME_NEW_CLASS")
	assert.False(t, own, "flagged")
	assert.InDelta(t, highest, price, 1e-12, "the table's highest")

	// A record with no class is STANDARD (NewAccrualEntry), not unpriced.
	price, own = pricingfallback.StoragePriceErringHigh("")
	assert.True(t, own)
	assert.InDelta(t, pricingfallback.StoragePrice(config.StorageClassStandard), price, 1e-12, "no class is STANDARD")
}
