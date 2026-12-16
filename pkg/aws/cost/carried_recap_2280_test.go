package cost

import (
	"bytes"
	"context"
	"io"
	"maps"
	"math"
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
// its requests, as v0.52.0 to v0.52.2 priced it (scaledTo, which #2279
// removed in v0.53.0). Settled at at, as that save settled it.
func preCapCarried(t *testing.T, p accrualPricer, project string, c CarriedTotals, at time.Time) AccrualLedger {
	t.Helper()
	return preCapLedger(t, p, LedgerState{Carried: map[string]CarriedTotals{project: c}}, at)
}

// preCapLedger is the ledger a v0.52.x save at at made of legacy, its
// carried entries priced as preCapCarried says.
func preCapLedger(t *testing.T, p accrualPricer, legacy LedgerState, at time.Time) AccrualLedger {
	t.Helper()
	l, skipped := adoptLegacy(AccrualLedger{}, legacy, p, at)
	require.Empty(t, skipped)
	for i := range l.Entries {
		if e := &l.Entries[i]; e.Origin == AccrualCarried {
			k := p.carriedFloor(legacy.Carried[e.Project], at)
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
	stored := day(2026, 6, 10).Add(9 * time.Hour) // the v0.52.x save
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
	assert.Empty(t, carriedOf(t, saveOf(under, lowLegacy, now)).Repricings, "one v0.52.x priced within the ceiling isn't re-priced")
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
	assert.Equal(t, 1, strings.Count(log.String(), "what it accrued before is unchanged"), "one note:\n%s", log.String())
	for _, s := range []string{`\"carried-project\"`, "carried-forward", rate(old.Rate.List), rate(capped.List)} {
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

// TestAccrualEntry_RefusesACarriedEntrysSecondOrDearerRepricing (the #2427
// review, N2): a carried entry has at most one re-pricing, which caps it,
// so a document that gives it a second one, or one at a price above its
// rate's, list or net, is refused as corrupt: no save writes either.
func TestAccrualEntry_RefusesACarriedEntrysSecondOrDearerRepricing(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 30}}})}
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.523, First: day(2026, 3, 1), Last: day(2026, 4, 1)}
	now := day(2026, 11, 20)
	e := carriedOf(t, preCapCarried(t, p, "p", c, day(2026, 6, 10)))
	r, ok := p.carriedRecap(&e, now)
	require.True(t, ok)
	with := func(rs ...AccrualRepricing) AccrualEntry {
		x := e
		x.Repricings = rs
		return x
	}
	one := with(r)
	require.NoError(t, one.Validate())
	second := r
	second.ID, second.At = "second", now.AddDate(0, 1, 0)
	second.Rate.List, second.Rate.Net = r.Rate.List/2, r.Rate.Net/2
	dearer := func(f func(*AccrualRate)) AccrualRepricing {
		x := r
		f(&x.Rate)
		return x
	}
	for name, tc := range map[string]struct {
		entry AccrualEntry
		want  string
	}{
		"a second, cheaper still": {with(r, second), "at most one re-pricing"},
		"list above the entry's":  {with(dearer(func(x *AccrualRate) { x.List = e.Rate.List * 1.01 })), "list storage price"},
		"net above the entry's":   {with(dearer(func(x *AccrualRate) { x.Net = e.Rate.Net * 1.01 })), "net storage price"},
	} {
		t.Run(name, func(t *testing.T) {
			x := tc.entry
			err := x.Validate()
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), "carried entry")
				assert.Contains(t, err.Error(), tc.want)
			}
		})
	}
}

