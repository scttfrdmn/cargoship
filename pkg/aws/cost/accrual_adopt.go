package cost

// Adoption and the Manager's accrual writes (#1444 §2.4, #1472).
//
// Every legacy record has an accrual entry, written with it or adopted:
//   - An upload this build records gets an entry priced as its record was
//     (recordedEntry), saved after the record (the write order of §2.4): the
//     legacy record first, then the entry.
//   - A legacy record with no entry, which an older binary wrote, or whose
//     entry's save failed, is adopted (adoptLegacy): on every load, in
//     memory, priced from the fallback table (adoptedEntry), so a command
//     that only reads asks the AWS Price List nothing; and with the next
//     upload's save, which the store keeps, priced from the Price List where
//     it prices the record's region and class (liveLookup), else from the
//     table. A record the Price List didn't answer for is adopted all the
//     same, provisionally (liveLater, AccrualEntry.Provisional), and the
//     first save the Price List answers re-prices it (reprice).
//   - A record that leaves the legacy ledger keeps its entry, which is marked
//     with what became of it (AccrualEntry.Left): trimmed into its project's
//     carried totals (#1275), or gone uncarried (a release before v0.47.0
//     trims by dropping records, and drops the carried totals whenever it
//     saves). A record that comes back (v0.14.0 saves the snapshot it loaded,
//     and a backup of the store can be restored) is unmarked. Each project's
//     digest keeps the carried totals as adoption last saw them, and the most
//     they held (AccrualDigest.Carried, CarriedPeak), and the records carried
//     beyond that no entry stands for become a carried entry, erring high. So
//     the ledger stands for each carried record once: by its own entry, or by
//     a carried entry, never both.
//
// Adoption reads the legacy ledger after the accrual ledger (accrualBook.save
// adopts the legacy save that followed its read of the accrual ledger): an
// entry is written after its record, so every entry's record was in the
// legacy ledger before the legacy ledger was read, and a record a later read
// doesn't have has left it. A snapshot read before the accrual ledger could
// show a record another writer has since trimmed and counted, and adopting
// it would count it twice (the #1768 review).
//
// The budget gate enforces a cost budget on the accrual ledger (#1475, PR 7
// of #1444); the volume quota is still checked on the legacy ledger's
// records. A ledger this build can't use (its credentials are denied it, a
// newer cargoship wrote it, or it doesn't parse) is warned of, never written,
// and the legacy store carries on (accrualBook.problem); while it is, the
// gate refuses an upload a cost budget applies to.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// accrualPricer prices the entries adoption makes: from the fallback table,
// through pricingfallback.StoragePriceErringHigh, or from the AWS Price List
// where it prices the record's region and class (live), under the user's
// contract pricing (cost_control.pricing).
type accrualPricer struct {
	contract *pricelist.Contract
	// live is class's storage price in region from the AWS Price List, at
	// list prices, and what the Price List answered: the source an upload's
	// own entry is priced from (liveLookup). nil prices from the table alone,
	// as a load's adoption does: only a save's asks the Price List.
	live func(class config.StorageClass, region string) (float64, liveAnswer)
	// recapSalt salts the id of a carried entry's re-pricing to its ceiling
	// (carriedRecap, #2280): a save's is its process's, so two writers'
	// differ, and "" elsewhere, as for the view, which writes none.
	recapSalt string
}

// liveAnswer is what the AWS Price List answered a save's adoption, for a
// region and class.
type liveAnswer int

const (
	// liveNone is no price, for good: the Price List is off, its credentials
	// are denied it, it lists no price there, or it rejects the query. The
	// record is adopted now, by the table's rules.
	liveNone liveAnswer = iota
	// livePriced is a price.
	livePriced
	// liveLater is no answer yet: the Price List couldn't be reached, it
	// throttled or failed the request, AWS didn't take the credentials
	// (expired or not recognized; failureAnswer), or the save's context
	// ended. The record is adopted by the table's rules all the same, and
	// provisionally (AccrualEntry.Provisional): the first save the Price
	// List answers re-prices it (reprice).
	liveLater
)

// scale is how far adoption scales the table's prices for an entry: its
// class's storage price, STANDARD's for the archive classes' overhead,
// Intelligent-Tiering's monitoring fee, and its request prices. source is
// what priced the storage: RateLive (the Price List) or RateRegional (the
// record's cost, or the ledger's evidence), and "" for the table, which the
// rate then names RateTable, or RateHighest for a class it doesn't price.
type scale struct {
	storage, standard, monitoring, requests float64
	source                                  string
}

// even is a scale of k for every price, the table's.
func even(k float64) scale { return scale{storage: k, standard: k, monitoring: k, requests: k} }

// rate is the rate of an entry of class, recorded as recorded when that is
// a class CargoShip doesn't model, at now, and whether the table has the
// class's own storage price. Each table price is scaled as s says before the
// contract pricing applies; an override is the user's price, and isn't
// scaled.
func (p accrualPricer) rate(class config.StorageClass, recorded string, now time.Time, s scale) (AccrualRate, bool) {
	priced := config.StorageClass(cmp.Or(recorded, string(class)))
	list, own := pricingfallback.StoragePriceErringHigh(priced)
	storage := p.contract.Rate(priced, pricingfallback.ComponentStorage, "", list*s.storage)
	r := AccrualRate{List: storage.List, Net: storage.Net, Source: RateTable, PricedAt: now.UTC(), VerifiedOn: pricingfallback.VerifiedOn}
	switch {
	case storage.Override:
		r.Source = RateCustom
	case s.source != "":
		r.Source = s.source
	case !own:
		r.Source = RateHighest
	}
	applied := []pricelist.Rate{storage}
	if hasStandardOverhead(class) {
		stdList, _ := pricingfallback.StoragePriceErringHigh(config.StorageClassStandard)
		std := p.contract.Rate(config.StorageClassStandard, pricingfallback.ComponentStorage, "", stdList*s.standard)
		r.StandardList, r.StandardNet = std.List, std.Net
		applied = append(applied, std)
	}
	if pricingfallback.MonitoringCost(class, 1, 1<<20) > 0 {
		m := p.contract.Rate(priced, pricingfallback.ComponentMonitoring, "", pricingfallback.IntelligentTieringMonitoringFee*s.monitoring)
		r.MonitoringList, r.MonitoringNet = m.List, m.Net
		applied = append(applied, m)
	}
	for _, a := range applied {
		if a.Override || a.Net != a.List {
			r.Discounts = pricelist.MergeNames(r.Discounts, a.Applied...)
		}
	}
	return r, own
}

// hasStandardOverhead reports whether class bills each object's 8 KB of
// metadata at STANDARD's price (GLACIER, DEEP_ARCHIVE).
func hasStandardOverhead(class config.StorageClass) bool {
	return pricingfallback.BilledStorageGB(class, 1, 1, 1<<20).StandardGB > 0
}

// requests is what e's upload's requests cost, as pricingfallback.
// RequestsToUpload counts them, at the table's request prices for e's class
// scaled by k, under the contract, or at the table's highest for a class it
// doesn't price (own false).
func (p accrualPricer) requests(e *AccrualEntry, own bool, k float64) pricelist.Amount {
	bytes := max(e.PricedBytes(), 0)
	objects := e.Objects
	if objects <= 0 {
		objects = AssumedObjects(float64(bytes) / (1 << 30))
	}
	reqs := pricingfallback.RequestsToUpload(e.Class, objects, float64(bytes)/float64(objects))
	put, part := pricingfallback.PutRequestPrice(e.Class), pricingfallback.PartRequestPrice(e.Class)
	if !own {
		for _, c := range pricingfallback.Classes() {
			put, part = max(put, pricingfallback.PutRequestPrice(c)), max(part, pricingfallback.PartRequestPrice(c))
		}
	}
	priced := config.StorageClass(cmp.Or(e.RecordedClass, string(e.Class)))
	return p.contract.Rate(priced, pricingfallback.ComponentRequests, "PUT", put*k).Cost(reqs.Puts / 1000).
		Plus(p.contract.Rate(priced, pricingfallback.ComponentRequests, pricingfallback.VerbPart, part*k).Cost(reqs.Parts / 1000))
}

// price sets e's rate and requests from the table at now, scaled as s says.
func (p accrualPricer) price(e *AccrualEntry, s scale, now time.Time) {
	rate, own := p.rate(e.Class, e.RecordedClass, now, s)
	e.Rate = rate
	e.OneTime = p.requests(e, own, s.requests)
}

// tableRegion is the region whose prices the fallback table holds.
const tableRegion = "us-east-1"

