package cost

import (
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// preCapCarried is the ledger a save at at made of project's carried totals
// c before #2279 capped a carried entry's monthly price (#2278): every price
// of the carried entry scaled by k, the totals' cost over what the entry
// books in its first month, with no ceiling and nothing booked once beyond
// its requests, as v0.53.0 and earlier priced it (scaledTo, which #2279
// removed). Settled at at, as that save settled it.
func preCapCarried(t *testing.T, p accrualPricer, project string, c CarriedTotals, at time.Time) AccrualLedger {
	t.Helper()
	l, skipped := adoptLegacy(AccrualLedger{}, LedgerState{Carried: map[string]CarriedTotals{project: c}}, p, at)
	require.Empty(t, skipped)
	for i := range l.Entries {
		if e := &l.Entries[i]; e.Origin == AccrualCarried {
			k := p.carriedFloor(c, at)
			s := even(k)
			if k > 1 {
				s.source = RateRegional
			}
			p.price(e, s, at)
			e.Repricings = nil
		}
	}
	l, err := l.Settle(SettlementBoundary(at), at)
	require.NoError(t, err)
	return l
}

// TestAdoptLegacy_RecapsACarriedEntryStoredBeforeTheCap pins #2280, #2278's
// leftover: a carried entry a release before #2279 stored keeps the ×k rate
// it was priced at, and nothing re-priced it (`budget reconcile` skips a
// carried entry, and `budget entry` refuses one), so carried records of
// many small objects accrued ×20 STANDARD's price every month, for good. A
// save now re-prices it once, from the save on, to STANDARD's ceiling
// (×1.94 the table's), as #2279 prices a new one. The store's past, its
// settled days and what accrued up to the save, is unchanged, and a second
// save changes nothing.
func TestAdoptLegacy_RecapsACarriedEntryStoredBeforeTheCap(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	ceiling := maxRegionalPremium(config.StorageClassStandard)
	first := day(2026, 3, 1)
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.4, DiscountApplied: 0.123, First: first, Last: day(2026, 4, 1)}
	legacy := LedgerState{Carried: map[string]CarriedTotals{"p": c}}
	stored := day(2026, 6, 10).Add(9 * time.Hour) // the v0.53.0 save
	now := day(2026, 11, 20).Add(15 * time.Hour)  // this build's first save

	was := preCapCarried(t, p, "p", c, stored)
	require.NoError(t, was.Validate())
	old := carriedOf(t, was)
	plain := old // STANDARD's table prices on the raw bytes
	p.price(&plain, even(1), stored)
	k := p.carriedFloor(c, stored)
	require.Greater(t, k, 2*ceiling, "k past the ceiling, or the test tests nothing")
	require.InDelta(t, k*plain.Rate.List, old.Rate.List, 1e-12, "priced ×k, as before #2279")
	require.NotEmpty(t, was.Digests["p"].Days, "some of it settled, or the test tests nothing")

	saveOf := func(l AccrualLedger, legacy LedgerState, at time.Time) AccrualLedger {
		t.Helper()
		out, skipped := adoptLegacy(l, legacy, p, at)
		require.Empty(t, skipped)
		out, err := out.Settle(SettlementBoundary(at), at)
		require.NoError(t, err)
		return out
	}
	save := func(l AccrualLedger, at time.Time) AccrualLedger { t.Helper(); return saveOf(l, legacy, at) }
	got := save(was, now)
	require.NoError(t, got.Validate())
	e := carriedOf(t, got)
	month := func(e AccrualEntry, from time.Time) float64 {
		return e.Cost(from, from.AddDate(0, 1, 0)).Total().ListCost
	}
	later := now.AddDate(0, 1, 0)
	assert.LessOrEqual(t, month(e, later), ceiling*month(plain, later)*(1+1e-9),
		"a month after the save: no more than STANDARD's table rate × its ceiling (×%.3g)", month(e, later)/month(plain, later))
	assert.InDelta(t, ceiling*month(plain, later), month(e, later), 1e-12, "at the ceiling")
	assert.InDelta(t, ceiling*month(plain, later), got.TotalCost(later, later.AddDate(0, 1, 0)).Total().ListCost, 1e-12,
		"the ledger's month, as the entry's")
	if assert.Len(t, e.Repricings, 1) {
		r := e.Repricings[0]
		assert.Equal(t, now, r.At, "from the save on")
		assert.Equal(t, RateRegional, r.Rate.Source)
	}

	// The past is unchanged: every day settled before the save, and what
	// accrued up to it, settled since or not.
	for d, want := range was.Digests["p"].Days {
		assert.Equal(t, want, got.Digests["p"].Days[d], "settled day %s", d)
	}
	midnight := day(2026, 11, 20)
	for _, w := range [][2]time.Time{
		{first, day(2026, 6, 10)}, {first, midnight}, {first, now},
		{SettlementBoundary(stored), SettlementBoundary(now)}, {SettlementBoundary(now), now}, {midnight, now},
	} {
		assert.InDelta(t, was.TotalCost(w[0], w[1]).Total().ListCost, got.TotalCost(w[0], w[1]).Total().ListCost, 1e-9,
			"%s to %s", w[0], w[1])
		assert.InDelta(t, was.TotalCost(w[0], w[1]).Total().NetCost, got.TotalCost(w[0], w[1]).Total().NetCost, 1e-9,
			"%s to %s, net", w[0], w[1])
	}
	assert.Equal(t, old.Rate, e.Rate, "its rate before the save is kept")
	assert.Equal(t, old.OneTime, e.OneTime)

	again := save(got, now.Add(36*time.Hour))
	assert.Equal(t, carriedOf(t, got).Repricings, carriedOf(t, again).Repricings, "re-priced once: a second save does nothing")

	fresh := save(AccrualLedger{}, now)
	assert.Empty(t, carriedOf(t, fresh).Repricings, "a carried entry #2279 priced is within the ceiling, and isn't re-priced")
	low := CarriedTotals{Records: 1, SizeBytes: gib, Cost: 0.03, First: first, Last: day(2026, 4, 1)}
	require.Less(t, p.carriedFloor(low, stored), ceiling)
	under := preCapCarried(t, p, "p", low, stored)
	lowLegacy := LedgerState{Carried: map[string]CarriedTotals{"p": low}}
	assert.Empty(t, carriedOf(t, saveOf(under, lowLegacy, now)).Repricings, "one an earlier release priced within the ceiling isn't re-priced")
}

