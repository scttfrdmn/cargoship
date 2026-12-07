package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// saEast1 is sa-east-1's storage prices on the Price List (2026-12-07,
// UTC), as a save's lookup answers them.
func saEast1(answer liveAnswer) accrualPricer {
	prices := map[config.StorageClass]float64{
		config.StorageClassStandard: 0.0405,
		config.StorageClassGlacier:  0.00765,
	}
	return accrualPricer{contract: pricelist.NewContract(nil), live: func(class config.StorageClass, _ string) (float64, liveAnswer) {
		if answer != livePriced {
			return 0, answer
		}
		return prices[class], livePriced
	}}
}

// closeAt is a close of the entry of 10 GiB the tests below make, at at: a
// whole delete, or a prune of 4 GiB of it, of 64 of 160 objects.
func closeAt(whole bool, at time.Time) AccrualClose {
	if whole {
		return AccrualClose{ID: "delete", At: at, Whole: true, Reason: CloseDelete, By: "other"}
	}
	return AccrualClose{ID: "prune", At: at, StoredBytes: 4 * gib, RemainingBytes: 6 * gib, Objects: 64, RemainingObjects: 96, Reason: ClosePrune, By: "other"}
}

// TestAdoptLegacy_RepricesExactlyAroundCloses: a provisional adoption
// re-priced once the Price List answers is the ledger a save the Price List
// answered from the first would have made, whatever closes it has and
// however they were settled (the #1768 review, round 8: the re-price
// replayed every close at its own time, as if nothing had been settled. A
// close dated before a settlement and merged after it, a late close, took
// effect at the settlement's boundary, or not at all yet, so the re-price
// took off a charge on the close's day the digest never held, and kept the
// one at the boundary: a whole delete of 10 GiB of sa-east-1 GLACIER cost
// +62% more than it should).
//
// Each case is a record of 10 GiB, adopted, settled through 1 September,
// closed on 25 August, saved again, re-priced by a save the Price List
// answers, and settled twice more, against the same steps priced from the
// Price List throughout.
func TestAdoptLegacy_RepricesExactlyAroundCloses(t *testing.T) {
	recorded := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)
	closed := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name  string
		class config.StorageClass
		whole bool
		late  bool // closed after the first settlement, not before
		fold  bool // and settled before the re-price
	}{
		{"GLACIER, a late whole delete, unsettled", config.StorageClassGlacier, true, true, false},
		{"GLACIER, a late prune, unsettled", config.StorageClassGlacier, false, true, false},
		{"GLACIER, a late prune, settled before the re-price", config.StorageClassGlacier, false, true, true},
		{"STANDARD, a late prune, settled before the re-price", config.StorageClassStandard, false, true, true},
		{"GLACIER, a prune in time", config.StorageClassGlacier, false, false, false},
		{"GLACIER, no close", config.StorageClassGlacier, false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := legacyRecord("r", "p", string(tt.class), 10*gib, recorded)
			r.Region, r.Cost, r.OriginalCost = "sa-east-1", 0.5, 0.5
			held := LedgerState{Records: []CostRecord{r}}
			settle := func(l AccrualLedger, now time.Time) AccrualLedger {
				t.Helper()
				out, err := l.Settle(SettlementBoundary(now), now)
				require.NoError(t, err)
				return out
			}
			adopt := func(l AccrualLedger, p accrualPricer) AccrualLedger {
				t.Helper()
				out, skipped := adoptLegacy(l, held, p, adoptNow)
				require.Empty(t, skipped)
				return out
			}
			addClose := func(l AccrualLedger) AccrualLedger {
				t.Helper()
				if tt.name == "GLACIER, no close" {
					return l
				}
				require.Len(t, l.Entries, 1)
				l = l.clone()
				l.Entries[0].Closes = append(l.Entries[0].Closes, closeAt(tt.whole, closed))
				require.NoError(t, l.Validate())
				return l
			}
			steps := func(first accrualPricer) AccrualLedger {
				t.Helper()
				l := adopt(AccrualLedger{}, first)
				if !tt.late {
					l = addClose(l)
				}
				l = settle(l, day(2026, 10, 2)) // through 1 September
				if tt.late {
					l = addClose(l)
				}
				again := day(2026, 10, 20) // the same boundary
				if tt.fold {
					again = day(2026, 11, 2) // through 1 October
				}
				l = settle(adopt(l, first), again)
				l = settle(adopt(l, saEast1(livePriced)), day(2026, 12, 2))
				return settle(l, day(2027, 3, 2))
			}
			want := steps(saEast1(livePriced))
			provisional := steps(saEast1(liveLater))
			require.Len(t, provisional.Entries, len(want.Entries))
			if len(want.Entries) == 1 {
				e := provisional.Entries[0]
				assert.False(t, isProvisional(e), "re-priced")
				assert.Equal(t, want.Entries[0], e, "the entry a save the Price List answered would have made")
			}
			assertSameDays(t, want.Digests["p"], provisional.Digests["p"])
			for _, w := range [][2]time.Time{
				{day(2026, 8, 1), day(2026, 9, 1)},
				{day(2026, 9, 1), day(2026, 10, 1)},
				{day(2026, 8, 1), day(2027, 8, 1)},
			} {
				got, exact := provisional.TotalCost(w[0], w[1]).Total(), want.TotalCost(w[0], w[1]).Total()
				assert.InDelta(t, exact.NetCost, got.NetCost, 1e-12, "%s to %s: %+.6f on %.6f", w[0].Format(time.DateOnly), w[1].Format(time.DateOnly),
					got.NetCost-exact.NetCost, exact.NetCost)
			}
		})
	}
}