// adoptedEntry is the entry adoption makes for legacy record r at now: the
// record's class, size and time (NewAccrualEntry), no object count (priced
// as AssumedObjects), priced as adopt prices it. Where the Price List didn't
// answer (liveLater), it is stored all the same, so the ledger stands for
// the record whatever becomes of it, and marked provisional, with what its
// record cost: the first save the Price List answers re-prices it
// (reprice).
func (p accrualPricer) adoptedEntry(r CostRecord, prem premiums, now time.Time) AccrualEntry {
	e := NewAccrualEntry(r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
	recorded := recordedList(r)
	if p.adopt(&e, recorded, prem, now) == liveLater {
		e.Provisional = &AccrualProvisional{RecordedList: recorded}
	}
	return e
}

// adopt prices e, an adoption of a record whose list cost was recorded, at
// now, and returns what the Price List answered (liveScale): its requests as
// RequestsToUpload counts them, at the table's prices, and its monthly
// prices the first of these that applies, with k how much dearer than the
// table the record was (dearer), and prem the ledger's evidence of its
// region's prices (observedPremiums):
//   - Where the Price List prices the record's region and class (liveScale),
//     its storage prices, exactly, as an upload's own entry is priced: the
//     evidence and k are left out of them, so no entry priced wrongly, and
//     no request for objects beyond the count adoption assumes, raises them
//     (the #1768 review, round 5). The requests are the table's (an
//     upload's are the Price List's), and the monitoring fee is the table's,
//     as an upload's is.
//   - Else, outside us-east-1 (or with no region), every price scaled by k,
//     and the storage prices raised to the evidence, as far as each class's
//     ceiling (regional).
//   - Else, in us-east-1, whose prices the table holds, the table's, raised
//     to the evidence no further than the lower of k and ×tablePremium
//     (raise).
//
// The record's own list cost floors its first month (floor), so an entry
// never accrues less for it than the legacy ledger counted.
func (p accrualPricer) adopt(e *AccrualEntry, recorded float64, prem premiums, now time.Time) liveAnswer {
	p.price(e, even(1), now)
	k := dearer(e, recorded)
	s, answer := p.liveScale(e)
	switch {
	case answer == livePriced:
	case e.Region != tableRegion:
		s = regional(e, prem, k)
	default:
		s = raise(even(1), e, prem, k)
	}
	p.price(e, s, now)
	p.floor(e, recorded)
	return answer
}

// reprice returns l with its entry i, a provisional adoption, priced again
// at now (adopt), where the Price List now prices its region and class, and
// l unchanged where it still doesn't. The new prices replace the
// provisional ones from the entry's Start, not from now, as if the save that
// adopted it had had the Price List's answer: the stretch already settled
// into its project's digest (before AccrueFrom) is re-priced there, day by
// day (refold). The entry is then no longer provisional, so it is re-priced
// once. An entry its digest dropped (closed and settled) is no longer in l,
// and keeps its provisional prices.
func (p accrualPricer) reprice(l AccrualLedger, i int, prem premiums, now time.Time) AccrualLedger {
	was := l.Entries[i]
	e := was
	e.Provisional = nil
	if p.adopt(&e, was.Provisional.RecordedList, prem, now) != livePriced {
		return l
	}
	l.Entries[i] = e
	if d, ok := l.Digests[e.Project]; ok {
		l.Digests[e.Project] = refold(d, was, e)
	}
	return l
}

// refold is d, the digest of was's project, with what settlement folded for
// was on each day before its settled accrual replaced by what it would have
// folded for priced, the same entry priced otherwise (pricedAs): an
// adoption re-priced (reprice), or taken over by its record's own entry
// (applyOwnEntries). Each day is replayed as the settlement that folded it
// saw the entry (folded), so it is exact whatever closes the entry has, and
// however late they were settled. A priced that starts before was, as a
// record's own entry that books its run from its first store does against
// an adoption of the record from its time (#3011 review, round 2), has the
// days from its start folded too, where was folded nothing: settled past
// the record, the adoption's settlement left them in no window.
func refold(d AccrualDigest, was, priced AccrualEntry) AccrualDigest {
	settled := was.accrueFrom()
	if !settled.After(was.Start) {
		return d
	}
	d = d.clone()
	start := was.Start.UTC()
	if !priced.Start.IsZero() && priced.Start.Before(start) {
		start = priced.Start.UTC()
	}
	for day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC); day.Before(settled); day = day.AddDate(0, 0, 1) {
		next := day.AddDate(0, 0, 1)
		k := day.Format(time.DateOnly)
		c := d.Days[k].less(was.folded(day, next)).Plus(priced.folded(day, next))
		if c == (AccrualCost{}) {
			delete(d.Days, k)
			continue
		}
		if d.Days == nil {
			d.Days = map[string]AccrualCost{}
		}
		d.Days[k] = c
	}
	return d
}

// folded is what Settle folded for e into its project's digest on the UTC
// day from day to next: e's Cost of the day as the settlement that folded it
// saw e. That settlement accrued e from the latest SettledFrom of e's
// closes before next (Start when none is), held the closes settled from
// then or before, and had settled those settled from before it; a close not
// yet settled is in no settlement, and the digest holds none of it. A day a
// settlement folded with no close settled from its start replays as the
// settlement before it: the closes it held all took effect before the day,
// so booked no early deletion on it, and left what they left whatever
// their order (a whole close leaves nothing either way).
func (e AccrualEntry) folded(day, next time.Time) AccrualCost {
	settledFrom := func(c AccrualClose) time.Time { return latest(c.SettledFrom.UTC(), e.Start.UTC()) }
	from := e.Start.UTC()
	for _, c := range e.Closes {
		if s := settledFrom(c); c.Settled && s.Before(next) && s.After(from) {
			from = s
		}
	}
	seen := e
	seen.AccrueFrom, seen.Closes = from, nil
	for _, c := range e.Closes {
		if s := settledFrom(c); c.Settled && !s.After(from) {
			c.Settled = s.Before(from)
			seen.Closes = append(seen.Closes, c)
		}
	}
	return seen.Cost(day, next)
}

// startedAs is e started as o is (#3011 review, round 2): from o's Start,
// with what o stored before its record (Resumed), where o starts before e,
// as a record's own entry does against an adoption of the record. Its
// settlement is e's.
func (e AccrualEntry) startedAs(o AccrualEntry) AccrualEntry {
	if !o.Start.Before(e.Start) {
		return e
	}
	e.Start, e.Resumed = o.Start, o.Resumed
	return e
}

// pricedAs is e priced as o is: o's rates and one-time cost, and what o
// measured (stored size, object count) and was recorded with (minimum
// duration), with e's closes and settlement.
func (e AccrualEntry) pricedAs(o AccrualEntry) AccrualEntry {
	e.Rate, e.OneTime, e.StoredBytes, e.Objects, e.MinDays = o.Rate, o.OneTime, o.StoredBytes, o.Objects, o.MinDays
	return e
}

// pricedAlike reports whether a and b accrue alike, closes and settlement
// aside: the same rates, one-time cost, size, object count and minimum.
func pricedAlike(a, b AccrualEntry) bool {
	ra, rb := a.Rate, b.Rate
	return ra.List == rb.List && ra.Net == rb.Net && ra.StandardList == rb.StandardList && ra.StandardNet == rb.StandardNet &&
		ra.MonitoringList == rb.MonitoringList && ra.MonitoringNet == rb.MonitoringNet && a.OneTime == b.OneTime &&
		a.StoredBytes == b.StoredBytes && a.Objects == b.Objects && a.MinDays == b.MinDays
}

// less is c with o taken off, each figure no less than 0: a digest's day
// with an entry's share of it taken off, which is never more than the day
// holds but for rounding.
func (c AccrualCost) less(o AccrualCost) AccrualCost {
	sub := func(a, b pricelist.Amount) pricelist.Amount {
		return pricelist.NewAmount(max(a.ListCost-b.ListCost, 0), max(a.NetCost-b.NetCost, 0))
	}
	return AccrualCost{Storage: sub(c.Storage, o.Storage), Requests: sub(c.Requests, o.Requests), EarlyDeletion: sub(c.EarlyDeletion, o.EarlyDeletion)}
}

// dearer is how much dearer than e's first month (firstMonth), priced from
// the table, its record was, at recorded, its list cost: 1 when it wasn't.
func dearer(e *AccrualEntry, recorded float64) float64 {
	// t > 0 guards the division: a month of any entry has a request at least.
	if t := e.firstMonth(); t > 0 && recorded > t {
		return recorded / t
	}
	return 1
}

// liveScale is the scale that prices e's storage at the Price List's prices
// for its region, and what the Price List answered: its class's, and
// STANDARD's where the class has the overhead, each above 0 (a price of 0
// would make the entry free, erring low, so it is no price). A record with no
// region, or of a class recorded as one CargoShip doesn't model, asks nothing
// and is priced from the table, erring high.
func (p accrualPricer) liveScale(e *AccrualEntry) (scale, liveAnswer) {
	if p.live == nil || e.RecordedClass != "" || e.Region == "" {
		return scale{}, liveNone
	}
	ratio := func(class config.StorageClass) (float64, liveAnswer) {
		table, _ := pricingfallback.StoragePriceErringHigh(class) // e.Class is a class the table models
		price, answer := p.live(class, e.Region)
		switch {
		case answer != livePriced:
			return 0, answer
		// table > 0 guards the division: the table prices every class above 0.
		case !(price > 0) || table <= 0:
			return 0, liveNone
		}
		return price / table, livePriced
	}
	storage, answer := ratio(e.Class)
	if answer != livePriced {
		return scale{}, answer
	}
	s := scale{storage: storage, standard: 1, monitoring: 1, requests: 1, source: RateLive}
	if hasStandardOverhead(e.Class) {
		if s.standard, answer = ratio(config.StorageClassStandard); answer != livePriced {
			return scale{}, answer
		}
	}
	return s, livePriced
}

// regionalPremiums is, for each class, as far over the table's (us-east-1's)
// storage price the ledger's evidence raises a storage price in a region the
// Price List doesn't price at adoption (regional): a bound on what any
// region charges for the class, so one entry priced wrongly can't price
// every adoption in its region and class many times over, for good (the
// #1768 review, round 4: an entry priced ×50 made a record accrue ×28 its
// cost a year).
//
// Each is the highest storage premium over us-east-1 of any region for the
// class, ×1.1 for headroom, then rounded up to two decimals. The figures
// come from the live AWS Price List on 2026-12-07 (UTC), in the #1768
// review's round 6: the first tier, for 36 USD-priced regions. The dearest
// region was sa-east-1 for every class:
//   - STANDARD ×1.761 (0.0405 against 0.023);
//   - STANDARD_IA ×1.768 (0.0221 against 0.0125);
//   - ONEZONE_IA ×1.770 (0.0177 against 0.01);
//   - GLACIER_IR ×2.075 (0.0083 against 0.004);
//   - GLACIER ×2.125 (0.00765 against 0.0036);
//   - DEEP_ARCHIVE ×3.232 (0.0032 against 0.00099; its storage product,
//     TimedStorage-GDA-ByteHrs, not the staging one);
//   - INTELLIGENT_TIERING's frequent tier ×1.761 (0.0405 against 0.023);
//   - REDUCED_REDUNDANCY ×1.358 (0.0326 against 0.024).
//
// EXPRESS_ONEZONE, which the table prices for an old record that names it,
// was measured on the same day, in round 8, for the 19 regions that price it
// (TimedStorage-XZ-ByteHrs, the first tier): sa-east-1 again, 0.194 against
// 0.11, ×1.7636, and ×1.1 that is 1.93996, so the same 1.94 as STANDARD's.
//
// A region added since, or a price raised since, can be dearer than these.
// An adoption there with no Price List answer then errs low by that region's
// excess over its class's figure, and only where the record's own cost over
// the table's is lower too.
var regionalPremiums = map[config.StorageClass]float64{
	config.StorageClassStandard:           1.94,
	config.StorageClassStandardIA:         1.95,
	config.StorageClassOneZoneIA:          1.95,
	config.StorageClassGlacierIR:          2.29,
	config.StorageClassGlacier:            2.34,
	config.StorageClassDeepArchive:        3.56,
	config.StorageClassIntelligentTiering: 1.94,
	"REDUCED_REDUNDANCY":                  1.50,
	"EXPRESS_ONEZONE":                     1.94,
}

