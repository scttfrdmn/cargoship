package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// carriedOf is the one carried entry in l.
func carriedOf(t *testing.T, l AccrualLedger) AccrualEntry {
	t.Helper()
	var c []AccrualEntry
	for _, e := range l.Entries {
		if e.Origin == AccrualCarried {
			c = append(c, e)
		}
	}
	require.Len(t, c, 1)
	return c[0]
}

// TestAdoptLegacy_ACarriedEntryAccruesNoMoreThanItsCeiling pins #2278, the
// carried-forward totals' half of #2266. The carried entry errs high on
// purpose (§2.4): STANDARD, the dearest class cargoship uploads to, on the
// records' raw bytes, from the first record's time, as one object a record.
// Every price of it was then scaled by k, the records' cost over what that
// books in its first month, with no ceiling, and every month booked k
// again. k is mostly requests the totals don't count objects for: carried
// records of many small objects cost many times STANDARD's first month on
// their bytes. Its monthly price is now no more than STANDARD's ceiling
// (maxRegionalPremium), as for an adopted record of no region, and the rest
// of the carried cost is booked once, in its first month.
//
// #1391's records, DEEP_ARCHIVE charged at the staging rate ($0.021 a
// GB-month), cost less than STANDARD's $0.023 on their bytes, so they make
// a k of 1: STANDARD already errs high for them, and the ceiling leaves it.
func TestAdoptLegacy_ACarriedEntryAccruesNoMoreThanItsCeiling(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	ceiling := maxRegionalPremium(config.StorageClassStandard)
	first, last := day(2026, 3, 1), day(2026, 4, 1)
	for _, tt := range []struct {
		name   string
		c      CarriedTotals
		capped bool // k is past the ceiling
	}{
		{"staging-priced DEEP_ARCHIVE", CarriedTotals{Records: 50, SizeBytes: 100 * gib, Cost: 100 * 0.021, First: first, Last: last}, false},
		// 200,000 objects' PUTs at Deep Archive's $0.05 a thousand ($10),
		// beside 100 GiB at the staging rate.
		{"staging-priced DEEP_ARCHIVE, in many objects", CarriedTotals{Records: 50, SizeBytes: 100 * gib, Cost: 100*0.021 + 10, First: first, Last: last}, true},
		// 1 GiB in 100,000 objects: $0.50 of PUTs at STANDARD's $0.005 a
		// thousand, beside $0.023 of storage, with a discount.
		{"STANDARD, in many small objects", CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.4, DiscountApplied: 0.123, First: first, Last: last}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Carried: map[string]CarriedTotals{"p": tt.c}}, p, adoptNow)
			require.NoError(t, got.Validate())
			e := carriedOf(t, got)
			require.Equal(t, carriedBytes(tt.c), e.RawBytes, "the entry carries all the totals, or the case tests less")
			require.Equal(t, first, e.Start, "from the first record's time")
			require.Equal(t, config.StorageClassStandard, e.Class)

			plain := e // STANDARD's table prices on the raw bytes
			p.price(&plain, even(1), adoptNow)
			recorded := tt.c.Cost + tt.c.DiscountApplied
			k := recorded / firstMonthList(plain)
			require.Equal(t, tt.capped, k > ceiling, "k = %.3f", k)

			later := e.Start.AddDate(0, 1, 0)
			month := func(e AccrualEntry) float64 { return e.Cost(later, later.AddDate(0, 1, 0)).Total().ListCost }
			assert.LessOrEqual(t, month(e), ceiling*month(plain)+1e-12, "a later month: no more than STANDARD's table rate × its ceiling, on the raw bytes")
			assert.InDelta(t, min(max(k, 1), ceiling)*month(plain), month(e), 1e-12, "a later month: k, as far as the ceiling")
			assert.InDelta(t, max(recorded, firstMonthList(plain)), firstMonthList(e), 1e-9, "its first month books the carried cost")
			year := e.Cost(e.Start, e.Start.AddDate(1, 0, 0)).Total().ListCost
			assert.Less(t, year, max(recorded, firstMonthList(plain))+12*ceiling*month(plain), "a year: the carried cost once, then the capped months")
		})
	}
}