// TestAdoptLegacy_RepricesExactlyAfterTwoSettlements: a provisional
// adoption with a prune settled by each of two settlements, both inside
// GLACIER's minimum, re-priced once the Price List answers, is the ledger a
// save the Price List answered from the first would have made. The second
// settlement accrued the entry from the first's boundary with the first
// prune settled, so its replay holds that prune settled; held unsettled, it
// books the first prune's early deletion again on the boundary's day (the
// #1768 review, round 9: M4, September +0.005849 in the reviewer's seed 51).
func TestAdoptLegacy_RepricesExactlyAfterTwoSettlements(t *testing.T) {
	r := legacyRecord("r", "p", "GLACIER", 10*gib, time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC))
	r.Region, r.Cost, r.OriginalCost = "sa-east-1", 0.5, 0.5
	held := LedgerState{Records: []CostRecord{r}}
	first := closeAt(false, time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC))
	second := AccrualClose{ID: "prune 2", At: time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC), StoredBytes: 2 * gib, RemainingBytes: 4 * gib,
		Objects: 32, RemainingObjects: 64, Reason: ClosePrune, By: "other"}
	settle := func(l AccrualLedger, now time.Time) AccrualLedger {
		t.Helper()
		out, err := l.Settle(SettlementBoundary(now), now)
		require.NoError(t, err)
		return out
	}
	adopt := func(l AccrualLedger, p accrualPricer) AccrualLedger {
		t.Helper()
		out, skipped := adoptLegacy(l, held, p, adoptNow)
		require.Empty(t, skipped)
		return out
	}
	addClose := func(l AccrualLedger, c AccrualClose) AccrualLedger {
		t.Helper()
		require.Len(t, l.Entries, 1)
		l = l.clone()
		l.Entries[0].Closes = append(l.Entries[0].Closes, c)
		require.NoError(t, l.Validate())
		return l
	}
	steps := func(p accrualPricer) AccrualLedger {
		t.Helper()
		l := settle(addClose(adopt(AccrualLedger{}, p), first), day(2026, 10, 2)) // through 1 September
		l = settle(addClose(adopt(l, p), second), day(2026, 11, 2))               // through 1 October
		require.Len(t, l.Entries, 1)
		for _, c := range l.Entries[0].Closes {
			require.True(t, c.Settled, "%s settled, or the test tests less", c.ID)
		}
		require.True(t, l.Entries[0].Closes[0].SettledFrom.Before(l.Entries[0].Closes[1].SettledFrom), "settled by two settlements")
		l = settle(adopt(l, saEast1(livePriced)), day(2026, 12, 2))
		return settle(l, day(2027, 3, 2))
	}
	want, got := steps(saEast1(livePriced)), steps(saEast1(liveLater))
	require.Len(t, got.Entries, 1)
	assert.False(t, isProvisional(got.Entries[0]), "re-priced")
	assert.Equal(t, want.Entries[0], got.Entries[0])
	assertSameDays(t, want.Digests["p"], got.Digests["p"])
	for _, w := range [][2]time.Time{
		{day(2026, 8, 1), day(2026, 9, 1)},
		{day(2026, 9, 1), day(2026, 10, 1)},
		{day(2026, 8, 1), day(2027, 8, 1)},
	} {
		g, exact := got.TotalCost(w[0], w[1]).Total(), want.TotalCost(w[0], w[1]).Total()
		assert.InDelta(t, exact.NetCost, g.NetCost, 1e-12, "%s to %s: %+.6f on %.6f", w[0].Format(time.DateOnly), w[1].Format(time.DateOnly),
			g.NetCost-exact.NetCost, exact.NetCost)
	}
}

