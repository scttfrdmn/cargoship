package cost

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// The accrual ledger's inputs (#1747's review, round 2): what a close, a
// rate, a minimum or a ledger can say that the arithmetic must not take at
// face value.

// mustSettle settles l at boundary, as a caller would a month and a half
// later.
func mustSettle(t *testing.T, l AccrualLedger, boundary time.Time) AccrualLedger {
	t.Helper()
	out, err := l.Settle(boundary, boundary.AddDate(0, 1, 14))
	require.NoError(t, err)
	return out
}

// lifetime is a window that holds every test's accrual.
var lifetime = [2]time.Time{day(2026, 1, 1), day(2030, 1, 1)}

// deepMonth is a month of one 1 GiB DEEP_ARCHIVE object at list: the size and
// 32 KB at the class's rate, 8 KB at STANDARD's.
func deepMonth() float64 {
	return (1+32768.0/(1<<30))*pricingfallback.StoragePrice(config.StorageClassDeepArchive) +
		8192.0/(1<<30)*pricingfallback.StoragePrice(config.StorageClassStandard)
}

// TestAccrualEntry_PartialCloseWithOneDimension: a partial close that gives
// only objects, or only bytes, used to zero the dimension it didn't give, so
// what was left accrued nothing (objects only) or lost its minimum size
// (bytes only). The missing one now follows the other's fraction, and
// Validate refuses such a close: a prune's listing has both.
func TestAccrualEntry_PartialCloseWithOneDimension(t *testing.T) {
	const kb10 = 10 * 1024
	tests := []struct {
		name           string
		class          config.StorageClass
		bytes, objects int64
		close          AccrualClose
		februaryGB     float64 // billed GB left in February
	}{
		{
			name: "objects only", class: config.StorageClassStandard, bytes: 10 * gib, objects: 100,
			close:      AccrualClose{ID: "c", At: day(2027, 2, 1), Reason: ClosePrune, Objects: 40, RemainingObjects: 60},
			februaryGB: 6,
		},
		{
			name: "bytes only", class: config.StorageClassStandardIA, bytes: 1_000_000 * kb10, objects: 1_000_000,
			close:      AccrualClose{ID: "c", At: day(2027, 2, 1), Reason: ClosePrune, StoredBytes: 500_000 * kb10, RemainingBytes: 500_000 * kb10},
			februaryGB: 500_000 * 128.0 / (1024 * 1024), // half the objects, each billed at 128 KB
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := testEntry("e", "p", tt.class, tt.bytes, tt.objects, day(2027, 1, 1))
			e.MinDays = pricingfallback.MinStorageDays(tt.class)
			e.Closes = []AccrualClose{tt.close}
			rate := pricingfallback.StoragePrice(tt.class)
			assertAmount(t, tt.februaryGB*rate, 0.8*tt.februaryGB*rate, e.Cost(day(2027, 2, 1), day(2027, 3, 1)).Storage, "February")
			assert.ErrorContains(t, e.Validate(), "both")
		})
	}
}

// TestAccrualEntry_ValidateRefusesMissingRates: a rate of 0, or a class's
// second rate left out, priced storage at $0. Net may be 0 (credits).
func TestAccrualEntry_ValidateRefusesMissingRates(t *testing.T) {
	tests := []struct {
		name   string
		class  config.StorageClass
		mutate func(*AccrualRate)
		want   string // "" is valid
	}{
		{"no storage rate", config.StorageClassStandard, func(r *AccrualRate) { r.List, r.Net = 0, 0 }, "storage rate"},
		{"GLACIER without STANDARD's rate for its 8 KB", config.StorageClassGlacier, func(r *AccrualRate) { r.StandardList = 0 }, "STANDARD"},
		{"DEEP_ARCHIVE without STANDARD's rate for its 8 KB", config.StorageClassDeepArchive, func(r *AccrualRate) { r.StandardList = 0 }, "STANDARD"},
		{"INTELLIGENT_TIERING without its monitoring fee", config.StorageClassIntelligentTiering, func(r *AccrualRate) { r.MonitoringList = 0 }, "monitoring"},
		{"a net of 0 is a price", config.StorageClassStandard, func(r *AccrualRate) { r.Net = 0 }, ""},
		{"STANDARD needs neither second rate", config.StorageClassStandard, func(r *AccrualRate) { r.StandardList, r.MonitoringList = 0, 0 }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := testEntry("e", "p", tt.class, gib, 1, day(2027, 1, 1))
			e.MinDays = pricingfallback.MinStorageDays(tt.class)
			tt.mutate(&e.Rate)
			if tt.want == "" {
				assert.NoError(t, e.Validate())
			} else {
				assert.ErrorContains(t, e.Validate(), tt.want)
			}
		})
	}
}

