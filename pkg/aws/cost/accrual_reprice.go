package cost

// Re-pricing an entry whose data didn't change (#1883, design B): `budget
// reconcile` finds the price at its snapshot T, and where it differs from
// the rate in force the entry gets a re-pricing at T (AccrualRepricing),
// so it accrues at the new rate from T on. Its past keeps the rate it
// accrued at, and its minimum storage duration still counts from its one
// Start, so a price change books no early deletion and no fresh minimum, as
// a close and a new entry would.
//
// It re-prices only to the AWS Price List's price or a price override,
// never to the fallback table's: when the Price List doesn't answer, the
// table is a dated stand-in, not a price change, and an entry priced from
// the Price List would move to it. A contract change (a discount added or
// changed, which changes the net price alone) re-prices too, from the
// reconcile that sees it.

import (
	"fmt"
	"math"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// repricing is the rate e accrues at from at on, or why reconcile can't
// re-price it. The rate is composed as an upload's own entry's is
// (EstimateArchivalCost, recordedEntry), so an entry at the prices it was
// recorded at is priced the same and isn't re-priced:
//   - its class's storage price from the AWS Price List for its region,
//     under the contract pricing; where a price override applies and the
//     Price List doesn't answer, the override's net price beside the list
//     price in force, so the list price never moves to the table's;
//   - for GLACIER and DEEP_ARCHIVE, STANDARD's, for their 8 KB an object, so;
//   - for INTELLIGENT_TIERING, the monitoring fee, which is the table's for
//     an upload too: CargoShip doesn't read it from the Price List.
//
// Its Source is RateCustom where the storage price is overridden, as an
// upload's is (rateSource), else RateLive.
func (p accrualPricer) repricing(e *AccrualEntry, at time.Time) (AccrualRate, string) {
	if e.RecordedClass != "" {
		return AccrualRate{}, fmt.Sprintf("its class %q isn't one CargoShip models, so the AWS Price List isn't asked for it", e.RecordedClass)
	}
	in := e.rateAt(at)
	r := AccrualRate{Source: RateLive, PricedAt: at.UTC()}
	storage, why := p.repricedStorage(e, e.Class, in.List)
	if why != "" {
		return AccrualRate{}, why
	}
	r.List, r.Net = storage.List, storage.Net
	if storage.Override {
		r.Source = RateCustom
	}
	applied := []pricelist.Rate{storage}
	if hasStandardOverhead(e.Class) {
		std, why := p.repricedStorage(e, config.StorageClassStandard, in.StandardList)
		if why != "" {
			return AccrualRate{}, why
		}
		r.StandardList, r.StandardNet = std.List, std.Net
		applied = append(applied, std)
	}
	if pricingfallback.MonitoringCost(e.Class, 1, 1<<20) > 0 {
		m := p.contract.Rate(e.Class, pricingfallback.ComponentMonitoring, "", pricingfallback.IntelligentTieringMonitoringFee)
		r.MonitoringList, r.MonitoringNet = m.List, m.Net
		applied = append(applied, m)
	}
	for _, a := range applied {
		if a.Override || a.Net != a.List {
			r.Discounts = pricelist.MergeNames(r.Discounts, a.Applied...)
		}
	}
	return r, ""
}

// repricedStorage is class's storage price for e's region from the AWS
// Price List, under the contract; or, where it gives none, the price
// override for class beside list, the list price in force; or why there
// is neither.
func (p accrualPricer) repricedStorage(e *AccrualEntry, class config.StorageClass, list float64) (pricelist.Rate, string) {
	answer := liveNone
	if p.live != nil && e.Region != "" {
		var price float64
		if price, answer = p.live(class, e.Region); answer == livePriced && price > 0 {
			return p.contract.Rate(class, pricingfallback.ComponentStorage, "", price), ""
		}
	}
	if o := p.contract.Rate(class, pricingfallback.ComponentStorage, "", list); o.Override {
		return o, ""
	}
	switch {
	case e.Region == "":
		return pricelist.Rate{}, "it records no region, so the AWS Price List can't price it, and no price override applies"
	case answer == liveLater:
		return pricelist.Rate{}, fmt.Sprintf("the AWS Price List didn't answer for %s in %s (unreachable, throttled, or it didn't take the credentials); a later reconcile re-prices it", class, e.Region)
	}
	return pricelist.Rate{}, fmt.Sprintf("the AWS Price List gives no price for %s in %s (it is off, denied, or lists none)", class, e.Region)
}

// repricedLike reports whether rates a and b price alike, so an entry at a
// isn't re-priced to b: their storage prices, and STANDARD's for an archive
// class's overhead, equal within float rounding (a part in 10^9), so an
// adoption priced from the Price List by a ratio to the table's isn't
// re-priced at the price it was adopted at. Intelligent-Tiering's monitoring
// fee isn't compared: it is the table's, not the Price List's, and changes
// with a CargoShip release, so a change of it alone is no re-pricing, which
// would be labelled live (#1962 review, decision 2). An entry re-priced for
// its storage takes the fee in force then, as a new upload's entry does.
func repricedLike(a, b *AccrualRate) bool {
	return listedLike(a, b) && near(a.Net, b.Net) && near(a.StandardNet, b.StandardNet)
}

// listedLike reports whether rates a and b have the same list prices, as
// repricedLike compares them: storage, and STANDARD's.
func listedLike(a, b *AccrualRate) bool {
	return near(a.List, b.List) && near(a.StandardList, b.StandardList)
}

// near reports whether prices x and y are equal within float rounding, a
// part in 10^9.
func near(x, y float64) bool {
	return math.Abs(x-y) <= 1e-9*math.Max(math.Abs(x), math.Abs(y))
}

// repricedDetail says, in words, why an entry accrues at rate to, not from,
// from the snapshot on.
func repricedDetail(from, to *AccrualRate) string {
	const on = "; it accrues at it from the snapshot on"
	switch {
	case to.Source == RateCustom && from.Source != RateCustom:
		return "a price override prices it now" + on
	case to.Source != RateCustom && from.Source == RateCustom:
		return "no price override applies to it now, and the AWS Price List prices it" + on
	case listedLike(from, to):
		return "its net price changed with the contract pricing" + on
	}
	return "the AWS Price List prices it otherwise" + on
}