// TestAdoptLegacy_ADroppedProvisionalAdoptionKeepsItsPrices: a provisional
// adoption fully closed and settled before the Price List answers is
// dropped from the ledger, its accrual all in its digest, and so isn't
// re-priced: the digest keeps its provisional prices (limit 14).
func TestAdoptLegacy_ADroppedProvisionalAdoptionKeepsItsPrices(t *testing.T) {
	r := legacyRecord("r", "p", "GLACIER", 10*gib, time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC))
	r.Region, r.Cost, r.OriginalCost = "sa-east-1", 0.5, 0.5
	held := LedgerState{Records: []CostRecord{r}}
	steps := func(first accrualPricer) AccrualLedger {
		t.Helper()
		l, _ := adoptLegacy(AccrualLedger{}, held, first, adoptNow)
		l.Entries[0].Closes = []AccrualClose{closeAt(true, time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC))}
		l, err := l.Settle(SettlementBoundary(day(2026, 10, 2)), day(2026, 10, 2))
		require.NoError(t, err)
		require.Empty(t, l.Entries, "dropped, or the test tests nothing")
		l, _ = adoptLegacy(l, held, saEast1(livePriced), adoptNow)
		return l
	}
	want, got := steps(saEast1(livePriced)), steps(saEast1(liveLater))
	assert.Empty(t, got.Entries, "not adopted again")
	assert.NotEqual(t, want.TotalCost(day(2026, 8, 1), day(2026, 9, 1)), got.TotalCost(day(2026, 8, 1), day(2026, 9, 1)),
		"its provisional prices kept")
}

// TestApplyOwnEntries_ATakeoverReprices: a record's own entry that takes
// over a settled adoption of it (another writer adopted the record before
// the entry's save) replaces the adoption's prices from the entry's Start:
// the stretch settled at the adoption's prices is re-priced in the digest,
// as a re-price does (the #1768 review, round 8: the digest kept the
// adoption's, provisional or not, 10 GiB of sa-east-1 STANDARD a year
// +0.0484 off).
func TestApplyOwnEntries_ATakeoverReprices(t *testing.T) {
	recorded := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)
	r := legacyRecord("r", "p", "STANDARD", 10*gib, recorded)
	r.Region, r.Cost, r.OriginalCost = "sa-east-1", 0.5, 0.5
	held := LedgerState{Records: []CostRecord{r}}
	own := NewAccrualEntry(r, 160, AccrualRate{List: 0.0405, Net: 0.0405, Source: RateLive, PricedAt: recorded}, pricelist.NewAmount(0.0008, 0.0008), AccrualFromRecord)
	own.StoredBytes = 10*gib - 1<<20
	settle := func(l AccrualLedger, now time.Time) AccrualLedger {
		t.Helper()
		out, err := l.Settle(SettlementBoundary(now), now)
		require.NoError(t, err)
		return out
	}
	for _, tt := range []struct {
		name string
		p    accrualPricer
	}{
		{"a provisional adoption", saEast1(liveLater)},
		{"a live adoption", saEast1(livePriced)},
		{"an adoption by the table's rules", accrualPricer{contract: pricelist.NewContract(nil)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			adopted, _ := adoptLegacy(AccrualLedger{}, held, tt.p, adoptNow)
			adopted = adopted.clone()
			adopted.Entries[0].Closes = []AccrualClose{closeAt(false, day(2026, 9, 20))}
			adopted = settle(settle(adopted, day(2026, 10, 2)), day(2026, 11, 2)) // through 1 October
			require.True(t, adopted.Entries[0].Closes[0].Settled, "its close settled, or the test tests less")
			got, err := applyOwnEntries(adopted, []AccrualEntry{own}, held)
			require.NoError(t, err)
			require.Len(t, got.Entries, 1)
			assert.Equal(t, AccrualFromRecord, got.Entries[0].Origin, "the record's own entry takes over")

			// The record's own entry saved from the first, closed and settled
			// the same.
			want := own
			want.Closes = []AccrualClose{closeAt(false, day(2026, 9, 20))}
			wantLedger := settle(settle(AccrualLedger{Entries: []AccrualEntry{want}}, day(2026, 10, 2)), day(2026, 11, 2))
			assert.Equal(t, wantLedger.Entries[0], got.Entries[0])
			for _, now := range []time.Time{day(2026, 11, 2), day(2027, 3, 2)} {
				got, wantLedger := settle(got, now), settle(wantLedger, now)
				assertSameDays(t, wantLedger.Digests["p"], got.Digests["p"])
				for _, w := range [][2]time.Time{
					{day(2026, 8, 1), day(2026, 9, 1)},
					{day(2026, 9, 1), day(2026, 10, 1)},
					{day(2026, 8, 1), day(2027, 8, 1)},
				} {
					g, exact := got.TotalCost(w[0], w[1]).Total(), wantLedger.TotalCost(w[0], w[1]).Total()
					assert.InDelta(t, exact.NetCost, g.NetCost, 1e-12, "%s to %s: %+.6f on %.6f", w[0].Format(time.DateOnly), w[1].Format(time.DateOnly),
						g.NetCost-exact.NetCost, exact.NetCost)
				}
			}
		})
	}
}

