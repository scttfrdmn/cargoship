package cost

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// livePricedManager is a Manager on store under pricing's contract, its
// AWS Price List answering as listed does; nil leaves the Price List off.
func livePricedManager(t *testing.T, store BudgetStore, pricing config.PricingConfig, listed pricingAPIClient) *Manager {
	t.Helper()
	cfg := testCostConfig()
	pricing.Currency, pricing.PricingCacheDuration = "USD", "24h"
	cfg.Pricing = pricing
	m, err := newManagerWithStore(cfg, aws.Config{}, nil, store)
	require.NoError(t, err)
	m.saveWait = noWait
	if listed != nil {
		m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, listed
	}
	return m
}

// edp is a contract pricing of 10% off everything.
var edp = config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}}

// listedAt is us-east-1's storage prices, by the Price List's volume type.
func listedAt(prices map[string]string) regionalPricingClient {
	return regionalPricingClient{"us-east-1": prices}
}

// usPrices is us-east-1's storage prices as the Price List lists them,
// with GLACIER_IR's at gir.
func usPrices(gir string) regionalPricingClient {
	return listedAt(map[string]string{
		"Standard": "0.023", "Amazon Glacier": "0.0036", "Intelligent-Tiering Frequent Access": "0.023",
		"Glacier Instant Retrieval": gir, "Glacier Deep Archive": "0.00099",
	})
}

// recordUpload records upload id of 10 GiB, stored as 8 GiB in 20 objects
// in class at testLocation in project p, with m, and returns its entry.
func recordUpload(t *testing.T, m *Manager, id string, class config.StorageClass) AccrualEntry {
	t.Helper()
	usage := []ClassUsage{{StorageClass: class, SizeBytes: 10 * gib, StoredBytes: 8 * gib, Objects: 20, Location: testLocation}}
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), id, usage, "us-east-1", id, "p", nil))
	for _, e := range m.AccrualLedger().Entries {
		if e.UploadID == id {
			return e
		}
	}
	require.Failf(t, "no entry", "upload %s", id)
	return AccrualEntry{}
}

// asStored is a reconcile at at of testLocation, where each upload stores
// what its entry says, in its class.
func asStored(at time.Time, entries ...AccrualEntry) ReconcileRequest {
	ls := map[string]ListedUpload{}
	for _, e := range entries {
		ls[e.UploadID] = ListedUpload{Data: dataIn(string(e.Class), e.StoredBytes, e.Objects), Manifest: true, Newest: e.Start}
	}
	return ReconcileRequest{At: at, Listings: []ReconcileListing{listingAt(testLocation, ls)}}
}

// G9 (the price's half): TestManager_ReconcileAtTheUploadsPricesAddsNoRepricing:
// an entry an upload recorded, reconciled at the prices it was recorded at,
// is unchanged: the re-price's rate is composed as the upload's is
// (EstimateArchivalCost), so it equals it exactly, for a class with the
// archive overhead and one with the monitoring fee, under a contract.
func TestManager_ReconcileAtTheUploadsPricesAddsNoRepricing(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	for _, class := range []config.StorageClass{config.StorageClassStandard, config.StorageClassGlacierIR,
		config.StorageClassGlacier, config.StorageClassDeepArchive, config.StorageClassIntelligentTiering} {
		for name, pricing := range map[string]config.PricingConfig{"list": {}, "EDP": edp} {
			t.Run(string(class)+"/"+name, func(t *testing.T) {
				store, _ := localTestStore(t)
				e := recordUpload(t, livePricedManager(t, store, pricing, usPrices("0.004")), "up", class)
				require.Equal(t, RateLive, e.Rate.Source)
				m := livePricedManager(t, store, pricing, usPrices("0.004"))
				rep, err := m.Reconcile(context.Background(), asStored(time.Now().Add(time.Minute), e), true)
				require.NoError(t, err)
				assert.Empty(t, rep.Changes)
				assert.Equal(t, 1, rep.Unchanged)
				assert.Empty(t, rep.NotRepriced)

				// And at another price, it is re-priced.
				rep, err = livePricedManager(t, store, pricing, usPrices("0.005")).
					Reconcile(context.Background(), asStored(time.Now().Add(2*time.Minute), e), false)
				require.NoError(t, err)
				if class == config.StorageClassGlacierIR {
					assert.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
				} else {
					assert.Empty(t, rep.Changes, "only GLACIER_IR's price changed")
				}
			})
		}
	}
}