// TestAccrualLedger_LateCloseAfterSettlement: a delete stamped before the
// entry's settled accrual (another writer's clock, a late merge) lost its
// early deletion, and Settle then dropped the entry with the charge never in
// the digest. It now closes at the settled boundary: the digest keeps the
// storage it settled, and the rest of the minimum is booked there.
func TestAccrualLedger_LateCloseAfterSettlement(t *testing.T) {
	e := testEntry("late", "p", config.StorageClassDeepArchive, gib, 1, day(2027, 1, 1))
	e.MinDays = 180
	settled := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{e}}, day(2027, 3, 1))
	require.Len(t, settled.Entries, 1)
	settled.Entries[0].Closes = []AccrualClose{{ID: "c", At: day(2027, 2, 15), Whole: true, Reason: CloseDelete}}

	minMonths := 5 + 29.0/30 // 1 January to 30 June 2027
	assertAmount(t, minMonths*deepMonth(), 0.8*minMonths*deepMonth(), settled.TotalCost(lifetime[0], lifetime[1]).Total(), "the whole minimum")

	again := mustSettle(t, settled, day(2027, 4, 1))
	assert.Empty(t, again.Entries, "closed before the boundary: dropped")
	assertAmount(t, minMonths*deepMonth(), 0.8*minMonths*deepMonth(), again.TotalCost(lifetime[0], lifetime[1]).Total(), "and kept in the digest")
	assert.Positive(t, again.Digests["p"].Days["2027-03-01"].EarlyDeletion.ListCost, "booked at the boundary it arrived after")
}

// TestAccrualLedger_LateCloseBeforeASettledOne: a prune that arrives after a
// settlement, dated before a prune already settled, applies first (the
// order is the deletions'), at the settled boundary. Its early deletion is
// booked there; the settled prune's isn't booked again; and settling later
// changes no window.
func TestAccrualLedger_LateCloseBeforeASettledOne(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassGlacierIR, 10*gib, 100, day(2027, 2, 1))
	e.MinDays = 90 // to 2 May
	e.Closes = []AccrualClose{{
		ID: "second", At: day(2027, 2, 25), Reason: ClosePrune,
		StoredBytes: gib, Objects: 10, RemainingBytes: 4 * gib, RemainingObjects: 40,
	}}
	settled := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{e}}, day(2027, 3, 1))
	require.Len(t, settled.Entries, 1)
	require.True(t, settled.Entries[0].Closes[0].Settled)
	require.NoError(t, settled.Validate())
	settled.Entries[0].Closes = append(settled.Entries[0].Closes, AccrualClose{
		ID: "first", At: day(2027, 2, 15), Reason: ClosePrune,
		StoredBytes: 5 * gib, Objects: 50, RemainingBytes: 5 * gib, RemainingObjects: 50,
	})
	require.NoError(t, settled.Validate())

	rate := pricingfallback.StoragePrice(config.StorageClassGlacierIR)
	march := settled.TotalCost(day(2027, 3, 1), day(2027, 4, 1))
	assertAmount(t, 4*rate, 0.8*4*rate, march.Storage, "March: what the second prune's listing left")
	early := 5 * storageMonths(day(2027, 3, 1), day(2027, 5, 2))
	assertAmount(t, early*rate, 0.8*early*rate, march.EarlyDeletion, "March: the first prune's 5 GiB, from the boundary; the second's not again")

	windows := [][2]time.Time{
		{day(2027, 2, 1), day(2027, 3, 1)}, {day(2027, 3, 1), day(2027, 4, 1)},
		{day(2027, 4, 1), day(2027, 5, 1)}, {day(2027, 5, 1), day(2027, 6, 1)}, lifetime,
	}
	for _, boundary := range []time.Time{day(2027, 4, 1), day(2027, 5, 1)} {
		later := mustSettle(t, settled, boundary)
		require.NoError(t, later.Validate())
		for _, w := range windows {
			assertSameCost(t, settled.TotalCost(w[0], w[1]), later.TotalCost(w[0], w[1]),
				"settled at "+boundary.Format(time.DateOnly)+", "+w[0].Format(time.DateOnly))
		}
	}
}