// TestApplyOwnEntries_ATakeoverRepricesWhatTheUploadMeasured: a record's
// own entry priced as its adoption, but for what the upload measured and
// an adoption can't know (its minimum, its stored size), re-prices the
// stretch settled at the adoption's in the digest too (the #1768 review,
// round 9: T5, T8 and T9, pricedAs and pricedAlike without the minimum or
// the size).
func TestApplyOwnEntries_ATakeoverRepricesWhatTheUploadMeasured(t *testing.T) {
	r := legacyRecord("r", "p", "GLACIER", 10*gib, time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC))
	r.Region, r.Cost, r.OriginalCost = "sa-east-1", 0.5, 0.5
	held := LedgerState{Records: []CostRecord{r}}
	settle := func(l AccrualLedger, now time.Time) AccrualLedger {
		t.Helper()
		out, err := l.Settle(SettlementBoundary(now), now)
		require.NoError(t, err)
		return out
	}
	prune := closeAt(false, day(2026, 9, 20))
	for _, tt := range []struct {
		name    string
		measure func(*AccrualEntry)
	}{
		{"its minimum", func(e *AccrualEntry) { e.MinDays = 180 }},
		{"its stored size", func(e *AccrualEntry) { e.StoredBytes = 9 * gib }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			adopted, _ := adoptLegacy(AccrualLedger{}, held, saEast1(livePriced), adoptNow)
			require.Len(t, adopted.Entries, 1)
			own := adopted.Entries[0]
			own.Origin = AccrualFromRecord
			tt.measure(&own)
			require.False(t, pricedAlike(adopted.Entries[0], own), "priced otherwise, or the test tests nothing")
			adopted = adopted.clone()
			adopted.Entries[0].Closes = []AccrualClose{prune}
			adopted = settle(adopted, day(2026, 11, 2)) // through 1 October
			got, err := applyOwnEntries(adopted, []AccrualEntry{own}, held)
			require.NoError(t, err)
			require.Len(t, got.Entries, 1)

			want := own
			want.Closes = []AccrualClose{prune}
			wantLedger := settle(AccrualLedger{Entries: []AccrualEntry{want}}, day(2026, 11, 2))
			assert.Equal(t, wantLedger.Entries[0], got.Entries[0])
			for _, now := range []time.Time{day(2026, 11, 2), day(2027, 3, 2)} {
				got, wantLedger := settle(got, now), settle(wantLedger, now)
				assertSameDays(t, wantLedger.Digests["p"], got.Digests["p"])
				for _, w := range [][2]time.Time{
					{day(2026, 8, 1), day(2026, 9, 1)},
					{day(2026, 9, 1), day(2026, 10, 1)},
					{day(2026, 8, 1), day(2027, 8, 1)},
				} {
					g, exact := got.TotalCost(w[0], w[1]).Total(), wantLedger.TotalCost(w[0], w[1]).Total()
					assert.InDelta(t, exact.NetCost, g.NetCost, 1e-12, "%s to %s: %+.6f on %.6f", w[0].Format(time.DateOnly), w[1].Format(time.DateOnly),
						g.NetCost-exact.NetCost, exact.NetCost)
				}
			}
		})
	}
}