// G10: TestManager_ReconcileRepricesInTheDryRunThenWithApply: a new price
// for an upload's class is re-priced in the dry run, which writes nothing,
// and with --apply, which writes the re-pricing at the snapshot; a later
// reconcile at that price changes nothing.
func TestManager_ReconcileRepricesInTheDryRunThenWithApply(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	ctx := context.Background()
	store, _ := localTestStore(t)
	e := recordUpload(t, livePricedManager(t, store, edp, usPrices("0.004")), "up", config.StorageClassGlacierIR)
	at := time.Now().UTC().Add(time.Minute)

	m := livePricedManager(t, store, edp, usPrices("0.005"))
	rep, err := m.Reconcile(ctx, asStored(at, e), false)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	assert.False(t, rep.Written)
	assert.Empty(t, storedEntry(t, store, e.ID).Repricings, "a dry run writes nothing")
	assert.InDelta(t, 0.005, rep.Changes[0].Rate.List, 1e-15)
	assert.InDelta(t, 0.0045, rep.Changes[0].Rate.Net, 1e-15)
	assert.Equal(t, []string{"EDP"}, rep.Changes[0].Rate.Discounts)

	rep, err = m.Reconcile(ctx, asStored(at, e), true)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	assert.True(t, rep.Written)
	got := storedEntry(t, store, e.ID)
	require.Len(t, got.Repricings, 1)
	assert.Equal(t, rep.Changes[0].RepricingID, got.Repricings[0].ID)
	assert.True(t, at.Equal(got.Repricings[0].At))
	assert.Equal(t, RateLive, got.Repricings[0].Rate.Source)
	assert.Equal(t, e.Rate, got.Rate, "the rate the upload recorded stays")

	rep, err = livePricedManager(t, store, edp, usPrices("0.005")).Reconcile(ctx, asStored(at.Add(time.Hour), e), true)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes)
	assert.False(t, rep.Written)
	assert.Len(t, storedEntry(t, store, e.ID).Repricings, 1)
}

// G8 (the reconciles' half): TestManager_TwoReconcilesAtDifferentSnapshotsRepriceOnce:
// two writers that loaded the store before either reconciled, each at its
// own snapshot and the same new price, write one re-pricing between them:
// the second plans again on a fresh read, which holds the first's. A third
// at another price writes a second.
func TestManager_TwoReconcilesAtDifferentSnapshotsRepriceOnce(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	ctx := context.Background()
	store, _ := localTestStore(t)
	e := recordUpload(t, livePricedManager(t, store, config.PricingConfig{}, usPrices("0.004")), "up", config.StorageClassGlacierIR)
	at := time.Now().UTC().Add(time.Minute)
	first := livePricedManager(t, store, config.PricingConfig{}, usPrices("0.005"))
	second := livePricedManager(t, store, config.PricingConfig{}, usPrices("0.005"))

	rep, err := first.Reconcile(ctx, asStored(at, e), true)
	require.NoError(t, err)
	require.True(t, rep.Written)
	rep, err = second.Reconcile(ctx, asStored(at.Add(time.Hour), e), true)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes, "re-planned on a fresh read, at the price in force")
	assert.False(t, rep.Written)
	assert.Len(t, storedEntry(t, store, e.ID).Repricings, 1)

	rep, err = livePricedManager(t, store, config.PricingConfig{}, usPrices("0.006")).Reconcile(ctx, asStored(at.Add(2*time.Hour), e), true)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	got := storedEntry(t, store, e.ID).Repricings
	require.Len(t, got, 2)
	assert.InDelta(t, 0.005, got[0].Rate.List, 1e-15)
	assert.InDelta(t, 0.006, got[1].Rate.List, 1e-15)
}