// TestAccrualLedger_LateWholeCloseBeforeASettledPrune (#1747's review,
// round 3): a delete that arrives after a settlement, dated before a prune
// already settled, took effect first in the order of the deletions' times. It
// closed all 10 GiB, so the prune never applied, and its 4 GiB, whose early
// deletion the digest already holds, was charged again: more than S3 bills
// for deleting the whole entry early. A late whole close now takes its place
// at the settled boundary, after the prune, and closes what the prune left.
func TestAccrualLedger_LateWholeCloseBeforeASettledPrune(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassDeepArchive, 10*gib, 10, day(2027, 1, 1))
	e.MinDays = 180 // to 30 June
	e.Closes = []AccrualClose{{
		ID: "prune", At: day(2027, 1, 20), Reason: ClosePrune,
		StoredBytes: 4 * gib, Objects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6,
	}}
	settled := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{e}}, day(2027, 3, 1))
	require.Len(t, settled.Entries, 1)
	settled.Entries[0].Closes = append(settled.Entries[0].Closes, AccrualClose{ID: "delete", At: day(2027, 1, 10), Whole: true, Reason: CloseDelete})
	require.NoError(t, settled.Validate())

	// The most S3 bills for 10 GiB deleted before its minimum: the minimum.
	whole := e.monthly(10*gib, 10).Times(storageMonths(day(2027, 1, 1), day(2027, 6, 30)))
	assertAmount(t, whole.ListCost, whole.NetCost, settled.TotalCost(lifetime[0], lifetime[1]).Total(), "the whole minimum, once")
	again := mustSettle(t, settled, day(2027, 4, 1))
	assert.Empty(t, again.Entries, "closed at the boundary it arrived after: dropped")
	assertAmount(t, whole.ListCost, whole.NetCost, again.TotalCost(lifetime[0], lifetime[1]).Total(), "and settled")
}

// TestAccrualEntry_PartialBeforeWholeAtOneInstant (#1747's review, round
// 4): a late delete takes effect at the settled boundary, and a prune
// stamped at that same instant applied before or after it by their ids, so
// the total depended on the ids. At one instant a partial close now applies
// first, and the delete closes what the prune's listing left.
func TestAccrualEntry_PartialBeforeWholeAtOneInstant(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassDeepArchive, 10*gib, 10, day(2027, 1, 1))
	e.MinDays = 180 // to 30 June
	settled := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{e}}, day(2027, 3, 1))
	require.Len(t, settled.Entries, 1)
	prune := AccrualClose{At: day(2027, 3, 1), Reason: ClosePrune, StoredBytes: 4 * gib, Objects: 4, RemainingBytes: 5 * gib, RemainingObjects: 5}
	del := AccrualClose{At: day(2027, 1, 10), Whole: true, Reason: CloseDelete} // late: takes effect on 1 March

	rest := storageMonths(day(2027, 3, 1), day(2027, 6, 30))
	settledPart := e.monthly(10*gib, 10).Times(storageMonths(day(2027, 1, 1), day(2027, 3, 1)))
	pruned := e.monthly(int64(math.Round(10*float64(gib)*4/9)), 4).Times(rest) // 4/9 of what was open
	deleted := e.monthly(5*gib, 5).Times(rest)                                 // what the prune's listing left
	want := settledPart.Plus(pruned).Plus(deleted)
	for _, ids := range [][2]string{{"a", "b"}, {"b", "a"}} {
		l := settled
		l.Entries = []AccrualEntry{settled.Entries[0]}
		p, d := prune, del
		p.ID, d.ID = ids[0], ids[1]
		l.Entries[0].Closes = []AccrualClose{d, p}
		require.NoError(t, l.Validate())
		assertAmount(t, want.ListCost, want.NetCost, l.TotalCost(lifetime[0], lifetime[1]).Total(), "prune "+p.ID+", delete "+d.ID)
	}
}