// TestApplyOwnEntries_ADroppedAdoptionKeepsItsPrices: a record's own entry
// whose adoption was deleted in full and settled before the entry's save
// doesn't take it over: the digest holds the adoption's accrual, at its
// prices, and the entry is left out (limit 14).
func TestApplyOwnEntries_ADroppedAdoptionKeepsItsPrices(t *testing.T) {
	r := legacyRecord("r", "p", "GLACIER", 10*gib, time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC))
	r.Region, r.Cost, r.OriginalCost = "sa-east-1", 0.5, 0.5
	held := LedgerState{Records: []CostRecord{r}}
	for _, tt := range []struct {
		name string
		p    accrualPricer
	}{
		{"a provisional adoption", saEast1(liveLater)},
		{"an adoption by the table's rules", accrualPricer{contract: pricelist.NewContract(nil)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			adopted, _ := adoptLegacy(AccrualLedger{}, held, tt.p, adoptNow)
			require.Len(t, adopted.Entries, 1)
			own := adopted.Entries[0]
			own.Origin, own.Provisional = AccrualFromRecord, nil
			own.Rate = AccrualRate{List: 0.00765, Net: 0.00765, Source: RateLive, PricedAt: r.Timestamp}
			require.False(t, pricedAlike(adopted.Entries[0], own), "priced otherwise, or the test tests nothing")
			adopted = adopted.clone()
			adopted.Entries[0].Closes = []AccrualClose{closeAt(true, time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC))}
			adopted, err := adopted.Settle(SettlementBoundary(day(2026, 10, 2)), day(2026, 10, 2))
			require.NoError(t, err)
			require.Empty(t, adopted.Entries, "dropped, or the test tests nothing")
			got, err := applyOwnEntries(adopted, []AccrualEntry{own}, held)
			require.NoError(t, err)
			assert.Empty(t, got.Entries, "the entry is left out")
			assert.Equal(t, adopted.Digests["p"], got.Digests["p"], "the digest keeps the adoption's prices")
		})
	}
}

// TestPricedAlike: two copies of an entry accrue alike when their rates,
// one-time cost, stored size, object count and minimum are the same,
// whatever their closes and settlement; pricedAs gives e those of o, and
// keeps e's closes and settlement (the #1768 review, round 9: T5, T8, T9).
func TestPricedAlike(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassDeepArchive, 10*gib, 100, day(2027, 1, 1))
	e.StoredBytes, e.MinDays = 9*gib, 180
	e.Rate = AccrualRate{List: 1, Net: 2, StandardList: 3, StandardNet: 4, MonitoringList: 5, MonitoringNet: 6, Source: RateLive, PricedAt: day(2027, 1, 1)}
	e.OneTime = pricelist.NewAmount(0.01, 0.02)
	assert.True(t, pricedAlike(e, e))
	for _, tt := range []struct {
		name  string
		alike bool
		other func(*AccrualEntry)
	}{
		{"its list rate", false, func(o *AccrualEntry) { o.Rate.List++ }},
		{"its net rate", false, func(o *AccrualEntry) { o.Rate.Net++ }},
		{"the overhead's list rate", false, func(o *AccrualEntry) { o.Rate.StandardList++ }},
		{"the overhead's net rate", false, func(o *AccrualEntry) { o.Rate.StandardNet++ }},
		{"the monitoring fee's list", false, func(o *AccrualEntry) { o.Rate.MonitoringList++ }},
		{"the monitoring fee's net", false, func(o *AccrualEntry) { o.Rate.MonitoringNet++ }},
		{"its one-time cost", false, func(o *AccrualEntry) { o.OneTime = pricelist.NewAmount(0.01, 0.03) }},
		{"its stored size", false, func(o *AccrualEntry) { o.StoredBytes-- }},
		{"its object count", false, func(o *AccrualEntry) { o.Objects-- }},
		{"its minimum", false, func(o *AccrualEntry) { o.MinDays-- }},
		{"its rate's source and time", true, func(o *AccrualEntry) { o.Rate.Source, o.Rate.PricedAt = RateTable, day(2027, 2, 1) }},
		{"its closes and settlement", true, func(o *AccrualEntry) {
			o.AccrueFrom = day(2027, 2, 1)
			o.Closes = []AccrualClose{{ID: "c", At: day(2027, 1, 20), Whole: true, Reason: CloseDelete, Settled: true, SettledFrom: day(2027, 1, 1)}}
		}},
	} {
		o := e
		tt.other(&o)
		assert.Equal(t, tt.alike, pricedAlike(e, o), tt.name)
		assert.Equal(t, tt.alike, pricedAlike(o, e), tt.name)
		as := e.pricedAs(o)
		assert.True(t, pricedAlike(as, o), "%s: pricedAs takes it", tt.name)
		assert.Equal(t, e.Closes, as.Closes, "%s: e's closes", tt.name)
		assert.Equal(t, e.AccrueFrom, as.AccrueFrom, "%s: e's settlement", tt.name)
	}
}