// tablePremium is as far over the table's storage price the ledger's
// evidence raises a storage price in us-east-1, whose prices the table
// holds (raise): evidence above them is a price change since the table was
// verified, or an entry priced wrongly (the #1768 review, round 8: capped
// only at the record's cost over the table's, an entry priced ×50 raised
// GLACIER of 1 GiB in 1000 objects to ×6.88 the table's rate, and
// DEEP_ARCHIVE to ×30, for good). raise takes the lower of it and the
// record's cost over the table's, so it tightens that bound, never loosens
// it.
const tablePremium = 1.10

// maxRegionalPremium is class's figure in regionalPremiums, in any spelling
// of it an old record could name (upper or lower case, '-' for '_'), or the
// highest of them for a class it doesn't hold.
func maxRegionalPremium(class config.StorageClass) float64 {
	name := config.StorageClass(strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(string(class))), "-", "_"))
	if p, ok := regionalPremiums[name]; ok {
		return p
	}
	return slices.Max(slices.Collect(maps.Values(regionalPremiums)))
}

// regionalCeiling is as far the ledger's evidence raises e's storage price
// outside us-east-1: the lower of the ceilings (maxRegionalPremium) of the
// class its rate prices (the recorded one, for a class CargoShip doesn't
// model) and of the class its evidence is (e.Class: STANDARD for a class it
// doesn't model), so neither class's evidence goes beyond what either
// costs anywhere (the #1768 review, round 8).
func regionalCeiling(e *AccrualEntry) float64 {
	priced := config.StorageClass(cmp.Or(e.RecordedClass, string(e.Class)))
	return min(maxRegionalPremium(priced), maxRegionalPremium(e.Class))
}

// regional is the scale for e, outside us-east-1 (or of no region), when
// the Price List doesn't price its region and class. The table is
// us-east-1's, so its monthly prices take the region's from the ledger's
// evidence of it (prem): entries this build priced from the Price List in
// that region and class, and in STANDARD for the archive overhead, which are
// the region's prices, as far as regionalCeiling, and STANDARD's ceiling
// for the overhead. With no evidence they are scaled by k, the record's cost
// over the table's (dearer), as far as those ceilings: k is the region's
// premium and its upload's requests together, and nothing tells how much is
// which, so it errs high, but no further than the dearest region charges
// for the class (#2266: a #1391 record, charged at Deep Archive's staging
// rate, has a k of up to 21, which its entry accrued every month, in every
// window). The monitoring fee is scaled as the storage is, as far as its
// ceiling. The requests are scaled by k, and the rest of the record's cost
// is booked once with them (floor), as in us-east-1, so no later month
// books it again. A record a release priced from the table itself (its
// credentials had no pricing:GetProducts) is k = 1, and with no evidence
// keeps the table's prices, below the region's. A storage price that isn't
// the table's is named so: RateRegional.
func regional(e *AccrualEntry, prem premiums, k float64) scale {
	ceiling, standard := regionalCeiling(e), maxRegionalPremium(config.StorageClassStandard)
	s := scale{storage: min(k, ceiling), standard: min(k, standard), monitoring: min(k, ceiling), requests: k}
	if ev := min(prem.of(e.Region, e.Class), ceiling); ev > 0 {
		s.storage = ev
	}
	if s.storage != 1 {
		s.source = RateRegional
	}
	if ev := min(prem.of(e.Region, config.StorageClassStandard), standard); hasStandardOverhead(e.Class) && ev > 0 {
		s.standard = ev
	}
	return s
}

// raise is s with e's storage price, and STANDARD's for the archive
// overhead, raised to the ledger's evidence of e's region (prem) where that
// is dearer, never lowered, and raised no further than the lower of k, the
// record's cost over the table's (dearer), and tablePremium. It prices a
// record in us-east-1, whose prices the table holds, so evidence above them
// is a price change since the table was verified, or an entry priced
// wrongly: one such entry would otherwise price every adoption in the
// region and class, for good. k bounds it because the record is the only
// evidence of what its own upload paid: a record priced as the table prices
// it (k = 1) keeps the table's prices. But k is mostly requests for objects
// beyond the count adoption assumes, which its first month books (floor),
// so k alone doesn't bound it: tablePremium does (the #1768 review, round
// 8). A storage price the evidence raised is named so: RateRegional.
func raise(s scale, e *AccrualEntry, prem premiums, k float64) scale {
	most := min(k, tablePremium)
	if ev := min(prem.of(e.Region, e.Class), max(s.storage, most)); ev > s.storage {
		s.storage, s.source = ev, RateRegional
	}
	if hasStandardOverhead(e.Class) {
		s.standard = max(s.standard, min(prem.of(e.Region, config.StorageClassStandard), max(s.standard, most)))
	}
	return s
}

// floor raises what e books in its first month to at least recorded, what
// its record cost at list prices, when that is more: both a flat month
// (firstMonth) and its first calendar span (firstSpan), from its start to a
// calendar month on. It books the rest of recorded over the lesser of the
// two. Storage accrues by calendar day, as S3 bills it, so the span holds
// less than a month of storage from a month shorter than the next, and more
// from one longer: about 5% from mid-month (02-15, 01-15), and up to about
// 10% toward the month's end (02-28, 01-28 to 01-31). Floored against the flat
// month alone, the span booked less than the record from 02-15 (#2455);
// against the span alone, an entry from a long month booked less over its
// life than v0.53.0 booked for it (the #2456 review), and a budget must not
// count less for a long month. So the span books exactly the record's cost
// from a short month, and a little more from a long one, as it did, and no
// entry books less over its life than before. The rest is booked once, at the
// upload, as requests (OneTime), so no later month books it again: under the
// contract's request discounts, or at list where the PUT price is overridden
// (the user's price is for the requests adoption counts, and nothing tells
// what the rest is), erring high. Parts take the PUT's discounts, and no
// override (pricelist's overrideKey has none for them), so the PUT's rate is
// the rest's.
func (p accrualPricer) floor(e *AccrualEntry, recorded float64) {
	rest := recorded - min(e.firstMonth(), e.firstSpan())
	if !(rest > 0) {
		return
	}
	priced := config.StorageClass(cmp.Or(e.RecordedClass, string(e.Class)))
	put := p.contract.Rate(priced, pricingfallback.ComponentRequests, "PUT", rest)
	net := put.Net
	if put.Override {
		net = rest
	}
	e.OneTime = e.OneTime.Plus(pricelist.NewAmount(rest, net))
}

// regionClass is a region's storage class.
type regionClass struct {
	region string
	class  config.StorageClass
}

// premiums is how far above the fallback table's storage price each
// region's class is priced, as observedPremiums finds it.
type premiums map[regionClass]float64

// observedPremiums is how far above the table's storage prices the
// ledger's entries show each region's classes: for each region and class,
// the most any entry this build recorded there (AccrualFromRecord), priced
// from the AWS Price List (RateLive), is priced at, list over the table's.
func observedPremiums(entries []AccrualEntry) premiums {
	out := premiums{}
	for _, e := range entries {
		if e.Origin != AccrualFromRecord || e.Rate.Source != RateLive || e.RecordedClass != "" {
			continue
		}
		// e.Class is a class the table models, and table > 0 guards the
		// division: the table prices every class above 0.
		table, _ := pricingfallback.StoragePriceErringHigh(e.Class)
		if table <= 0 {
			continue
		}
		k := regionClass{region: e.Region, class: e.Class}
		out[k] = max(out[k], e.Rate.List/table)
	}
	return out
}

// of is the premium of class in region, or 0 when the ledger shows none.
func (p premiums) of(region string, class config.StorageClass) float64 {
	return p[regionClass{region: region, class: class}]
}

// recordedList is r's cost at list prices in USD, or 0 when it isn't in USD.
func recordedList(r CostRecord) float64 {
	if r.Currency != "" && !strings.EqualFold(r.Currency, "USD") {
		return 0
	}
	return max(r.Amount().ListCost, 0)
}

// carriedEntry is the entry for residual, legacy records of project trimmed
// into carried totals c (seen, as adoption sees them) that no entry stands
// for, carried since prev, the totals adoption saw before, which held peak
// at most. It errs high (§2.4): STANDARD, the dearest class CargoShip
// uploads to, on the records' raw bytes, all of it from the first carried
// record's time, as one object a record. The totals keep no region, so it
// is priced as a record of none is (regional, with no evidence, which is a
// region's), with k as much as the carried records were recorded dearer
// than that (carriedFloor): its storage price scaled by k as far as
// STANDARD's ceiling, its requests by k, and the rest of its share of their
// cost (k times its first month at the table's prices) booked once, in its
// first month (floor). k is mostly requests for objects the totals don't
// count, which no later month books again (#2278: every price scaled by k,
// uncapped, records of many small objects accrued ×20 STANDARD's price
// every month). Its id is the project's and the totals it was made
// between, so every writer makes the same one.
func (p accrualPricer) carriedEntry(project string, c CarriedTotals, prev, peak, seen AccrualSeen, residual recordCount, now time.Time) AccrualEntry {
	sum := sha256.Sum256([]byte("carried\x00" + project + "\x00" + seenKey(prev) + "\x00" + seenKey(peak) + "\x00" + seenKey(seen)))
	start := seen.First
	e := AccrualEntry{
		ID:         hex.EncodeToString(sum[:16]),
		Project:    project,
		UploadID:   CarriedForwardKey,
		Class:      config.StorageClassStandard,
		RawBytes:   residual.bytes,
		Objects:    int64(residual.records),
		Start:      start,
		AccrueFrom: start,
		Origin:     AccrualCarried,
	}
	k := p.carriedFloor(c, now)
	p.price(&e, even(1), now)
	share := k * e.firstMonth()
	p.price(&e, regional(&e, nil, k), now)
	p.floor(&e, share)
	return e
}