// TestAccrualEntry_ValidateSettledClose: a close marked settled is before
// the entry's settled accrual; one after it would book no early deletion.
func TestAccrualEntry_ValidateSettledClose(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassStandardIA, gib, 10, day(2027, 2, 1))
	e.MinDays = 30
	e.AccrueFrom = day(2027, 3, 1)
	e.Closes = []AccrualClose{{ID: "c", At: day(2027, 2, 10), Whole: true, Reason: CloseDelete, Settled: true}}
	require.NoError(t, e.Validate())
	e.Closes[0].At = day(2027, 3, 1)
	assert.ErrorContains(t, e.Validate(), "settled")
}

// TestAccrualLedger_SettleKeepsASettledCloseOnce: a prune before the boundary
// books its early deletion into the digest, and the entry stays open. Its
// charge is not counted again by the entry, however often it is settled.
// Without the entry's guard on settled charges, this double-counts.
func TestAccrualLedger_SettleKeepsASettledCloseOnce(t *testing.T) {
	e := testEntry("pc", "p", config.StorageClassStandardIA, 10*gib, 100, day(2027, 2, 1))
	e.MinDays = 30
	e.Closes = []AccrualClose{{
		ID: "prune", At: day(2027, 2, 10), Reason: ClosePrune,
		StoredBytes: 3 * gib, Objects: 40, RemainingBytes: 5 * gib, RemainingObjects: 60,
	}}
	l := AccrualLedger{Entries: []AccrualEntry{e}}
	once := mustSettle(t, l, day(2027, 3, 1))
	twice := mustSettle(t, once, day(2027, 4, 1))
	require.Len(t, twice.Entries, 1, "a prune leaves the rest open")
	require.Positive(t, l.TotalCost(day(2027, 2, 10), day(2027, 2, 11)).EarlyDeletion.ListCost)

	for _, w := range [][2]time.Time{
		{day(2027, 2, 1), day(2027, 3, 1)},
		{day(2027, 2, 10), day(2027, 2, 11)},
		{day(2027, 3, 1), day(2027, 4, 1)},
		{day(2027, 4, 1), day(2027, 5, 1)},
		lifetime,
	} {
		name := w[0].Format(time.DateOnly)
		assertSameCost(t, l.TotalCost(w[0], w[1]), once.TotalCost(w[0], w[1]), "settled once "+name)
		assertSameCost(t, l.TotalCost(w[0], w[1]), twice.TotalCost(w[0], w[1]), "settled twice "+name)
	}
}

// TestAccrualLedger_SettleRefusesABoundaryAfterNow: settlement folds only the
// past; a boundary after now would fold projected storage into the digest.
func TestAccrualLedger_SettleRefusesABoundaryAfterNow(t *testing.T) {
	now := day(2027, 4, 15)
	_, err := settleLedger().Settle(day(2027, 5, 1), now)
	assert.ErrorContains(t, err, "after")
	_, err = settleLedger().Settle(SettlementBoundary(now), now)
	assert.NoError(t, err)
}