// TestManager_RecapsAStoredCarriedEntryOnce pins #2280 through a save: the
// first save by this build re-prices a carried entry stored at ×k, says so
// once on the Manager's log (stderr, for the CLI), naming the project and
// both rates, and writes the document in format 2, which a release before
// it refuses as newer instead of as corrupt. A later save neither re-prices
// it again nor says it again.
func TestManager_RecapsAStoredCarriedEntryOnce(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	store, sibling := localTestStore(t)
	now := time.Now().UTC()
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.523, First: now.AddDate(-1, 0, 0), Last: now.AddDate(0, -10, 0)}
	writeLegacyStore(t, store, LedgerState{Carried: map[string]CarriedTotals{"carried-project": c}})
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	was := preCapCarried(t, p, "carried-project", c, now.AddDate(0, -6, 0))
	require.NoError(t, store.accrualStore().saveAccrual(was, ""))
	old := carriedOf(t, was)
	rate := func(usd float64) string { return "$" + strconv.FormatFloat(usd, 'g', 4, 64) }

	var log bytes.Buffer
	m := testManager(t, store, &log)
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up1", twoClassUsage[:1], "us-east-1", "up1", "q", nil))
	e := carriedOf(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})
	require.Len(t, e.Repricings, 1, "re-priced by the save")
	capped := e.Repricings[0].Rate
	assert.Less(t, capped.List, old.Rate.List)
	assert.Equal(t, 1, strings.Count(log.String(), "carried-project"), "one note:\n%s", log.String())
	for _, s := range []string{"carried-forward", rate(old.Rate.List), rate(capped.List)} {
		assert.Contains(t, log.String(), s)
	}
	data, err := os.ReadFile(sibling)
	require.NoError(t, err)
	assert.Equal(t, 2, formatOf(t, data), "format 2, which a release before it refuses as newer")

	log.Reset()
	m = testManager(t, store, &log)
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up2", twoClassUsage[:1], "us-east-1", "up2", "q", nil))
	again := carriedOf(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})
	assert.Equal(t, e.Repricings, again.Repricings, "re-priced once")
	assert.NotContains(t, log.String(), "carried-project", "said once")
}

// TestAccrualEntry_ValidatesACarriedEntrysCeiling: a carried entry's only
// re-pricing is to its ceiling (#2280), at the regional bound or a price
// override; one from the AWS Price List or the table, as no save writes, is
// refused. A document that holds one is format 2.
func TestAccrualEntry_ValidatesACarriedEntrysCeiling(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.523, First: day(2026, 3, 1), Last: day(2026, 4, 1)}
	now := day(2026, 11, 20)
	e := carriedOf(t, preCapCarried(t, p, "p", c, day(2026, 6, 10)))
	assert.Equal(t, 1, e.format())
	r, ok := p.carriedRecap(&e, now)
	require.True(t, ok)
	capped := e
	capped.Repricings = []AccrualRepricing{r}
	require.NoError(t, capped.Validate())
	assert.Equal(t, 2, capped.format())
	custom := capped
	custom.Repricings = []AccrualRepricing{r}
	custom.Repricings[0].Rate.Source = RateCustom
	assert.NoError(t, custom.Validate(), "an override's price")
	for _, source := range []string{RateLive, RateTable, RateHighest, ""} {
		x := capped
		x.Repricings = []AccrualRepricing{r}
		x.Repricings[0].Rate.Source = source
		err := x.Validate()
		if assert.Error(t, err, source) {
			assert.Contains(t, err.Error(), "carried entry", source)
		}
	}
	_, ok = p.carriedRecap(&capped, now.AddDate(0, 1, 0))
	assert.False(t, ok, "once")
	closed := closedBy(e, AccrualClose{ID: "gone", At: now.Add(-time.Hour), Whole: true, Reason: CloseDelete})
	_, ok = p.carriedRecap(&closed, now)
	assert.False(t, ok, "one closed by then accrues nothing more")
	_, ok = p.carriedRecap(&e, e.Start)
	assert.False(t, ok, "a re-pricing is after the entry's start")
}