// seenKey is s as part of a carried entry's id.
func seenKey(s AccrualSeen) string {
	return strconv.Itoa(s.Records) + "/" + strconv.FormatInt(s.Bytes, 10) + "/" +
		s.First.UTC().Format(time.RFC3339Nano) + "/" + s.Last.UTC().Format(time.RFC3339Nano)
}

// carriedFloor is how much dearer c's records were recorded, at list prices,
// than a carried entry for all of them books in its first month, or 1 when
// they weren't. The totals keep no region, class or object count, so it is
// one figure for all of them.
func (p accrualPricer) carriedFloor(c CarriedTotals, now time.Time) float64 {
	all := AccrualEntry{Class: config.StorageClassStandard, RawBytes: carriedBytes(c), Objects: int64(max(c.Records, 0))}
	p.price(&all, even(1), now)
	return dearer(&all, c.Cost+c.DiscountApplied)
}

// recapCarried is l with each carried entry v0.52.x stored above its
// ceiling re-priced to it from now on (#2280). v0.52.0 to v0.52.2 scaled
// every price of a carried entry by k, with no ceiling (#2278), and nothing
// re-priced it: `budget reconcile` skips a carried entry, which stands for
// no upload's data, and `budget entry` refuses one. carriedEntry prices a
// new one at most at the ceiling, since v0.53.0; this caps a stored one so,
// with a re-pricing at now (carriedRecap), which changes nothing before it
// (atRates): what the entry accrued before now, settled into the digest or
// not, is unchanged. Its rate and its one-time cost are kept. A carried
// entry is re-priced once: one that has a re-pricing has been. l is changed
// in place (adoptLegacy's clone).
func (p accrualPricer) recapCarried(l AccrualLedger, now time.Time) AccrualLedger {
	for i := range l.Entries {
		if r, ok := p.carriedRecap(&l.Entries[i], now); ok {
			l.Entries[i].Repricings = []AccrualRepricing{r} // it had none
		}
	}
	return l
}

// carriedRecap is the re-pricing that caps carried entry e at its ceiling
// from now on, and whether e takes one (recapCarried): a carried entry with
// no re-pricing, open at now and started before it, priced as v0.52.x
// priced one (pricedUncapped), above the ceiling. It is the stored rate at
// the ceiling's list price (cappedRate). Its id is salted with the saving
// process's (recapSalt), so two writers' re-pricings of one entry at one
// time differ, and each process can tell its own (accrualBook.recapIDs).
func (p accrualPricer) carriedRecap(e *AccrualEntry, now time.Time) (AccrualRepricing, bool) {
	if e.Origin != AccrualCarried || e.Provisional != nil || len(e.Repricings) > 0 || !now.After(e.Start) {
		return AccrualRepricing{}, false
	}
	if end, closed := e.ClosedAt(); closed && !now.Before(end) {
		return AccrualRepricing{}, false
	}
	ceiling, _ := p.rate(e.Class, e.RecordedClass, now, regional(e, nil, math.Inf(1)))
	if !(e.Rate.List > ceiling.List*(1+1e-9)) || !p.pricedUncapped(e, now) {
		return AccrualRepricing{}, false
	}
	at := now.UTC()
	sum := sha256.Sum256([]byte("carried-ceiling\x00" + e.ID + "\x00" + at.Format(time.RFC3339Nano) + "\x00" + p.recapSalt))
	return AccrualRepricing{ID: hex.EncodeToString(sum[:16]), At: at, Rate: cappedRate(e.Rate, ceiling.List, now)}, true
}

// pricedUncapped reports whether carried entry e was priced as v0.52.x
// priced one: every price the table's scaled by one k, storage and requests
// alike, and nothing booked once beyond its requests (scaledTo, #2278). It
// is the trigger's marker, so a later lowering of the table's STANDARD
// price or of its ceiling (regionalPremiums) doesn't re-price an entry
// v0.53.0 and later priced (the #2427 review, N1). Those price the
// storage of an entry whose carried k is past the ceiling at the ceiling,
// and its requests at k, which is more, so no one k prices both; and floor
// books the rest of the carried cost once, beyond its requests: at least k
// less the ceiling times a month of the table's storage, as it takes the
// lesser of a flat month and the first calendar span (#2455; the #2456
// review: against the span alone, an entry from a long month whose k was
// within about 5% of the ceiling, or up to 10% toward the end of January,
// booked nothing once). One within the ceiling is priced by one k as v0.52.x's
// is, and isn't above the ceiling the trigger checks unless the ceiling is
// lowered under it, when capping it there is what the cap means. The
// table's prices are v0.52.x's (its STANDARD storage, PUT and part prices,
// and RequestsToUpload), which TestPricedUncapped_TheTableIsV052xs pins: if
// one changed, an entry v0.52.x stored would stop matching, and accrue
// above its ceiling for good with nothing said, so a change to any of them
// fails that test before it can stop this marker matching v0.52.x's
// entries (the #2427 review, N-b).
func (p accrualPricer) pricedUncapped(e *AccrualEntry, now time.Time) bool {
	table := *e
	p.price(&table, even(1), now)
	if table.Rate.List <= 0 || table.OneTime.ListCost <= 0 {
		return false
	}
	storage, requests := e.Rate.List/table.Rate.List, e.OneTime.ListCost/table.OneTime.ListCost
	return math.Abs(storage-requests) <= 1e-6*storage
}

// cappedRate is stored, an uncapped carried entry's rate, at list price
// list, the ceiling's, from now (#2280). Its other prices are scaled as its
// storage list price is, so the contract it was priced under is kept (P11),
// and no price rises: a host whose contract has a lesser discount, or no
// override, prices nothing of it (the #2427 review, I1). An override's net
// price wasn't scaled by k, so it is kept, and named so (RateCustom).
func cappedRate(stored AccrualRate, list float64, now time.Time) AccrualRate {
	ratio := list / stored.List
	r := stored
	r.Discounts = slices.Clone(stored.Discounts)
	r.List, r.PricedAt, r.VerifiedOn = list, now.UTC(), pricingfallback.VerifiedOn
	r.StandardList *= ratio
	r.MonitoringList *= ratio
	if stored.Source == RateCustom {
		return r
	}
	r.Net = min(stored.Net, stored.Net*ratio)
	r.StandardNet = min(stored.StandardNet, stored.StandardNet*ratio)
	r.MonitoringNet = min(stored.MonitoringNet, stored.MonitoringNet*ratio)
	r.Source = RateRegional
	return r
}

// noteRecapsLocked notes, once, each carried entry of written, which a save
// wrote, re-priced to its ceiling by a re-pricing this process made (in
// b.recapIDs, which a save adds each to as it makes it): the project, and
// the entry's storage price at list and net before and from the re-pricing
// on. An id is taken from b.recapIDs once noted, so a later save of this
// process, such as a ghostship agent's next cycle's, says nothing (the
// #2427 review, T1). b.recapIDs is this process's, kept across a save's
// attempts, so a re-pricing an attempt's write stored before a later
// shard's conflict is noted by the attempt that succeeds (the #2427
// review, I2). One a failed save left in the store is noted only if a
// later save of this process writes it: a command that saves once, such as
// an upload, exits saying nothing of it, and no read warns of it
// (warnPendingRecapsLocked), as the store holds the re-pricing (N-d). The
// caller holds b.mu.
func (b *accrualBook) noteRecapsLocked(written AccrualLedger) {
	if len(b.recapIDs) == 0 {
		return
	}
	table, _ := pricingfallback.StoragePriceErringHigh(config.StorageClassStandard)
	for _, e := range written.Entries {
		if e.Origin != AccrualCarried || len(e.Repricings) == 0 || !b.recapIDs[e.Repricings[0].ID] {
			continue
		}
		r := e.Repricings[0]
		delete(b.recapIDs, r.ID)
		if b.logger != nil {
			b.logger.Info(fmt.Sprintf(noteAccrualRecap, e.Project, formatRate(e.Rate.List), formatRate(e.Rate.Net), e.Rate.List/table,
				formatRate(r.Rate.List), formatRate(r.Rate.Net), r.Rate.List/table, r.At.UTC().Format(time.RFC3339)))
		}
	}
}

// warnPendingRecapsLocked warns, once a process, of each carried entry of
// l, a read of the store, that view, its adoption (refreshLocked), re-prices
// to its ceiling (recapCarried): the next save writes that re-pricing, and
// with it the ledger in format 2, which v0.53.0 and earlier refuse. So a
// command that only reads the store, such as `budget status`, tells an
// operator whether it holds such an entry before any machine that shares
// it is upgraded (the #2427 review, N4). With no store there is nothing to
// save. The caller holds b.mu.
func (b *accrualBook) warnPendingRecapsLocked(l, view AccrualLedger) {
	if b.store == nil || b.logger == nil {
		return
	}
	stored := make(map[string]bool, len(l.Entries))
	for _, e := range l.Entries {
		if e.Origin == AccrualCarried && len(e.Repricings) == 0 {
			stored[e.ID] = true
		}
	}
	table, _ := pricingfallback.StoragePriceErringHigh(config.StorageClassStandard)
	for _, e := range view.Entries {
		if e.Origin != AccrualCarried || len(e.Repricings) == 0 || !stored[e.ID] || b.recapsWarned[e.ID] {
			continue
		}
		if b.recapsWarned == nil {
			b.recapsWarned = make(map[string]bool)
		}
		b.recapsWarned[e.ID] = true
		r := e.Repricings[0].Rate
		b.logger.Warn(fmt.Sprintf(warnAccrualRecapPending, e.Project, formatRate(e.Rate.List), formatRate(e.Rate.Net), e.Rate.List/table,
			formatRate(r.List), formatRate(r.Net), r.List/table))
	}
}

// trackRecapsLocked adds to b.recapIDs the re-pricing of each carried entry
// of after, an attempt's adoption of before, that before doesn't hold: the
// ones this process made (recapCarried). The caller holds b.mu.
func (b *accrualBook) trackRecapsLocked(before, after AccrualLedger) {
	had := make(map[string]bool, len(before.Entries))
	for _, e := range before.Entries {
		if e.Origin == AccrualCarried && len(e.Repricings) > 0 {
			had[e.ID] = true
		}
	}
	for _, e := range after.Entries {
		if e.Origin == AccrualCarried && len(e.Repricings) > 0 && !had[e.ID] {
			if b.recapIDs == nil {
				b.recapIDs = make(map[string]bool)
			}
			b.recapIDs[e.Repricings[0].ID] = true
		}
	}
}