// TestAccrualEntry_DuplicateCloseIDs: the same close twice applied twice, and
// booked its early deletion twice. It is applied once, and Validate refuses
// it.
func TestAccrualEntry_DuplicateCloseIDs(t *testing.T) {
	e := testEntry("d", "p", config.StorageClassStandardIA, 10*gib, 100, day(2027, 4, 1))
	e.MinDays = 30
	c := AccrualClose{
		ID: "prune", At: day(2027, 4, 11), Reason: ClosePrune,
		StoredBytes: 3 * gib, Objects: 40, RemainingBytes: 5 * gib, RemainingObjects: 60,
	}
	once, twice := e, e
	once.Closes = []AccrualClose{c}
	twice.Closes = []AccrualClose{c, c}
	assertSameCost(t, once.Cost(lifetime[0], lifetime[1]), twice.Cost(lifetime[0], lifetime[1]), "applied once")
	assert.ErrorContains(t, twice.Validate(), "twice")
}

// settledLedger is settleLedger settled at 1 March 2027: e2 is dropped into
// p's digest, e1 and e4 accrue from 1 March.
func settledLedger(t *testing.T) AccrualLedger {
	t.Helper()
	return mustSettle(t, settleLedger(), day(2027, 3, 1))
}

// TestAccrualLedger_Validate: what makes a ledger unreadable as a whole.
func TestAccrualLedger_Validate(t *testing.T) {
	require.NoError(t, settledLedger(t).Validate())
	e2 := settleLedger().Entries[1]
	tests := []struct {
		name   string
		mutate func(*AccrualLedger)
		want   string
	}{
		{"two entries with one id", func(l *AccrualLedger) { l.Entries = append(l.Entries, l.Entries[0]) }, "twice"},
		{"an entry its digest dropped", func(l *AccrualLedger) { l.Entries = append(l.Entries, e2) }, "dropped"},
		{"settled accrual with no digest", func(l *AccrualLedger) {
			e := testEntry("r1", "r", config.StorageClassStandard, gib, 1, day(2027, 1, 1))
			e.AccrueFrom = day(2027, 6, 1)
			l.Entries = append(l.Entries, e)
		}, "settled"},
		{"accrual from after what its digest settled", func(l *AccrualLedger) { l.Entries[0].AccrueFrom = day(2027, 4, 1) }, "settled"},
		{"dropped ids out of order", func(l *AccrualLedger) {
			d := l.Digests["p"]
			d.Dropped = []AccrualDropped{{ID: "e2"}, {ID: "a"}}
			l.Digests["p"] = d
		}, "sorted"},
		{"a dropped id twice", func(l *AccrualLedger) {
			d := l.Digests["p"]
			d.Dropped = []AccrualDropped{{ID: "e2"}, {ID: "e2"}}
			l.Digests["p"] = d
		}, "sorted"},
		{"an entry that can't be priced", func(l *AccrualLedger) { l.Entries[0].Rate.List = 0 }, "storage rate"},
		{"a digest that can't be read", func(l *AccrualLedger) {
			d := l.Digests["q"]
			d.Days = map[string]AccrualCost{"someday": {}}
			l.Digests["q"] = d
		}, "day"},
	}
	carried := AccrualSeen{Records: 2, Bytes: 2 * gib, First: day(2026, 1, 1), Last: day(2026, 1, 2)}
	for name, bad := range map[string]func(*AccrualSeen){
		"a negative count":          func(s *AccrualSeen) { s.Records = -1 },
		"negative bytes":            func(s *AccrualSeen) { s.Bytes = -1 },
		"records with no first":     func(s *AccrualSeen) { s.First = time.Time{} },
		"a last before their first": func(s *AccrualSeen) { s.Last = s.First.Add(-time.Hour) },
	} {
		for field, set := range map[string]func(*AccrualDigest, AccrualSeen){
			"carried totals": func(d *AccrualDigest, s AccrualSeen) { d.Carried = s },
			"most carried":   func(d *AccrualDigest, s AccrualSeen) { d.Carried, d.CarriedPeak = carried, s },
		} {
			s := carried
			bad(&s)
			tests = append(tests, struct {
				name   string
				mutate func(*AccrualLedger)
				want   string
			}{field + ": " + name, func(l *AccrualLedger) {
				d := l.Digests["q"]
				set(&d, s)
				l.Digests["q"] = d
			}, field})
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := settledLedger(t)
			tt.mutate(&l)
			assert.ErrorContains(t, l.Validate(), tt.want)
		})
	}
}