// TestCarriedRecap_KeepsTheContractItWasPricedUnder (the #2427 review, I1):
// the re-pricing to the ceiling is the stored rate at the ceiling's list
// price, its net price scaled as its list price is, so the contract it was
// priced under is kept whatever the saving host's is (P11), and its net
// price never rises: a host with no discount, or a lesser one, raised it to
// list, and a host with no override priced an override's away. An
// override's net price, which v0.52.x didn't scale, is kept, and named so.
func TestCarriedRecap_KeepsTheContractItWasPricedUnder(t *testing.T) {
	stored, now := day(2026, 6, 10).Add(9*time.Hour), day(2026, 11, 20).Add(15*time.Hour)
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.4, First: day(2026, 3, 1), Last: day(2026, 4, 1)}
	override := 0.004
	none := pricelist.NewContract(nil)
	edp := pricelist.NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 30}}})
	custom := pricelist.NewContract(&config.PricingConfig{PriceOverrides: map[config.StorageClass]config.PriceOverride{
		config.StorageClassStandard: {StoragePerGBMonth: &override},
	}})
	for _, tc := range []struct {
		name      string
		was, host *pricelist.Contract
		source    string
		net       func(list float64) float64 // the capped net price, of its list price
	}{
		{"a 30% discount, saved by a host with none", edp, none, RateRegional, func(list float64) float64 { return 0.7 * list }},
		{"none, saved by a host with a 30% discount", none, edp, RateRegional, func(list float64) float64 { return list }},
		{"a $0.004 override, saved by a host with none", custom, none, RateCustom, func(float64) float64 { return override }},
		{"none, saved by a host with a $0.004 override", none, custom, RateRegional, func(list float64) float64 { return list }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := LedgerState{Carried: map[string]CarriedTotals{"p": c}}
			was := preCapLedger(t, accrualPricer{contract: tc.was}, legacy, stored)
			old := carriedOf(t, was)
			got, skipped := adoptLegacy(was, legacy, accrualPricer{contract: tc.host}, now)
			require.Empty(t, skipped)
			require.NoError(t, got.Validate())
			e := carriedOf(t, got)
			require.Len(t, e.Repricings, 1, "re-priced")
			r := e.Repricings[0].Rate
			ceiling, _ := accrualPricer{contract: tc.was}.rate(config.StorageClassStandard, "", now, regional(&e, nil, math.Inf(1)))
			assert.InDelta(t, ceiling.List, r.List, 1e-15, "at the ceiling's list price")
			assert.InDelta(t, tc.net(r.List), r.Net, 1e-15, "net, under the contract it was priced under")
			assert.LessOrEqual(t, r.Net, old.Rate.Net, "the net price never rises")
			assert.Equal(t, tc.source, r.Source)
			assert.Equal(t, old.Rate.Discounts, r.Discounts)
			later := now.AddDate(0, 1, 0)
			month := func(l AccrualLedger) pricelist.Amount { return l.TotalCost(later, later.AddDate(0, 1, 0)).Total() }
			assert.LessOrEqual(t, month(got).NetCost, month(was).NetCost*(1+1e-12), "a month's net cost never rises")
			assert.LessOrEqual(t, month(got).ListCost, month(was).ListCost, "nor its list cost")
		})
	}
}