// savePricerLocked is the pricer a save's adoption takes: b's, with live
// prices under ctx and this process's salt for a carried entry's
// re-pricing (recapSalt), made at its first save. The caller holds b.mu.
func (b *accrualBook) savePricerLocked(ctx context.Context) accrualPricer {
	if b.recapSalt == "" {
		var salt [8]byte
		_, _ = rand.Read(salt[:]) // crypto/rand.Read doesn't fail (Go 1.24)
		b.recapSalt = hex.EncodeToString(salt[:])
	}
	pricer := b.pricer
	pricer.live = b.lookup.at(ctx)
	pricer.recapSalt = b.recapSalt
	return pricer
}

// formatRate is a price per GB-month, in USD, as a note gives it.
func formatRate(usd float64) string {
	return "$" + strconv.FormatFloat(usd, 'g', 4, 64)
}

// recordedEntry is the entry for record r, which this build recorded,
// priced from estimate as the record was (P11): its rates, its object count
// when it was given, and its requests. ok is false when the estimate can't
// make a valid one, which is an error; the next load adopts the record
// instead.
func recordedEntry(r CostRecord, estimate *CostEstimate) (AccrualEntry, error) {
	if estimate == nil {
		return AccrualEntry{}, errors.New("no estimate to price it from")
	}
	e := NewAccrualEntry(r, estimate.knownObjects(), AccrualRate{}, estimate.RequestCostListNet, AccrualFromRecord)
	e.Rate = estimate.accrualRate(e.Class)
	if s := estimate.small; s != nil { // #2198: priced per object, as it accrues
		small := *s
		e.Small = &small
	}
	return e, e.Validate()
}

// knownObjects is the object count est was given, 0 when it assumed one
// (ObjectsAssumed), as an entry records it.
func (est *CostEstimate) knownObjects() int64 {
	if est.ObjectsAssumed {
		return 0
	}
	return est.Objects
}

// accrualRate is the rate an entry of est's upload in class accrues at: the
// prices est priced its storage at (P11), and, for INTELLIGENT_TIERING, its
// monitoring fee.
func (est *CostEstimate) accrualRate(class config.StorageClass) AccrualRate {
	rates := est.rates
	rate := AccrualRate{
		List: rates.storage.List, Net: rates.storage.Net,
		StandardList: rates.standard.List, StandardNet: rates.standard.Net,
		Source:     rates.source,
		PricedAt:   est.EstimatedAt.UTC(),
		VerifiedOn: est.FallbackVerifiedOn,
		Discounts:  slices.Clone(est.DiscountsApplied),
	}
	if pricingfallback.MonitoringCost(class, 1, 1<<20) > 0 {
		rate.MonitoringList, rate.MonitoringNet = rates.monitoring.List, rates.monitoring.Net
	}
	return rate
}

// carriedBytes is the raw bytes of c's records: SizeBytes, or SizeGB for
// records that have only that, whichever is more.
func carriedBytes(c CarriedTotals) int64 {
	return max(c.SizeBytes, int64(math.Round(c.SizeGB*(1<<30))))
}

// clone is a copy of l that shares nothing with it.
func (l AccrualLedger) clone() AccrualLedger {
	out := AccrualLedger{Entries: make([]AccrualEntry, len(l.Entries)), GlobalPeriod: clonePeriod(l.GlobalPeriod), Sightings: slices.Clone(l.Sightings),
		Reattributing: slices.Clone(l.Reattributing), Closing: slices.Clone(l.Closing)}
	for i, e := range l.Entries {
		e.Closes = slices.Clone(e.Closes)
		e.Rate.Discounts = slices.Clone(e.Rate.Discounts)
		e.Repricings = cloneRepricings(e.Repricings)
		out.Entries[i] = e
	}
	if l.Digests != nil {
		out.Digests = make(map[string]AccrualDigest, len(l.Digests))
		for p, d := range l.Digests {
			out.Digests[p] = d.clone()
		}
	}
	return out
}

// adoptLegacy returns l with the legacy ledger legacy adopted (§2.4), at now:
//   - each provisional adoption l holds is re-priced where the Price List
//     now prices its region and class (reprice), when p asks it (a save's);
//   - each record with no entry, and none its project's digest dropped, gets
//     one (adoptedEntry): provisional where the Price List didn't answer;
//   - an entry whose record is back in the legacy ledger is marked as there
//     (Left cleared);
//   - each project's records that have left the legacy ledger since adoption
//     last looked are marked as carried or gone, and the records carried
//     since that no entry stands for get a carried entry (leftLedger).
//
// legacy must have been read after l (the file's doc says why): a record of
// one of l's entries that legacy doesn't hold has then left the legacy
// ledger.
//
// It returns the ids of the records it couldn't adopt: only a hand edit
// makes one (no time, or a negative size).
func adoptLegacy(l AccrualLedger, legacy LedgerState, p accrualPricer, now time.Time) (AccrualLedger, []string) {
	out := l.clone()
	have := make(map[string]bool, len(out.Entries))
	for _, e := range out.Entries {
		have[e.ID] = true
	}
	prem := observedPremiums(out.Entries)
	if p.live != nil {
		for i := range out.Entries {
			if out.Entries[i].Provisional != nil {
				out = p.reprice(out, i, prem, now)
			}
		}
	}
	inLedger := make(map[string]bool, len(legacy.Records))
	var skipped []string
	for _, r := range legacy.Records {
		id := AccrualID(r)
		inLedger[id] = true
		if have[id] || out.Digests[r.ProjectID].dropped(id) {
			continue
		}
		e := p.adoptedEntry(r, prem, now)
		if e.Validate() != nil {
			skipped = append(skipped, id)
			continue
		}
		out.Entries = append(out.Entries, e)
		have[id] = true
	}
	for i := range out.Entries {
		if inLedger[out.Entries[i].ID] {
			out.Entries[i].Left = "" // back, if it had left
		}
	}

	projects := map[string]bool{}
	for project := range legacy.Carried {
		projects[project] = true
	}
	for project, d := range out.Digests {
		if d.Carried != (AccrualSeen{}) || len(d.Dropped) > 0 {
			projects[project] = true
		}
	}
	for _, e := range out.Entries {
		if e.standsForARecord() && e.Left == "" && !inLedger[e.ID] {
			projects[e.Project] = true
		}
	}
	for _, project := range slices.Sorted(maps.Keys(projects)) {
		out = p.leftLedger(out, project, legacy.Carried[project], inLedger, now)
	}
	return p.recapCarried(out, now), skipped
}

// leftLedger returns l with project's records that have left the legacy
// ledger since adoption last looked accounted for, at now. c is the
// project's carried totals now, and inLedger holds the ids of the records
// the legacy ledger holds.
//
// The totals now (seen) are the digest's (Carried, which held peak at most)
// grown, rolled back, or started again (AccrualSeen.restarts):
//   - Grown: the records carried since Carried are new to it. Up to peak,
//     after a rollback (a backup of the store restored), they are carried
//     again; beyond peak, they are carried beyond.
//   - Started again (a release before v0.47.0, or v0.14.0, saved, dropping
//     the totals, or v0.14.0 brought back records others trimmed, and its
//     own cap dropped the oldest): every record they carry is new to them,
//     and so is every record whose entry was marked as carried into the
//     totals before, now gone.
//
// Each entry, kept or dropped, whose record has left and that isn't marked
// as carried into these totals is a leaver. Oldest first, a leaver the
// totals could carry (AccrualSeen.spans) is marked as carried while any
// record carried since has no leaver: one carried again first, where peak
// could carry it, then one carried beyond, then one carried again into a
// slot of peak's another record left vacant. Every other leaver is marked as
// gone: it still stands for its record, which the totals don't count. The
// count matched is the same in any order; the order decides only which
// kind's bytes a leaver is taken from, each kept at least 0, so the carried
// entry errs high when a leaver is larger than what it is matched to. The
// records carried since that no leaver stands for get a carried entry, which
// errs high when one of them is a record brought back and trimmed again
// that no adoption saw back. A restore no adoption saw, then trims none saw,
// can lose records with no entry carried meanwhile: the totals are then no
// more than Carried, so nothing is carried since. A dropped leaver is pruned
// from the digest, as no adoption can find its record again. The digest's
// Carried is then seen, which the ledger stands for every record of, and
// CarriedPeak the most the totals held since they started.
func (p accrualPricer) leftLedger(l AccrualLedger, project string, c CarriedTotals, inLedger map[string]bool, now time.Time) AccrualLedger {
	was, had := l.Digests[project]
	prev, peak, seen := was.Carried, was.peak(), seenOf(c)
	restart := seen.restarts(peak)
	beyond := seen.less(peak) // carried beyond the most the totals held
	var again recordCount     // carried again, up to it, after a rollback
	if restart {
		beyond = recordCount{records: seen.Records, bytes: seen.Bytes}
	} else {
		since := seen.less(prev) // peak holds prev, so since holds beyond
		again = recordCount{records: since.records - beyond.records, bytes: since.bytes - beyond.bytes}
	}

	type leaver struct {
		start time.Time
		id    string
		bytes int64
		entry int // its index in l.Entries; -1 for a dropped one
	}
	var leavers []leaver
	for i, e := range l.Entries {
		if e.Project != project || !e.standsForARecord() || inLedger[e.ID] {
			continue
		}
		if e.Left == "" || restart && e.Left == AccrualLeftCarried {
			leavers = append(leavers, leaver{start: e.recordedAt().UTC(), id: e.ID, bytes: e.RawBytes, entry: i}) // its record's time (#2199)
		}
	}
	d := was.clone()
	d.Dropped = nil
	for _, x := range was.Dropped {
		if (x.Origin == AccrualFromRecord || x.Origin == AccrualAdopted) && !inLedger[x.ID] {
			leavers = append(leavers, leaver{start: x.Start.UTC(), id: x.ID, bytes: x.RawBytes, entry: -1})
			continue
		}
		d.Dropped = append(d.Dropped, x)
	}
	slices.SortFunc(leavers, func(a, b leaver) int { return cmp.Or(a.start.Compare(b.start), strings.Compare(a.id, b.id)) })

	var counted recordCount
	for _, x := range leavers {
		left := AccrualLeftGone
		switch {
		case !seen.spans(x.start):
		case again.records > 0 && peak.spans(x.start):
			left, again = AccrualLeftCarried, again.minus(x.bytes)
		case counted.records < beyond.records:
			left, counted = AccrualLeftCarried, counted.plus(x.bytes)
		case again.records > 0: // a slot of peak's another record left vacant
			left, again = AccrualLeftCarried, again.minus(x.bytes)
		}
		if x.entry >= 0 {
			l.Entries[x.entry].Left = left
		}
	}
	residual := recordCount{
		records: beyond.records - counted.records + again.records,
		bytes:   max(beyond.bytes-counted.bytes, 0) + max(again.bytes, 0),
	}
	if residual.records > 0 {
		l.Entries = append(l.Entries, p.carriedEntry(project, c, prev, peak, seen, residual, now))
	}
	most := seen
	if !restart {
		most = peak.widen(seen)
	}
	d.Carried, d.CarriedPeak = seen, AccrualSeen{}
	if most != seen {
		d.CarriedPeak = most
	}
	if had || d.Carried != was.Carried || d.CarriedPeak != was.CarriedPeak || len(d.Dropped) != len(was.Dropped) {
		if l.Digests == nil {
			l.Digests = map[string]AccrualDigest{}
		}
		l.Digests[project] = d
	}
	return l
}