// TestAccrualLedger_CostCountsAnEntryOnce: an entry id twice counted twice,
// and a stale copy of a dropped entry counted beside its digest. The totals
// now take an id once, and skip one already dropped; Settle refuses both
// (TestAccrualLedger_SettleValidatesFirst).
func TestAccrualLedger_CostCountsAnEntryOnce(t *testing.T) {
	want := settledLedger(t)
	dup := settledLedger(t)
	dup.Entries = append(dup.Entries, dup.Entries[0])
	stale := settledLedger(t)
	stale.Entries = append(stale.Entries, settleLedger().Entries[1]) // e2, dropped

	for name, l := range map[string]AccrualLedger{"a duplicate entry": dup, "a dropped entry's stale copy": stale} {
		assertSameCost(t, want.TotalCost(lifetime[0], lifetime[1]), l.TotalCost(lifetime[0], lifetime[1]), name+": total")
		assertSameCost(t, want.ProjectCost("p", lifetime[0], lifetime[1]), l.ProjectCost("p", lifetime[0], lifetime[1]), name+": project")
		_, err := l.Settle(day(2027, 4, 1), day(2027, 5, 15))
		assert.Error(t, err, name+": not settled")
	}
}

// TestAccrualEntry_ValidateMinDays: a minimum is the class's, or longer, and
// at most ten years. 200000 days overflowed time.Duration, so the minimum
// ended in the past and the early deletion was $0.
func TestAccrualEntry_ValidateMinDays(t *testing.T) {
	tests := []struct {
		name    string
		class   config.StorageClass
		minDays int
		valid   bool
	}{
		{"its class's", config.StorageClassDeepArchive, 180, true},
		{"longer than its class's (one since lowered)", config.StorageClassStandardIA, 90, true},
		{"below its class's", config.StorageClassDeepArchive, 0, false},
		{"below GLACIER_IR's", config.StorageClassGlacierIR, 30, false},
		{"over ten years", config.StorageClassStandard, 3651, false},
		{"one that overflowed", config.StorageClassDeepArchive, 200_000, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := testEntry("e", "p", tt.class, gib, 1, day(2027, 1, 1))
			e.MinDays = tt.minDays
			if tt.valid {
				assert.NoError(t, e.Validate())
			} else {
				assert.ErrorContains(t, e.Validate(), "minimum")
			}
		})
	}

	// Even unvalidated, a long minimum ends in the future, so a delete books
	// its early deletion.
	e := testEntry("e", "p", config.StorageClassDeepArchive, gib, 1, day(2027, 1, 1))
	e.MinDays = 200_000
	e.Closes = []AccrualClose{{ID: "c", At: day(2027, 1, 11), Whole: true, Reason: CloseDelete}}
	assert.Positive(t, e.Cost(day(2027, 1, 1), day(2027, 2, 1)).EarlyDeletion.ListCost)
}

// TestAccrualDigest_CostTakesTheWholeFirstDay: a window from a time within a
// day, such as a lifetime window from a project's first record, lost that
// day's settled accrual and requests. It takes the whole day, erring high.
func TestAccrualDigest_CostTakesTheWholeFirstDay(t *testing.T) {
	d := AccrualDigest{SettledThrough: day(2027, 2, 1), Days: map[string]AccrualCost{
		"2027-01-10": {Storage: pricelist.NewAmount(1, 0.8), Requests: pricelist.NewAmount(0.1, 0.08)},
	}}
	got := d.Cost(day(2027, 1, 10).Add(13*time.Hour+7*time.Minute), day(2027, 2, 1))
	assertSameCost(t, d.Days["2027-01-10"], got, "the whole first day")
}