// TestCarriedRecap_LeavesAnEntryTheCapPriced (the #2427 review, N1): the
// trigger is v0.52.x's shape, one k for storage and requests alike, not the
// storage price alone, so a ceiling lowered since (regionalPremiums) leaves
// a carried entry v0.53.0 or later priced past the old ceiling as it is:
// its storage is at that ceiling and the rest of its cost was booked once
// (floor), so its one-time cost is more than its storage's k times the
// table's requests. A v0.52.x entry is re-priced to the lowered ceiling.
func TestCarriedRecap_LeavesAnEntryTheCapPriced(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.4, First: day(2026, 3, 1), Last: day(2026, 4, 1)}
	legacy := LedgerState{Carried: map[string]CarriedTotals{"p": c}}
	stored, now := day(2026, 6, 10).Add(9*time.Hour), day(2026, 11, 20).Add(15*time.Hour)
	capped, skipped := adoptLegacy(AccrualLedger{}, legacy, p, stored) // v0.53.0's save
	require.Empty(t, skipped)
	uncapped := preCapLedger(t, p, legacy, stored)
	was := maxRegionalPremium(config.StorageClassStandard)
	require.Greater(t, p.carriedFloor(c, stored), was, "k past the ceiling, or the test tests nothing")
	lowered := maps.Clone(regionalPremiums)
	lowered[config.StorageClassStandard] = 1.90
	t.Cleanup(func(old map[config.StorageClass]float64) func() {
		return func() { regionalPremiums = old }
	}(regionalPremiums))
	regionalPremiums = lowered

	ceiling, _ := p.rate(config.StorageClassStandard, "", now, regional(&AccrualEntry{Class: config.StorageClassStandard}, nil, math.Inf(1)))
	require.Greater(t, carriedOf(t, capped).Rate.List, ceiling.List*(1+1e-9), "above the lowered ceiling, or the test tests nothing")
	got, skipped := adoptLegacy(capped, legacy, p, now)
	require.Empty(t, skipped)
	assert.Empty(t, carriedOf(t, got).Repricings, "one v0.53.0 priced isn't re-priced")
	got, skipped = adoptLegacy(uncapped, legacy, p, now)
	require.Empty(t, skipped)
	if e := carriedOf(t, got); assert.Len(t, e.Repricings, 1, "one v0.52.x priced is") {
		assert.InDelta(t, ceiling.List, e.Repricings[0].Rate.List, 1e-15, "to the lowered ceiling")
	}
}

// TestManager_NotesARecapItsSaveWrote (the #2427 review, I2 and I4): a
// save, or a planned one (here a change by hand), that re-prices a carried
// entry to its ceiling notes it once, when it has written it, on a local
// store and on S3. On S3 a save writes meta.json and then each shard in
// turn, and a conflict on a later shard leaves the earlier ones written, so
// the save's next attempt reads the re-pricing back from the store: it is
// noted all the same, as the one this process made. A dry run notes
// nothing and writes nothing, and a later save notes nothing again. The
// read before it warns once that the next save re-prices the entry
// (TestManager_WarnsOfARecapTheNextSaveMakes).
func TestManager_NotesARecapItsSaveWrote(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	carried := ""
	for i := 0; i < 100 && carried == ""; i++ {
		if n := "carried-" + strconv.Itoa(i); accrualShard(n) < accrualShard("p") {
			carried = n
		}
	}
	require.NotEmpty(t, carried, "a project in a shard before p's")
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.523, First: at.AddDate(-1, 0, 0), Last: at.AddDate(0, -10, 0)}
	legacy := LedgerState{Version: StoreVersion, Carried: map[string]CarriedTotals{carried: c}}
	was := preCapLedger(t, accrualPricer{contract: pricelist.NewContract(nil)}, legacy, at.AddDate(0, -6, 0))
	// note is the save's note's, and pending the read's warning's of the
	// re-pricing the next save makes (warnPendingRecapsLocked).
	const note, pending = "what it accrued before is unchanged", "by this release's next save of the store"
	// stored is the carried entry as the store holds it: a load's view
	// re-prices it too (adoptLegacy), with nothing written.
	stored := func(t *testing.T, s BudgetStore) AccrualEntry {
		t.Helper()
		r, err := accrualStoreFor(s).loadAccrual()
		require.NoError(t, err)
		return carriedOf(t, r.ledger)
	}

	// Each store is seeded with legacy and was, and returns a store to run
	// on, a func that makes p's shard's next write conflict, and how many
	// writes of it conflicted.
	stores := map[string]func(t *testing.T) (BudgetStore, func(), func() int){
		"local": func(t *testing.T) (BudgetStore, func(), func() int) {
			s, _ := localTestStore(t)
			writeLegacyStore(t, s, legacy)
			require.NoError(t, s.accrualStore().saveAccrual(was, ""))
			return s, func() {}, func() int { return 0 }
		},
		"s3, p's shard conflicting once": func(t *testing.T) (BudgetStore, func(), func() int) {
			isolateBudgetStore(t)
			f := newFakeS3()
			s := newTestS3Store(f)
			_, tok, err := s.Load()
			require.NoError(t, err)
			require.NoError(t, s.Save(legacy, tok))
			require.NoError(t, s.accrualStore().saveAccrual(was, ""))
			key := s.accrualStore().(*s3AccrualStore).shardKey(accrualShard("p"))
			conflicted := 0
			return newTestS3Store(f), func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					f.fail412On[key] = f.putCount[key] + 1
					conflicted = 1
				}, func() int {
					f.mu.Lock()
					defer f.mu.Unlock()
					if f.putCount[key] < f.fail412On[key] {
						return 0
					}
					return conflicted
				}
		},
	}
	for name, store := range stores {
		for _, path := range []string{"save", "planned save"} {
			t.Run(name+", "+path, func(t *testing.T) {
				s, conflict, conflicted := store(t)
				if path == "planned save" {
					x := girEntry()
					x.Start, x.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
					seedAccrual(t, s, x)
				}
				var log bytes.Buffer
				m := testManager(t, s, &log)
				switch path {
				case "save":
					conflict()
					require.NoError(t, m.RecordCompletedUploadByClass(ctx, "up1", twoClassUsage[:1], "us-east-1", "up1", "p", nil))
				case "planned save":
					m.accrual.clock = func() time.Time { return at }
					req := handReq(HandClose)
					req.At = at.AddDate(0, 0, -1)
					_, err := m.ChangeEntry(ctx, req, false)
					require.NoError(t, err)
					assert.NotContains(t, log.String(), note, "a dry run notes nothing")
					assert.Empty(t, stored(t, s).Repricings, "and writes nothing")
					conflict()
					rep, err := m.ChangeEntry(ctx, req, true)
					require.NoError(t, err)
					require.True(t, rep.Written)
				}
				if name != "local" {
					require.Equal(t, 1, conflicted(), "p's shard conflicted, after the carried entry's was written, or the case tests nothing")
				}
				e := stored(t, s)
				require.Len(t, e.Repricings, 1, "re-priced by the save")
				assert.Equal(t, 1, strings.Count(log.String(), note), "noted once:\n%s", log.String())
				assert.Equal(t, 1, strings.Count(log.String(), pending), "and warned of once, as the process read the store:\n%s", log.String())
				assert.Contains(t, log.String(), carried)

				log.Reset()
				require.NoError(t, testManager(t, s, &log).RecordCompletedUploadByClass(ctx, "up2", twoClassUsage[:1], "us-east-1", "up2", "p", nil))
				assert.Equal(t, e.Repricings, stored(t, s).Repricings, "re-priced once")
				assert.NotContains(t, log.String(), note, "noted once")
				assert.NotContains(t, log.String(), pending, "nothing left to re-price")
			})
		}
	}
}