// applyOwnEntries returns fresh, a fresh read of the ledger, with own, the
// entries this process recorded and hasn't saved, applied, and legacy the
// legacy ledger read after fresh: an entry fresh doesn't have is added; one
// it has is merged into its copy (mergeEntry), so an entry written with its
// record takes over an adoption of the record; and one its project's digest
// dropped is left out, since the digest holds its accrual. An entry that
// takes over an adoption replaces the adoption's prices from its Start: the
// stretch settled at them is re-priced in the digest (refold), as if the
// entry had been saved with its record (the #1768 review, round 8: the
// digest kept a provisional adoption's prices, 10 GiB of sa-east-1 STANDARD
// a year +0.0484 off). One whose adoption the digest dropped (closed and
// settled) keeps the adoption's.
//
// So is one whose record has left the legacy ledger (legacy doesn't hold it)
// into the carried totals adoption has seen (the most they held), when fresh
// doesn't have it: a carried entry already stands for it. One whose record
// left any other way is added, and adoption then marks it.
func applyOwnEntries(fresh AccrualLedger, own []AccrualEntry, legacy LedgerState) (AccrualLedger, error) {
	out := fresh.clone()
	at := make(map[string]int, len(out.Entries))
	for i, e := range out.Entries {
		at[e.ID] = i
	}
	inLedger := make(map[string]bool, len(legacy.Records))
	for _, r := range legacy.Records {
		inLedger[AccrualID(r)] = true
	}
	for _, e := range own {
		if i, ok := at[e.ID]; ok {
			was := out.Entries[i]
			merged, err := mergeEntry(was, e)
			if err != nil {
				return AccrualLedger{}, err
			}
			out.Entries[i] = merged
			// #3011 review, round 2: and from merged's start, a record's
			// own entry's, when that is before the adoption's, which
			// settlement folded from the record's time.
			if d, ok := out.Digests[was.Project]; ok && (!pricedAlike(was, merged) || merged.Start.Before(was.Start)) {
				out.Digests[was.Project] = refold(d, was, was.startedAs(merged).pricedAs(merged))
			}
			continue
		}
		d := out.Digests[e.Project]
		if d.dropped(e.ID) || !inLedger[e.ID] && d.peak().spans(e.recordedAt().UTC()) {
			continue
		}
		at[e.ID] = len(out.Entries)
		out.Entries = append(out.Entries, e)
	}
	return out, nil
}

// liveLookup is where a save's adoption takes live storage prices from:
// class's price in region from the AWS Price List, asked under ctx, and what
// it answered (PricingManager.liveStoragePrice), as an upload's own entry is
// priced. A load's adoption takes none, so a command that only reads asks
// nothing (the #1768 review, round 4: each region and class could cost a
// load the Price List's timeout, every run). Once any lookup of the
// manager's, an upload's estimate's or an adoption's, has failed for a
// reason every other one shares (the Price List unreachable, or its
// credentials denied it), it asks nothing more until
// pricelist.FailureRetryAfter has passed since that failure: a save that
// can't reach the Price List costs no more lookups, and a long-running
// process asks again later, as getStoragePrice does.
type liveLookup func(ctx context.Context, class config.StorageClass, region string) (float64, liveAnswer)

// at is l under ctx, the save's context, as accrualPricer.live: the
// command's, which the agent's and a library caller's signal or deadline
// ends (the CLI's upload covers only its run with its signal handler, so a
// Ctrl-C during the save ends the process). Once ctx has ended, the lookup
// (PricingManager.liveStoragePrice) answers a price the Price List gave
// from its cache, and asks nothing: it answers liveLater for the rest, so a
// save cut short adopts provisionally what needs the Price List, and a
// later save re-prices it. nil, with no lookup, prices from the table
// alone.
func (l liveLookup) at(ctx context.Context) func(config.StorageClass, string) (float64, liveAnswer) {
	if l == nil {
		return nil
	}
	return func(class config.StorageClass, region string) (float64, liveAnswer) {
		return l(ctx, class, region)
	}
}

// errAccrualFromMirror refuses a save of the accrual ledger from a read the
// local mirror served (S3 couldn't be reached), of either ledger: it may be
// older than the store, so a save from it could adopt a record another
// writer has since counted, or write another store's entries.
var errAccrualFromMirror = errors.New("the budget store couldn't be reached, and was read from its local mirror, which may be stale, so the accrual ledger isn't saved from it")

// accrualBook is a Manager's accrual ledger: the store's, the entries of the
// uploads this process recorded and hasn't saved, and the view of them with
// the legacy ledger adopted.
type accrualBook struct {
	mu sync.Mutex

	// store is the ledger's store; nil for a budget store that keeps none (a
	// test's), and then the book is the view alone.
	store accrualStore
	// readLegacy reads the legacy ledger (the budget store's Load), for a
	// save to adopt; nil with no store.
	readLegacy func() (LedgerState, Token, error)
	// pricer prices adoption from the table, with no live prices: a load's,
	// and the view's. A save's adoption, which the store keeps, also takes
	// live prices, from lookup under the save's context.
	pricer accrualPricer
	lookup liveLookup
	logger *slog.Logger
	// wait backs off between save attempts; nil is a backoff that stops at
	// the store's context's end.
	wait func(attempt int)
	// clock is the time when the store gives none; nil is time.Now.
	clock func() time.Time
	// mono is a clock no step of this host's clock moves, which the time
	// since a read is taken by (storeClock, #3044 review, round 4): nil is
	// time.Now's monotonic reading, or, where a test set clock, clock.
	mono func() time.Time

	// stored is the ledger as last read from or written to the store.
	stored AccrualLedger
	// legacy is the legacy ledger the view adopts, read or written after
	// stored was read (adoptLegacy's precondition).
	legacy LedgerState
	// pending is the entries of the uploads this process recorded, not yet
	// saved: at most pendingCap (0 is maxPendingAccrual), the latest.
	pending    []AccrualEntry
	pendingCap int
	// view is stored with pending applied and the legacy ledger adopted.
	view AccrualLedger

	// mirror is whether the last read was the local mirror's, S3 being
	// unreachable: a view, which no save is made from.
	mirror bool
	// skew is the store's clock less this host's at the last read that gave
	// the store's time (S3's Date header), so the window that holds now is
	// the same on every host (storeNowLocked); zero before one.
	skew time.Duration
	// clocked is set when skew was measured from the store's own clock
	// (accrualRead.clocked), not a host's (#3044 review, round 3).
	clocked bool
	// readStore is the store's time at the last read that gave it by its
	// own clock (clocked), and readMono when that read ended, by mono
	// (#3044 review, round 4): the store's time since is readStore and the
	// time mono says has gone by (storeClock).
	readStore, readMono time.Time
	// here is when this process last recorded each upload, by project and
	// id and the location its record names, in UploadLocation's form, by
	// its monotonic clock (time.Now), which an UploadRecord of it gives
	// (UploadRecord.here, #3044 review, round 4). A read keeps it.
	here map[uploadKey]map[string]time.Time

	// problem is why the store's ledger couldn't be read, at the last read,
	// or nil (isAccrualProblem). While it is set the budget gate refuses an
	// upload a cost budget applies to (CheckWindowBudgets, #1475).
	problem error
	// warned is the last warning given, so a long-running process gives each
	// once.
	warned string
	// droppedPending is whether pending entries have been dropped, which is
	// warned of once.
	droppedPending bool
	// correctionsWarned is the ids of the pending entries that record what
	// their records don't, which warnCorrectionsLocked last warned of, so it
	// warns once of each (#2308).
	correctionsWarned map[string]bool
	// recapIDs is the ids of the re-pricings of carried entries to their
	// ceiling this process's saves made and haven't yet noted
	// (noteRecapsLocked, #2280), and recapSalt the salt of their ids
	// (savePricerLocked).
	recapIDs  map[string]bool
	recapSalt string
	// recapsWarned is the carried entries a read found the next save
	// re-prices to their ceiling, which warnPendingRecapsLocked warned of,
	// so it warns once of each.
	recapsWarned map[string]bool
}

// maxPendingAccrual is how many unsaved entries a book keeps: as many as the
// legacy ledger keeps records. A long-running process whose accrual saves
// keep failing (credentials denied accrual/*) would otherwise keep every
// upload's entry in memory. An entry dropped loses only how its upload was
// priced: its record is saved, and a later load adopts it.
const maxPendingAccrual = maxLedgerRecords

// now is the book's clock.
func (b *accrualBook) now() time.Time {
	if b.clock != nil {
		return b.clock().UTC()
	}
	return time.Now().UTC()
}