// G13: TestManager_ReconcileRepricesToTheListOrAnOverrideOnly: a contract
// change alone (the net price) re-prices forward from the snapshot, its
// past as it was; an entry only the fallback table can price (the Price
// List off, or unreachable) isn't re-priced, and the report says why; a
// price override re-prices it all the same, keeping the list price in
// force, so an entry never moves from a live price to the table's.
func TestManager_ReconcileRepricesToTheListOrAnOverrideOnly(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	ctx := context.Background()
	unreachable := &countingPricingClient{err: errors.New("dial tcp: no route to host")}
	override := 0.0030
	overridden := config.PricingConfig{PriceOverrides: map[config.StorageClass]config.PriceOverride{config.StorageClassGlacierIR: {StoragePerGBMonth: &override}}}
	for _, tt := range []struct {
		name    string
		pricing config.PricingConfig
		listed  pricingAPIClient
		source  string  // "" when it isn't re-priced
		net     float64 // its net price from the snapshot
		why     string
	}{
		{"a contract change", edp, usPrices("0.004"), RateLive, 0.0036, ""},
		{"the Price List off", config.PricingConfig{}, nil, "", 0, "gives no price"},
		{"the Price List unreachable", config.PricingConfig{}, unreachable, "", 0, "didn't answer"},
		{"an override, the Price List off", overridden, nil, RateCustom, override, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, _ := localTestStore(t)
			e := recordUpload(t, livePricedManager(t, store, config.PricingConfig{}, usPrices("0.004")), "up", config.StorageClassGlacierIR)
			require.InDelta(t, 0.004, e.Rate.Net, 1e-15)
			at := time.Now().UTC().Add(time.Minute)
			m := livePricedManager(t, store, tt.pricing, tt.listed)
			rep, err := m.Reconcile(ctx, asStored(at, e), true)
			require.NoError(t, err)
			got := storedEntry(t, store, e.ID)
			if tt.source == "" {
				assert.Empty(t, rep.Changes)
				assert.Empty(t, got.Repricings)
				require.Len(t, rep.NotRepriced, 1)
				assert.Equal(t, ReconcileFallbackPrice, rep.NotRepriced[0].Code)
				assert.Contains(t, rep.NotRepriced[0].Reason, tt.why)
				return
			}
			require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
			require.Len(t, got.Repricings, 1)
			r := got.Repricings[0].Rate
			assert.Equal(t, tt.source, r.Source)
			assert.InDelta(t, 0.004, r.List, 1e-15, "the list price in force, live")
			assert.InDelta(t, tt.net, r.Net, 1e-15)
			assertSameCost(t, e.Cost(e.Start, at), got.Cost(e.Start, at), "its past, as it was")
		})
	}
}

// G15: TestManager_ABudgetWindowSplitsAtARepricing: `budget status`'s
// window total across a re-pricing is the old rate's to it and the new
// rate's after it.
func TestManager_ABudgetWindowSplitsAtARepricing(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	e.Start, e.AccrueFrom = day(2026, 9, 15), day(2026, 9, 15)
	at := day(2026, 10, 16)
	rate := scaledRate(e.Rate, 1.5, at)
	store, _ := localTestStore(t)
	seedAccrual(t, store, repricedAt(e, at, rate))
	m := testManager(t, store, nil)
	w := WindowSpec{Type: WindowFixed, First: day(2026, 10, 1), Last: day(2026, 10, 31)}
	big := 1000.0
	_, err := m.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: &big, Window: &w})
	require.NoError(t, err)
	want := pricedAt(e, e.Rate).Cost(day(2026, 10, 1), at).Storage.Plus(pricedAt(e, rate).Cost(at, day(2026, 11, 1)).Storage)
	st, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	require.NotNil(t, st.WindowAccrued)
	got := *st.WindowAccrued
	assert.InDelta(t, want.NetCost, got.NetCost, 1e-12)
	assert.InDelta(t, want.ListCost, got.ListCost, 1e-12)
}