// TestManager_NotesARecapOnceAcrossItsSaves (the #2427 review, T1): a
// process that saves the store again and again, as a ghostship agent does
// every cycle, notes a carried entry it re-priced once, at the save that
// wrote it, and never again: noteRecapsLocked takes the re-pricing's id from
// b.recapIDs as it notes it, and every later save writes the entry with it.
func TestManager_NotesARecapOnceAcrossItsSaves(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.523, First: at.AddDate(-1, 0, 0), Last: at.AddDate(0, -10, 0)}
	legacy := LedgerState{Version: StoreVersion, Carried: map[string]CarriedTotals{"carried": c}}
	was := preCapLedger(t, accrualPricer{contract: pricelist.NewContract(nil)}, legacy, at.AddDate(0, -6, 0))
	const note = "what it accrued before is unchanged"
	stores := map[string]func(t *testing.T) BudgetStore{
		"local": func(t *testing.T) BudgetStore {
			s, _ := localTestStore(t)
			writeLegacyStore(t, s, legacy)
			require.NoError(t, s.accrualStore().saveAccrual(was, ""))
			return s
		},
		"s3": func(t *testing.T) BudgetStore {
			isolateBudgetStore(t)
			f := newFakeS3()
			s := newTestS3Store(f)
			_, tok, err := s.Load()
			require.NoError(t, err)
			require.NoError(t, s.Save(legacy, tok))
			require.NoError(t, s.accrualStore().saveAccrual(was, ""))
			return newTestS3Store(f)
		},
	}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			s := store(t)
			var log bytes.Buffer
			m := testManager(t, s, &log)
			for i := range 3 {
				id := "up" + strconv.Itoa(i)
				require.NoError(t, m.RecordCompletedUploadByClass(ctx, id, twoClassUsage[:1], "us-east-1", id, "p", nil))
				assert.Equal(t, 1, strings.Count(log.String(), note), "noted once, by save %d of one process:\n%s", i+1, log.String())
			}
			r, err := accrualStoreFor(s).loadAccrual()
			require.NoError(t, err)
			assert.Len(t, carriedOf(t, r.ledger).Repricings, 1, "re-priced once")
		})
	}
}