// read reads the store's ledger, before the legacy ledger it is to be
// adopted with is read (loadFrom). It holds b.mu, as a save does, since an
// S3 store keeps what its last read read.
func (b *accrualBook) read() (accrualRead, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.store == nil {
		return accrualRead{}, nil
	}
	return b.store.loadAccrual()
}

// loadFrom makes the view from r, a read of the store's ledger (or err, why
// it couldn't be read), with the legacy ledger legacy, read after it,
// adopted. A ledger that can't be read is warned of (warn), and the view is
// then the legacy ledger's adoption alone.
func (b *accrualBook) loadFrom(r accrualRead, err error, legacy LedgerState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.store != nil {
		if err != nil {
			b.problem, b.stored, b.mirror = err, AccrualLedger{}, false
			b.warn(err, warnAccrualUnread)
		} else {
			b.problem, b.stored, b.mirror = nil, r.ledger, r.mirror
			if !r.now.IsZero() {
				b.skew, b.clocked = r.now.Sub(now), r.clocked
				b.readStore, b.readMono = r.now, b.monoNow()
				now = r.now
			}
		}
	}
	b.legacy = legacy
	b.refreshLocked(now)
}

// refresh makes the view again, with no read: after a save of the legacy
// ledger, legacy.
func (b *accrualBook) refresh(legacy LedgerState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.legacy = legacy
	b.refreshLocked(b.now())
}

func (b *accrualBook) refreshLocked(now time.Time) {
	l, err := applyOwnEntries(b.stored, b.pending, b.legacy)
	if err != nil {
		b.warn(fmt.Errorf("this process's accrual entries don't merge with the store's, so they're left out of the view: %w", err), warnAccrualPartial)
		l = b.stored.clone()
	}
	view, skipped := adoptLegacy(l, b.legacy, b.pricer, now)
	b.warnPendingRecapsLocked(l, view)
	if len(skipped) > 0 {
		b.warn(fmt.Errorf("%d legacy records have no time or a negative size, so they aren't adopted into the accrual ledger (only a hand edit makes one): %v", len(skipped), skipped),
			warnAccrualPartial)
	}
	b.view = view
}

// record adds the entries of an upload this process recorded, to be saved
// after its records. Past maxPendingAccrual, the oldest are dropped, with a
// warning, once.
func (b *accrualBook) record(entries ...AccrualEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = append(b.pending, entries...)
	if n := len(b.pending) - cmp.Or(b.pendingCap, maxPendingAccrual); n > 0 {
		b.pending = slices.Delete(b.pending, 0, n)
		if !b.droppedPending {
			b.droppedPending = true
			b.logger.Warn("budget store: the accrual ledger hasn't been saved for many uploads, so this process keeps only the latest entries; the uploads' records are saved, and a later load adopts the rest at the table's prices",
				"kept", len(b.pending))
		}
	}
}

// save writes the ledger, after a save of the legacy ledger: first is a read
// of the store's ledger made before that save (readErr, why it couldn't be
// made), and saved the legacy ledger the save wrote, nil when it had nothing
// to write. Each attempt applies this process's pending entries to a read of
// the store's ledger, adopts a read of the legacy ledger made after it
// (adoptLegacy's precondition), and settles the past when the read gives the
// store's time (S3's Date header; a local store's clock). The first attempt
// adopts saved, read from the store after first by the save that wrote it;
// with nothing saved, or after a conflict, an attempt reads both again, the
// store's ledger first. A ledger that can't be read is never written, and
// nor is one read, or a legacy ledger read, from the local mirror
// (errAccrualFromMirror). A save that fails is warned of (warn) and
// returned, and the pending entries are kept for the next save; their
// records are saved, and a later load adopts them meanwhile. Its adoption,
// which the store keeps, takes live prices (b.lookup) under ctx: it adopts a
// record the Price List doesn't answer for provisionally (liveLater), and
// re-prices a provisional one the Price List now prices (reprice).
func (b *accrualBook) save(ctx context.Context, first accrualRead, readErr error, saved *LedgerState) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.store == nil {
		b.stored, b.pending = applyOrKeep(b.stored, b.pending, b.legacy), nil
		b.refreshLocked(b.now())
		return nil
	}
	if readErr != nil {
		return b.failed(readErr)
	}
	pricer := b.savePricerLocked(ctx)
	var regionless int // the records the save adopts at their region's bound (#2266)
	written, err := saveAccrualMerged(b.store, &first, func(r accrualRead, attempt int) (AccrualLedger, error) {
		if r.mirror {
			return AccrualLedger{}, errAccrualFromMirror
		}
		var legacy LedgerState
		if attempt == 0 && saved != nil {
			legacy = *saved
		} else {
			fresh, tok, err := b.readLegacy()
			switch {
			case err != nil:
				return AccrualLedger{}, fmt.Errorf("read the budget store, to adopt it into the accrual ledger: %w", err)
			case tok == "":
				return AccrualLedger{}, errAccrualFromMirror
			}
			legacy = fresh
		}
		b.legacy = legacy
		l, err := applyOwnEntries(r.ledger, b.pending, legacy)
		if err != nil {
			return AccrualLedger{}, err
		}
		before := l
		l, _ = adoptLegacy(l, legacy, pricer, cmp.Or(r.now, b.now()))
		regionless = regionalAdoptions(before, l)
		b.trackRecapsLocked(before, l)
		if r.now.IsZero() {
			return l, l.Validate()
		}
		return l.Settle(SettlementBoundary(r.now), r.now)
	}, b.wait)
	if err != nil {
		return b.failed(err)
	}
	b.stored, b.pending, b.problem, b.mirror = written, nil, nil, false
	b.refreshLocked(b.now())
	b.noteRecapsLocked(written)
	if regionless > 0 {
		b.warn(fmt.Errorf("%d legacy records adopted outside us-east-1, or with no region", regionless),
			fmt.Sprintf(warnAccrualRegional, maxRegionalPremium(config.StorageClassDeepArchive), maxRegionalPremium(config.StorageClassStandard)))
	}
	return nil
}

// regionalAdoptions is how many of after's entries, adoptLegacy's of before,
// it adopted at their region's bound (regional) for good: legacy records
// outside us-east-1, or of no region, that the Price List gave no price for
// (liveNone), whose entries no save re-prices (#2266). A provisional one
// (liveLater) is re-priced by the first save the Price List answers, and one
// a price override prices is the user's.
func regionalAdoptions(before, after AccrualLedger) int {
	had := make(map[string]bool, len(before.Entries))
	for _, e := range before.Entries {
		had[e.ID] = true
	}
	var n int
	for _, e := range after.Entries {
		switch {
		case had[e.ID], e.Origin != AccrualAdopted, e.Provisional != nil, e.Region == tableRegion,
			e.Rate.Source == RateLive, e.Rate.Source == RateCustom:
			continue
		}
		n++
	}
	return n
}

// storeNowLocked is the store's time now: this host's clock, corrected by
// the store's at the last read that gave it (skew). The caller holds b.mu.
func (b *accrualBook) storeNowLocked() time.Time {
	return b.now().Add(b.skew)
}

// storeClock is the store's time now by its own clock, where the book's
// last read gave it (clocked): an S3 store's Date; zero where it didn't, a
// local store, which has none, or a book that hasn't read one (#3044
// review, round 3). #3044 review, round 4: it is that read's time and the
// time since it, by this host's monotonic clock (mono), not this host's
// clock less the skew that read measured (storeNowLocked): a step of this
// host's clock since the read, NTP's or a VM's resume, hours ago at a long
// upload's gate, moved it, and a record dated by it settled what was
// written after it. A host suspended since the read counts less time than
// went by, which dates it earlier, erring high.
func (b *accrualBook) storeClock() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.clocked || b.readStore.IsZero() {
		return time.Time{}
	}
	return b.readStore.Add(b.monoNow().Sub(b.readMono))
}

// monoNow is mono's time (mono). The caller holds b.mu.
func (b *accrualBook) monoNow() time.Time {
	switch {
	case b.mono != nil:
		return b.mono()
	case b.clock != nil:
		return b.clock()
	}
	return time.Now() // with its monotonic reading, which Sub takes
}

// recordedHere notes that this process recorded project's upload upload at
// location at here, by its monotonic clock (here, #3044 review, round 4).
func (b *accrualBook) recordedHere(project, upload, location string, here time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := uploadKey{project, upload}
	if b.here == nil {
		b.here = map[uploadKey]map[string]time.Time{}
	}
	if b.here[k] == nil {
		b.here[k] = map[string]time.Time{}
	}
	loc := locationKey(location)
	if here.After(b.here[k][loc]) {
		b.here[k][loc] = here
	}
}

// madeHere is when this process last recorded project's upload upload at
// location (recordedHere); zero for never.
func (b *accrualBook) madeHere(project, upload, location string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.here[uploadKey{project, upload}][locationKey(location)]
}

// usable is why the store's ledger can't be written now, or nil: a ledger
// the last read couldn't use (denied it, a newer format's, or unreadable),
// or one the local mirror served. A book with no store is usable: it is the
// view alone (a test's).
func (b *accrualBook) usable() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unusableLocked()
}

func (b *accrualBook) unusableLocked() error {
	switch {
	case b.store == nil:
		return nil
	case b.problem != nil:
		return b.problem
	case b.mirror:
		return errAccrualFromMirror
	}
	return nil
}

// setGlobalPeriod writes p, the global budget's window (nil for lifetime),
// to the store's ledger, applied to a fresh read with a compare-and-swap, as
// every save is: nothing else in the ledger changes. It writes nothing, and
// says why, when the ledger can't be used (usable); a save that fails is
// warned of and returned, as a record save's is (failed).
func (b *accrualBook) setGlobalPeriod(p *config.BudgetPeriod) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.unusableLocked(); err != nil {
		return err
	}
	if b.store == nil {
		b.stored = b.stored.clone()
		b.stored.GlobalPeriod = clonePeriod(p)
		b.refreshLocked(b.now())
		return nil
	}
	written, err := saveAccrualMerged(b.store, nil, func(r accrualRead, _ int) (AccrualLedger, error) {
		if r.mirror {
			return AccrualLedger{}, errAccrualFromMirror
		}
		l := r.ledger.clone()
		l.GlobalPeriod = clonePeriod(p)
		return l, l.Validate()
	}, b.wait)
	if err != nil {
		return b.failed(err)
	}
	b.stored = written
	b.refreshLocked(b.now())
	return nil
}