// TestNewAccrualEntry_UnmodelledClass: a record in a class CargoShip doesn't
// price (REDUCED_REDUNDANCY, from before #1463) is adopted under STANDARD's
// billing rules, which are RRS's too (no minimum size or duration), and keeps
// the class it recorded. The rate is the caller's: RRS lists above STANDARD,
// so the table now holds its own price.
func TestNewAccrualEntry_UnmodelledClass(t *testing.T) {
	const rrs = config.StorageClass("REDUCED_REDUNDANCY")
	r := CostRecord{Timestamp: day(2026, 6, 1), StorageClass: string(rrs), SizeBytes: gib, JobID: "old", ProjectID: "p"}
	rate := tableRate(rrs, 1)
	e := NewAccrualEntry(r, 0, rate, pricelist.Amount{}, AccrualAdopted)
	assert.Equal(t, config.StorageClassStandard, e.Class)
	assert.Equal(t, string(rrs), e.RecordedClass)
	assert.Zero(t, e.MinDays)
	require.NoError(t, e.Validate())
	assert.Greater(t, pricingfallback.StoragePrice(rrs), pricingfallback.StoragePrice(config.StorageClassStandard),
		"REDUCED_REDUNDANCY's own price, above STANDARD's")

	e.RecordedClass = string(config.StorageClassGlacier)
	assert.ErrorContains(t, e.Validate(), "recorded class")
}

// TestAccrualEntry_AMonthIsTheRecordedMonthUnderAContract: the equivalence
// with EstimateArchivalCost holds net of a contract (an EDP and an archive
// PPA on storage), for a 31-day month.
func TestAccrualEntry_AMonthIsTheRecordedMonthUnderAContract(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	cfg := testCostConfig()
	cfg.Pricing.Discounts = []config.Discount{
		{Name: "EDP", Percent: 10},
		{Name: "PPA archive", Percent: 25, StorageClasses: []config.StorageClass{config.StorageClassGlacier, config.StorageClassDeepArchive},
			Components: []string{config.PriceComponentStorage}},
	}
	m, err := NewManager(cfg, aws.Config{}, nil)
	require.NoError(t, err)
	contract := pricelist.NewContract(&cfg.Pricing)
	fee := pricingfallback.IntelligentTieringMonitoringFee

	for _, class := range pricingfallback.Classes() {
		for _, s := range []struct{ bytes, objects int64 }{{10 * gib, 20}, {50 << 20, 1000}} {
			t.Run(string(class), func(t *testing.T) {
				est, err := m.EstimateOperationCost(ctx, "upload", float64(s.bytes)/float64(gib), s.objects, class, "us-east-1")
				require.NoError(t, err)
				want := est.StorageCostListNet.Plus(est.MonitoringCostListNet)
				require.Greater(t, want.ListCost, want.NetCost, "net isn't list")

				st := contract.Rate(class, pricingfallback.ComponentStorage, "", pricingfallback.StoragePrice(class))
				std := contract.Rate(config.StorageClassStandard, pricingfallback.ComponentStorage, "", pricingfallback.StoragePrice(config.StorageClassStandard))
				mon := contract.Rate(class, pricingfallback.ComponentMonitoring, "", fee)
				e := testEntry("e", "p", class, s.bytes, s.objects, day(2027, 3, 1))
				e.Rate = AccrualRate{
					List: st.List, Net: st.Net, StandardList: std.List, StandardNet: std.Net,
					MonitoringList: mon.List, MonitoringNet: mon.Net,
				}
				assertAmount(t, want.ListCost, want.NetCost, e.Cost(day(2027, 3, 1), day(2027, 4, 1)).Storage, "March")
			})
		}
	}
}