// TestCarriedRecap_IDIsTheSavingProcesss: the id of a carried entry's
// re-pricing is salted with the saving process's (recapSalt), so two
// writers that re-price one entry at one time, which S3's one-second Date
// makes likely, make two ids, and each notes only its own
// (noteRecapsLocked); one process's is the same on every attempt.
func TestCarriedRecap_IDIsTheSavingProcesss(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.523, First: day(2026, 3, 1), Last: day(2026, 4, 1)}
	now := day(2026, 11, 20)
	e := carriedOf(t, preCapCarried(t, p, "p", c, day(2026, 6, 10)))
	var a, b accrualBook
	pa, pb := a.savePricerLocked(context.Background()), b.savePricerLocked(context.Background())
	require.NotEmpty(t, pa.recapSalt)
	assert.NotEqual(t, pa.recapSalt, pb.recapSalt, "two processes' salts differ")
	assert.Equal(t, pa.recapSalt, a.savePricerLocked(context.Background()).recapSalt, "one process's is the same on every save")
	pa.contract, pb.contract = p.contract, p.contract
	ra, ok := pa.carriedRecap(&e, now)
	require.True(t, ok)
	rb, ok := pb.carriedRecap(&e, now)
	require.True(t, ok)
	again, _ := pa.carriedRecap(&e, now)
	assert.NotEqual(t, ra.ID, rb.ID, "two writers' ids differ")
	assert.Equal(t, ra.ID, again.ID, "one writer's is the same")
	assert.Equal(t, ra.Rate, rb.Rate, "at the same rate")
}

// TestManager_WarnsOfARecapTheNextSaveMakes (the #2427 review, N4): a
// process that reads a store holding a carried entry v0.52.x priced above
// its ceiling warns, once, that the next save re-prices it and writes the
// ledger in format 2, which v0.53.0 and earlier refuse, so a command that
// only reads the store, such as `budget status`, tells an operator whether
// it holds one before any machine that shares it is upgraded. The read
// writes nothing: the store stays format 1, with no re-pricing. A store
// with no such entry, or one a save has re-priced, warns of nothing.
func TestManager_WarnsOfARecapTheNextSaveMakes(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	store, sibling := localTestStore(t)
	now := time.Now().UTC()
	c := CarriedTotals{Records: 10, SizeBytes: gib, Cost: 0.523, First: now.AddDate(-1, 0, 0), Last: now.AddDate(0, -10, 0)}
	legacy := LedgerState{Carried: map[string]CarriedTotals{"carried-project": c}}
	writeLegacyStore(t, store, legacy)
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	require.NoError(t, store.accrualStore().saveAccrual(preCapLedger(t, p, legacy, now.AddDate(0, -6, 0)), ""))
	before, err := os.ReadFile(sibling)
	require.NoError(t, err)
	const pending = "by this release's next save of the store"

	var log bytes.Buffer
	m := testManager(t, store, &log)
	_, _ = m.GetProjectBudgetStatus("carried-project") // what `budget status` reads
	assert.Equal(t, 1, strings.Count(log.String(), pending), "warned of by the read:\n%s", log.String())
	require.NoError(t, m.Reload())
	_ = m.AccrualLedger()
	assert.Equal(t, 1, strings.Count(log.String(), pending), "once:\n%s", log.String())
	for _, s := range []string{`\"carried-project\"`, "format 2", "v0.53.0 and earlier refuse", "upgrade every machine that shares the store"} {
		assert.Contains(t, log.String(), s)
	}
	after, err := os.ReadFile(sibling)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a read writes nothing")
	assert.Equal(t, 1, formatOf(t, after))

	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up1", twoClassUsage[:1], "us-east-1", "up1", "q", nil))
	log.Reset()
	m = testManager(t, store, &log)
	_ = m.AccrualLedger()
	assert.NotContains(t, log.String(), pending, "a save re-priced it")

	fresh, _ := localTestStore(t)
	writeLegacyStore(t, fresh, legacy)
	log.Reset()
	require.NoError(t, testManager(t, fresh, &log).RecordCompletedUploadByClass(context.Background(), "up1", twoClassUsage[:1], "us-east-1", "up1", "q", nil))
	_ = testManager(t, fresh, &log).AccrualLedger()
	assert.NotContains(t, log.String(), pending, "one this release priced isn't re-priced")
}