// windowOf is the window p sets now on the store's clock (storeNowLocked), for
// project or, when global, for every project, as a status gives it, with
// what the view accrued in it so far, or why it can't say. global takes p
// from the view (the ledger's global_period): with a ledger that can't be
// read, the window is unknown.
func (b *accrualBook) windowOf(p *config.BudgetPeriod, project string, global bool) (*BudgetWindowStatus, *pricelist.Amount) {
	return b.windowAfter(p, project, global, time.Time{})
}

// windowAfter is windowOf on the store's clock, or, when the clock isn't
// past after, the window that holds after, totalled just past it (#2122). A
// window is totalled over [its start, now), so one totalled to now doesn't
// hold what was booked at now, or later. BudgetOverruns judges each window
// it judges for bookings in the one that holds the latest, totalled just
// past it: a read in the instant of a deletion, as one right after it gets
// on a clock that moves in steps (Windows'), or after the clock stepped
// back, judged the window without the charge it was judging. The window is
// after's, not the one just past it, which for a booking in a window's last
// nanosecond is the next (review N1). A zero after is windowOf's now.
func (b *accrualBook) windowAfter(p *config.BudgetPeriod, project string, global bool, after time.Time) (*BudgetWindowStatus, *pricelist.Amount) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.storeNowLocked()
	at, to := now, now
	if !after.IsZero() && !now.After(after) {
		at, to = after, after.Add(time.Nanosecond)
	}
	if global {
		p = b.view.GlobalPeriod
	}
	w, unsupported := WindowOf(p, at)
	problem := b.problem
	if b.store == nil {
		problem = nil
	}
	if global && problem != nil {
		w, unsupported = Window{Type: WindowUnknown}, ""
	}
	status := windowStatus(w, b.view.firstDay(project, global), unsupported)
	if problem != nil {
		status.Unavailable = problem.Error()
		return status, nil
	}
	accrued := b.view.accruedIn(w, project, global, to)
	return status, &accrued
}

// failed is a save that failed with err: warned of, and kept as the problem
// when it is one (isAccrualProblem). The caller holds b.mu.
func (b *accrualBook) failed(err error) error {
	if isAccrualProblem(err) {
		b.problem = err
	}
	otherwise := warnAccrualUnsaved
	if b.problem != nil {
		otherwise = fmt.Sprintf(warnAccrualUnsavedUnusable, b.problem)
	}
	b.warn(err, otherwise)
	b.warnCorrectionsLocked()
	b.refreshLocked(b.now())
	return err
}

// warnCorrectionsLocked warns of the pending entries that record what their
// legacy records don't carry, once a save has failed: an upload's small
// objects (AccrualEntry.Small, #2198) and what a resume's interrupted runs
// stored before it (Resumed, #2199). The book keeps them for this process's
// next save, which saves them so. A process that ends first leaves their
// records to a later save's adoption (adoptedEntry), which knows neither:
// its entry bills each object on the average size, and a resumed upload
// from its record, which errs low (#2308). It warns again only when an
// entry it hasn't warned of is among them. The caller holds b.mu.
//
// Keeping the entries across processes would take a spool beside the
// store, of each host's own, or both fields on the legacy record, which
// every release before this one drops; neither is kept, and the warning
// says what is lost instead.
func (b *accrualBook) warnCorrectionsLocked() {
	var n int
	fresh := false
	warned := make(map[string]bool)
	for _, e := range b.pending {
		if e.Small == nil && e.Resumed == nil {
			continue
		}
		n++
		warned[e.ID] = true
		fresh = fresh || !b.correctionsWarned[e.ID]
	}
	b.correctionsWarned = warned
	if fresh && b.logger != nil {
		b.logger.Warn(fmt.Sprintf(warnAccrualCorrections, n))
	}
}

// applyOrKeep is l with own applied, or l when they don't merge.
func applyOrKeep(l AccrualLedger, own []AccrualEntry, legacy LedgerState) AccrualLedger {
	if out, err := applyOwnEntries(l, own, legacy); err == nil {
		return out
	}
	return l
}

// ledger is a copy of the view.
func (b *accrualBook) ledger() AccrualLedger {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.view.clone()
}

// isAccrualProblem reports whether err is a ledger the store holds but this
// build can't use: denied it, a newer format's, or unreadable. The budget
// gate refuses on one while a cost budget applies (#1475).
func isAccrualProblem(err error) bool {
	return errors.Is(err, errAccrualAccessDenied) || errors.Is(err, errAccrualNewerFormat) || errors.Is(err, ErrBudgetStoreCorrupt)
}

// The warnings for a ledger that can't be read or saved, or used in part,
// for a reason that is none of the problems warn names, each saying what
// the gate then does (#1987 review): warnAccrualUnread for a read that
// failed, which leaves the ledger unusable (unusableLocked);
// warnAccrualUnsaved for a save that failed, which leaves the view as last
// read, or warnAccrualUnsavedUnusable, naming the problem, when an earlier
// read or save found it can't be used (#1987 review, round 3: it said "the
// last read of it failed", though the problem may be a save's); and
// warnAccrualPartial for a view that leaves part of it out.
const (
	warnAccrualUnread = "budget store: the accrual ledger couldn't be read, so a cost budget can't be enforced: " +
		"an upload a cost budget applies to is refused until a load reads it (--ignore-budget skips the check)"
	warnAccrualUnsaved = "budget store: the accrual ledger couldn't be saved; a cost budget is enforced on it as last read, " +
		"with this process's entries, and a later save adopts the store's records"
	warnAccrualUnsavedUnusable = "budget store: the accrual ledger couldn't be saved, and an earlier read or save found it can't be used (%v), " +
		"so a cost budget can't be enforced: an upload a cost budget applies to is refused until a load reads it (--ignore-budget skips the check)"
	warnAccrualPartial = "budget store: part of the accrual ledger is left out of the view, and a cost budget is enforced on the rest"
	// warnAccrualCorrections is a failed save's warning of this process's
	// entries that record what their records don't (#2308,
	// warnCorrectionsLocked).
	warnAccrualCorrections = "budget store: %d of this process's accrual entries that couldn't be saved record what their uploads' records don't: " +
		"the objects under 128 KB, or what a resume's interrupted runs stored before it, or what a run stored before its record (#3011). " +
		"This process's next save retries them; if it ends first, a later save adopts their records instead, which bills each upload on its " +
		"average object size, and a resumed one from its record, as any upload whose run stored data before its record, both erring low"
	// warnAccrualRegional is a save's adoption of records it couldn't price
	// for their region (#2266, regionalAdoptions).
	warnAccrualRegional = "budget store: records adopted into the accrual ledger have no AWS Price List price for their region (the built-in table is us-east-1's), " +
		"so each accrues at its class's rate there, raised by the ledger's entries in its region or by its own cost, to no more than the dearest region charges for the class " +
		"(×%.2f the table's for DEEP_ARCHIVE, ×%.2f for STANDARD), and the rest of its recorded cost is booked once, at its upload; " +
		"for its region's rate, allow pricing:GetProducts and run `cargoship budget reconcile PROJECT --location s3://BUCKET/PREFIX --apply`"
	// recapCeiling is why noteAccrualRecap's and warnAccrualRecapPending's
	// entry is re-priced, true of one v0.52.x priced and of one a later
	// release priced under a ceiling since lowered (the #2427 review, N-a).
	recapCeiling = "above its ceiling, the most the dearest region charges for STANDARD (v0.52.x set no ceiling, and a later release can lower it), "
	// noteAccrualRecap is a save's note of a carried entry it re-priced to
	// its ceiling (#2280, noteRecapsLocked).
	noteAccrualRecap = "budget store: project %q's carried-forward entry, priced at %s list / %s net per GB-month (×%.3g the built-in table's STANDARD list price), " +
		recapCeiling + "accrues at %s list / %s net per GB-month (×%.3g) from %s on; what it accrued before is unchanged"
	// warnAccrualRecapPending is a read's warning of a carried entry the
	// next save re-prices to its ceiling (#2280, warnPendingRecapsLocked).
	warnAccrualRecapPending = "budget store: project %q's carried-forward entry, priced at %s list / %s net per GB-month (×%.3g the built-in table's STANDARD list price), " +
		recapCeiling + "is capped at %s list / %s net (×%.3g) by this release's next save of the store, this command's own if it saves one, from that save on; " +
		"the save writes the accrual ledger in format 2, " +
		"which v0.53.0 and earlier refuse, with every upload a cost budget applies to (--ignore-budget skips the check), so upgrade every machine that shares the store before any of them saves it"
)

// warn logs err, the reason the ledger can't be read or written, once per
// reason, saying what cargoship does instead: otherwise, for a reason that
// is none of the problems it names. The caller holds b.mu.
func (b *accrualBook) warn(err error, otherwise string) {
	var msg string
	switch {
	case errors.Is(err, errAccrualAccessDenied):
		msg = "budget store: cargoship may not read or write the accrual ledger, so it isn't kept, and a cost budget can't be enforced: " +
			"an upload a cost budget applies to is refused (--ignore-budget skips the check); a later load adopts the store's records once the policy allows it"
	case errors.Is(err, errAccrualNewerFormat):
		msg = "budget store: a newer cargoship wrote the accrual ledger; this one doesn't read or write it, so a cost budget can't be enforced: " +
			"an upload a cost budget applies to is refused until cargoship is upgraded (--ignore-budget skips the check)"
	case errors.Is(err, ErrBudgetStoreCorrupt):
		msg = "budget store: the accrual ledger can't be read, so cargoship won't write it (it is kept as found, for diagnosis), and a cost budget can't be enforced: " +
			"an upload a cost budget applies to is refused (--ignore-budget skips the check)"
	case errors.Is(err, errAccrualFromMirror):
		msg = "budget store: the store was read from its local mirror, which may be stale, so the accrual ledger isn't saved, and a cost budget can't be enforced: " +
			"an upload a cost budget applies to is refused until the store can be reached (--ignore-budget skips the check)"
	default:
		msg = otherwise
	}
	if key := msg + err.Error(); key != b.warned {
		b.warned = key
		b.logger.Warn(msg, "error", err)
	}
}