// TestAccrualPricer_Repricing: the rate an entry is re-priced to is
// composed as an upload's own entry's is: the class's price from the Price
// List under the contract, STANDARD's for the archive overhead, and the
// monitoring fee; a price override is the user's net price beside the list
// price in force when the Price List doesn't answer; and with neither,
// it says why.
func TestAccrualPricer_Repricing(t *testing.T) {
	at := day(2027, 3, 1)
	live := func(prices map[config.StorageClass]float64, answer liveAnswer) func(config.StorageClass, string) (float64, liveAnswer) {
		return func(class config.StorageClass, _ string) (float64, liveAnswer) {
			if p, ok := prices[class]; ok {
				return p, livePriced
			}
			return 0, answer
		}
	}
	contract := pricelist.NewContract(&edp)
	glacier := testEntry("g", "p", config.StorageClassGlacier, 10*gib, 10, day(2027, 1, 10))
	it := testEntry("i", "p", config.StorageClassIntelligentTiering, 10*gib, 10, day(2027, 1, 10))
	both := map[config.StorageClass]float64{config.StorageClassGlacier: 0.004, config.StorageClassStandard: 0.025}

	r, why := accrualPricer{contract: contract, live: live(both, liveNone)}.repricing(&glacier, at)
	require.Empty(t, why)
	want := AccrualRate{List: 0.004, Net: 0.004 * 0.9, StandardList: 0.025, StandardNet: 0.025 * 0.9,
		Source: RateLive, PricedAt: at, Discounts: []string{"EDP"}}
	assert.InDeltaMapValues(t, map[string]float64{"list": want.List, "net": want.Net, "std": want.StandardList, "stdnet": want.StandardNet},
		map[string]float64{"list": r.List, "net": r.Net, "std": r.StandardList, "stdnet": r.StandardNet}, 1e-15)
	assert.Equal(t, []any{RateLive, at, []string{"EDP"}, 0.0, 0.0}, []any{r.Source, r.PricedAt, r.Discounts, r.MonitoringList, r.MonitoringNet})

	r, why = accrualPricer{contract: contract, live: live(map[config.StorageClass]float64{config.StorageClassIntelligentTiering: 0.02}, liveNone)}.repricing(&it, at)
	require.Empty(t, why)
	fee := pricingfallback.IntelligentTieringMonitoringFee
	assert.InDelta(t, fee, r.MonitoringList, 1e-15)
	assert.InDelta(t, fee*0.9, r.MonitoringNet, 1e-15)
	assert.Zero(t, r.StandardList)

	for name, tc := range map[string]struct {
		p    accrualPricer
		e    AccrualEntry
		want string
	}{
		"no answer yet":      {accrualPricer{contract: contract, live: live(nil, liveLater)}, glacier, "didn't answer"},
		"no price":           {accrualPricer{contract: contract, live: live(nil, liveNone)}, glacier, "gives no price"},
		"the Price List off": {accrualPricer{contract: contract}, glacier, "gives no price"},
		"STANDARD's not priced": {accrualPricer{contract: contract, live: live(map[config.StorageClass]float64{config.StorageClassGlacier: 0.004}, liveNone)},
			glacier, "STANDARD"},
		"no region": {accrualPricer{contract: contract, live: live(both, liveNone)}, func() AccrualEntry { x := glacier; x.Region = ""; return x }(), "no region"},
		"a class CargoShip doesn't model": {accrualPricer{contract: contract, live: live(both, liveNone)},
			func() AccrualEntry {
				x := it
				x.Class, x.RecordedClass = config.StorageClassStandard, "REDUCED_REDUNDANCY"
				return x
			}(), "REDUCED_REDUNDANCY"},
	} {
		t.Run(name, func(t *testing.T) {
			r, why := tc.p.repricing(&tc.e, at)
			assert.Contains(t, why, tc.want)
			assert.Zero(t, r)
		})
	}

	// An override with no answer: the user's net price, beside the list price
	// in force, the last re-pricing's.
	o := 0.003
	overridden := pricelist.NewContract(&config.PricingConfig{PriceOverrides: map[config.StorageClass]config.PriceOverride{
		config.StorageClassGlacier: {StoragePerGBMonth: &o}, config.StorageClassStandard: {StoragePerGBMonth: &o}}})
	repriced := repricedAt(glacier, day(2027, 2, 1), scaledRate(glacier.Rate, 2, day(2027, 2, 1)))
	r, why = accrualPricer{contract: overridden, live: live(nil, liveLater)}.repricing(&repriced, at)
	require.Empty(t, why)
	assert.Equal(t, RateCustom, r.Source)
	assert.InDelta(t, repriced.Repricings[0].Rate.List, r.List, 1e-15)
	assert.InDelta(t, repriced.Repricings[0].Rate.StandardList, r.StandardList, 1e-15)
	assert.InDelta(t, o, r.Net, 1e-15)
	assert.InDelta(t, o, r.StandardNet, 1e-15)
}