// TestPricedUncapped_TheTableIsV052xs (the #2427 review, N-b) pins the
// table prices pricedUncapped prices a carried entry at to tell one v0.52.x
// stored: STANDARD's storage, PUT and part prices, and the requests
// RequestsToUpload counts, as v0.52.0 to v0.52.2 had them. pricedUncapped
// compares an entry's prices with today's table's, so if one of these
// changed, an entry v0.52.x stored would stop matching, and accrue above
// its ceiling for good, neither capped nor warned of. One such entry, with
// the numbers v0.52.2 stored, is still taken for one.
func TestPricedUncapped_TheTableIsV052xs(t *testing.T) {
	const revisit = "pricedUncapped tells a carried entry v0.52.x stored by this table price, which changed: price the marker at v0.52.x's (#2280)"
	std := config.StorageClassStandard
	price, own := pricingfallback.StoragePriceErringHigh(std)
	assert.True(t, own, revisit)
	assert.Equal(t, 0.023, price, revisit)
	assert.Equal(t, 0.005, pricingfallback.PutRequestPrice(std), revisit)
	assert.Equal(t, 0.005, pricingfallback.PartRequestPrice(std), revisit)
	for _, c := range []struct {
		objects int64
		avg     float64
		puts    float64
	}{
		{objects: 10, avg: 1 << 10, puts: 10},
		{objects: 1, avg: 16<<20 - 1, puts: 1},
		{objects: 1, avg: 16 << 20, puts: 3},
		{objects: 3, avg: 200 << 20, puts: 18},
	} {
		assert.Equal(t, pricingfallback.UploadRequests{Puts: c.puts}, pricingfallback.RequestsToUpload(std, c.objects, c.avg),
			"%d object(s) of %.0f bytes: %s", c.objects, c.avg, revisit)
	}

	// 10 records of 10 MiB in all, carried, at ×20 the table's: $0.023 × 20
	// a GB-month, and 10 PUTs at $0.005 per 1,000 × 20, as v0.52.2's
	// scaledTo stored it.
	start := day(2026, 3, 1)
	e := AccrualEntry{
		ID: "carried", Project: "p", UploadID: CarriedForwardKey, Class: std, RawBytes: 10 << 20, Objects: 10,
		Start: start, AccrueFrom: start, Origin: AccrualCarried,
		Rate:    AccrualRate{List: 0.46, Net: 0.46, Source: RateRegional, PricedAt: day(2026, 6, 10), VerifiedOn: "2026-12-03"},
		OneTime: pricelist.Amount{ListCost: 0.001, NetCost: 0.001},
	}
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	assert.True(t, p.pricedUncapped(&e, day(2026, 11, 20)), revisit)
	_, ok := p.carriedRecap(&e, day(2026, 11, 20))
	assert.True(t, ok, "and capped: %s", revisit)
}
