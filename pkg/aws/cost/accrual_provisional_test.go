package cost

import (
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// isProvisional reports whether e is a provisional adoption.
func isProvisional(e AccrualEntry) bool { return e.Provisional != nil }

// TestAdoptLegacy_RepricesAProvisionalAdoptionFromItsStart: a provisional
// adoption (the Price List didn't answer its save) is re-priced by the first
// save the Price List prices its region and class for, from the entry's
// Start, not from then: the ledger is then what it would have been had the
// first save had the Price List's answer, the stretch settled into the
// digest at the provisional prices included (the #1768 review, round 6). It
// is re-priced so whether its record is still in the legacy ledger or has
// left it (a release's trim): it keeps what its record cost. It is re-priced
// once, and while the Price List doesn't answer, or in a load, which asks it
// nothing, it is left as it is.
func TestAdoptLegacy_RepricesAProvisionalAdoptionFromItsStart(t *testing.T) {
	contract := pricelist.NewContract(nil)
	pricer := func(price float64, answer liveAnswer) accrualPricer {
		return accrualPricer{contract: contract, live: func(config.StorageClass, string) (float64, liveAnswer) { return price, answer }}
	}
	unanswered, answers, dearer := pricer(0, liveLater), pricer(0.0405, livePriced), pricer(0.05, livePriced)
	r := legacyRecord("r", "p", "STANDARD", 10*gib, adoptNow.AddDate(0, -4, -3).Add(5*time.Hour))
	r.Region, r.Cost, r.OriginalCost = "sa-east-1", 0.5, 0.5
	held := LedgerState{Records: []CostRecord{r}}
	settle := func(l AccrualLedger) AccrualLedger {
		t.Helper()
		out, err := l.Settle(SettlementBoundary(adoptNow), adoptNow)
		require.NoError(t, err)
		return out
	}
	adopt := func(l AccrualLedger, legacy LedgerState, p accrualPricer) AccrualLedger {
		t.Helper()
		out, skipped := adoptLegacy(l, legacy, p, adoptNow)
		require.Empty(t, skipped)
		return settle(out)
	}
	provisional := adopt(AccrualLedger{}, held, unanswered)
	require.Len(t, provisional.Entries, 1)
	first := provisional.Entries[0]
	require.True(t, isProvisional(first), "provisional, or the test tests nothing")
	require.True(t, first.AccrueFrom.After(first.Start), "some of it settled, or the test tests nothing")
	require.NotEmpty(t, provisional.Digests["p"].Days)

	for _, tt := range []struct {
		name   string
		legacy LedgerState
	}{
		{"its record held", held},
		{"its record trimmed since", LedgerState{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := adopt(provisional, tt.legacy, answers)
			want := adopt(adopt(AccrualLedger{}, held, answers), tt.legacy, answers)
			require.NotEqual(t, want.Digests["p"].Days, provisional.Digests["p"].Days, "settled at other prices, or the test tests nothing")
			require.Len(t, got.Entries, 1)
			e := got.Entries[0]
			assert.False(t, isProvisional(e), "no longer provisional")
			assert.Equal(t, RateLive, e.Rate.Source)
			assert.Equal(t, want.Entries[0], e, "the entry a save the Price List answered would have made")
			assertSameDays(t, want.Digests["p"], got.Digests["p"])
			for _, w := range [][2]time.Time{
				{r.Timestamp, adoptNow},
				{r.Timestamp, adoptNow.AddDate(1, 0, 0)},
				{SettlementBoundary(adoptNow), adoptNow},
			} {
				assert.InDelta(t, want.TotalCost(w[0], w[1]).Total().NetCost, got.TotalCost(w[0], w[1]).Total().NetCost, 1e-12, "%s to %s", w[0], w[1])
			}
			// Its first calendar span, from 02-07, which holds less than a
			// flat month of storage (#2455); settled, so Cost no longer
			// shows it.
			assert.InDelta(t, recordedList(r), e.firstSpan(), 1e-12, "its first month, the record's")

			again := adopt(got, tt.legacy, dearer)
			assert.Equal(t, got.Entries, again.Entries, "re-priced once: a later price leaves it")
			assertSameDays(t, got.Digests["p"], again.Digests["p"])
		})
	}

	t.Run("no answer, or a load, leaves it", func(t *testing.T) {
		for _, p := range []accrualPricer{unanswered, {contract: contract}} {
			got := adopt(provisional, held, p)
			assert.Equal(t, provisional.Entries, got.Entries)
			assertSameDays(t, provisional.Digests["p"], got.Digests["p"])
		}
	})
}

// assertSameDays checks that got's days are want's, to rounding.
func assertSameDays(t *testing.T, want, got AccrualDigest) {
	t.Helper()
	keys := slices.Sorted(maps.Keys(want.Days))
	assert.Equal(t, keys, slices.Sorted(maps.Keys(got.Days)), "the days")
	for _, k := range keys {
		w, g := want.Days[k].Total(), got.Days[k].Total()
		assert.InDelta(t, w.ListCost, g.ListCost, 1e-12, "%s list", k)
		assert.InDelta(t, w.NetCost, g.NetCost, 1e-12, "%s net", k)
	}
}

// TestAccrualEntry_ValidatesProvisional: only an adoption is provisional,
// and its record's cost is a cost.
func TestAccrualEntry_ValidatesProvisional(t *testing.T) {
	adopted := testEntry("a", "p", config.StorageClassStandard, gib, 1, day(2027, 1, 2))
	adopted.Origin = AccrualAdopted
	for _, tt := range []struct {
		name   string
		origin AccrualOrigin
		cost   float64
		ok     bool
	}{
		{"an adoption", AccrualAdopted, 0.5, true},
		{"an adoption of a record in another currency", AccrualAdopted, 0, true},
		{"an upload's own entry", AccrualFromRecord, 0.5, false},
		{"a carried entry", AccrualCarried, 0.5, false},
		{"a negative cost", AccrualAdopted, -1, false},
		{"not a number", AccrualAdopted, math.NaN(), false},
		{"infinite", AccrualAdopted, math.Inf(1), false},
	} {
		e := adopted
		e.Origin, e.Provisional = tt.origin, &AccrualProvisional{RecordedList: tt.cost}
		if tt.origin == AccrualCarried {
			e.ID = "carried"
		}
		assert.Equal(t, tt.ok, e.Validate() == nil, "%s: %v", tt.name, e.Validate())
	}
}
