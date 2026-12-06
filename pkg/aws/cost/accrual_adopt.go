package cost

// Adoption and the Manager's accrual writes (#1444 §2.4, #1472).
//
// Every legacy record has an accrual entry, written with it or adopted:
//   - An upload this build records gets an entry priced as its record was
//     (recordedEntry), saved after the record (the write order of §2.4): the
//     legacy record first, then the entry.
//   - A legacy record with no entry, which an older binary wrote, or whose
//     entry's save failed, is adopted on every load (adoptLegacy), priced
//     from the fallback table, erring high, and saved with the next upload.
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
// Nothing enforces the accrual ledger yet (#1475, PR 7 of #1444): every
// limit is still checked on the legacy ledger. So until then a ledger this
// build can't use (its credentials are denied it, a newer cargoship wrote
// it, or it doesn't parse) is warned of, never written, and the legacy store
// carries on (accrualBook.problem).

import (
	"cmp"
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
// through pricingfallback.StoragePriceErringHigh, under the user's contract
// pricing (cost_control.pricing).
type accrualPricer struct {
	contract *pricelist.Contract
}

// rate is the rate of an entry of class, recorded as recorded when that is
// a class CargoShip doesn't model, at now, and whether the table has the
// class's own storage price. Every table price is scaled by k (1, or more
// toward the price of a dearer region: floor) before the contract pricing
// applies; an override is the user's price, and isn't scaled.
func (p accrualPricer) rate(class config.StorageClass, recorded string, now time.Time, k float64) (AccrualRate, bool) {
	priced := config.StorageClass(cmp.Or(recorded, string(class)))
	list, own := pricingfallback.StoragePriceErringHigh(priced)
	storage := p.contract.Rate(priced, pricingfallback.ComponentStorage, "", list*k)
	r := AccrualRate{List: storage.List, Net: storage.Net, Source: RateTable, PricedAt: now.UTC(), VerifiedOn: pricingfallback.VerifiedOn}
	switch {
	case storage.Override:
		r.Source = RateCustom
	case k > 1:
		r.Source = RateRegional
	case !own:
		r.Source = RateHighest
	}
	applied := []pricelist.Rate{storage}
	if pricingfallback.BilledStorageGB(class, 1, 1, 1<<20).StandardGB > 0 {
		stdList, _ := pricingfallback.StoragePriceErringHigh(config.StorageClassStandard)
		std := p.contract.Rate(config.StorageClassStandard, pricingfallback.ComponentStorage, "", stdList*k)
		r.StandardList, r.StandardNet = std.List, std.Net
		applied = append(applied, std)
	}
	if pricingfallback.MonitoringCost(class, 1, 1<<20) > 0 {
		m := p.contract.Rate(priced, pricingfallback.ComponentMonitoring, "", pricingfallback.IntelligentTieringMonitoringFee*k)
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

// price sets e's rate and requests from the table at now, its rates scaled
// by k and its request prices by kReq.
func (p accrualPricer) price(e *AccrualEntry, k, kReq float64, now time.Time) {
	rate, own := p.rate(e.Class, e.RecordedClass, now, k)
	e.Rate = rate
	e.OneTime = p.requests(e, own, kReq)
}

// adoptedEntry is the entry adoption makes for legacy record r at now: the
// record's class, size and time (NewAccrualEntry), no object count (priced
// as AssumedObjects), the table's rate for the record's class, erring high,
// and its requests as RequestsToUpload counts them. The record's own list
// cost floors its first month (floor), so an entry never accrues less for it
// than the legacy ledger counted; prem is the ledger's observed premiums
// (observedPremiums), which bound how far its recurring prices go up.
func (p accrualPricer) adoptedEntry(r CostRecord, prem premiums, now time.Time) AccrualEntry {
	e := NewAccrualEntry(r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
	p.price(&e, 1, 1, now)
	p.floor(&e, recordedList(r), prem.of(e.Region, e.Class), now)
	return e
}

// floor prices e, priced from the table, up to recorded in its first month
// (firstMonth), when recorded, what its record cost at list prices, is more.
// No record tells what made it dearer: its region's prices above the
// table's (us-east-1's), or requests for objects beyond the count adoption
// assumes (a small --chunk-size-mb makes many). So every price is scaled up
// as far as the record was dearer, but no further than premium, the region's
// price over the table's as far as the ledger shows it (1 when it shows
// none): the storage and monitoring prices, which every month books, then
// never exceed the region's. The rest is requests, booked once, at the
// upload (OneTime): the first month is recorded, and no later month books it
// again.
func (p accrualPricer) floor(e *AccrualEntry, recorded, premium float64, now time.Time) {
	table := e.firstMonth()
	if !(table > 0 && recorded > table) {
		return
	}
	k := min(recorded/table, max(premium, 1))
	if k > 1 {
		p.price(e, k, k, now)
	}
	// RequestsToUpload counts a PUT at least, at a price above 0 in every
	// class, so OneTime is never 0.
	if rest := recorded - e.firstMonth(); rest > 0 && e.OneTime.ListCost > 0 {
		p.price(e, k, k*(e.OneTime.ListCost+rest)/e.OneTime.ListCost, now)
	}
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
// The table is us-east-1's and has no other region's prices; an adoption
// prices a record of a region the ledger has no such entry for at the
// table's, after its first month.
func observedPremiums(entries []AccrualEntry) premiums {
	out := premiums{}
	for _, e := range entries {
		if e.Origin != AccrualFromRecord || e.Rate.Source != RateLive || e.RecordedClass != "" {
			continue
		}
		table, own := pricingfallback.StoragePriceErringHigh(e.Class)
		if !own || table <= 0 {
			continue
		}
		k := regionClass{region: e.Region, class: e.Class}
		out[k] = max(out[k], e.Rate.List/table)
	}
	return out
}

// of is the premium of class in region, at least 1.
func (p premiums) of(region string, class config.StorageClass) float64 {
	return max(p[regionClass{region: region, class: class}], 1)
}

// dearest is the most any region's STANDARD is priced over the table's, at
// least 1: carried totals keep no region, and their entry is STANDARD's.
func (p premiums) dearest() float64 {
	k := 1.0
	for rc, v := range p {
		if rc.class == config.StorageClassStandard {
			k = max(k, v)
		}
	}
	return k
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
// record's time, as one object a record. Its first month is floored at its
// share of what the carried records cost, as far as they were recorded
// dearer than that (carriedFloor; floor, its recurring prices bounded by
// premium). Its id is the project's and the totals it was made between, so
// every writer makes the same one.
func (p accrualPricer) carriedEntry(project string, c CarriedTotals, prev, peak, seen AccrualSeen, residual recordCount, premium float64, now time.Time) AccrualEntry {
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
	p.price(&e, 1, 1, now)
	p.floor(&e, e.firstMonth()*p.carriedFloor(c, now), premium, now)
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
	p.price(&all, 1, 1, now)
	recorded := c.Cost + c.DiscountApplied
	if t := all.firstMonth(); t > 0 && recorded > t {
		return recorded / t
	}
	return 1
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
	objects := estimate.Objects
	if estimate.ObjectsAssumed {
		objects = 0
	}
	rates := estimate.rates
	rate := AccrualRate{
		List: rates.storage.List, Net: rates.storage.Net,
		StandardList: rates.standard.List, StandardNet: rates.standard.Net,
		Source:     rates.source,
		PricedAt:   estimate.EstimatedAt.UTC(),
		VerifiedOn: estimate.FallbackVerifiedOn,
		Discounts:  slices.Clone(estimate.DiscountsApplied),
	}
	e := NewAccrualEntry(r, objects, rate, estimate.RequestCostListNet, AccrualFromRecord)
	if pricingfallback.MonitoringCost(e.Class, 1, 1<<20) > 0 {
		e.Rate.MonitoringList, e.Rate.MonitoringNet = rates.monitoring.List, rates.monitoring.Net
	}
	return e, e.Validate()
}

// carriedBytes is the raw bytes of c's records: SizeBytes, or SizeGB for
// records that have only that, whichever is more.
func carriedBytes(c CarriedTotals) int64 {
	return max(c.SizeBytes, int64(math.Round(c.SizeGB*(1<<30))))
}

// clone is a copy of l that shares nothing with it.
func (l AccrualLedger) clone() AccrualLedger {
	out := AccrualLedger{Entries: make([]AccrualEntry, len(l.Entries))}
	for i, e := range l.Entries {
		e.Closes = slices.Clone(e.Closes)
		e.Rate.Discounts = slices.Clone(e.Rate.Discounts)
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
//   - each record with no entry, and none its project's digest dropped, gets
//     one (adoptedEntry);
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
		out = p.leftLedger(out, project, legacy.Carried[project], inLedger, prem.dearest(), now)
	}
	return out, skipped
}

// leftLedger returns l with project's records that have left the legacy
// ledger since adoption last looked accounted for, at now. c is the
// project's carried totals now, inLedger holds the ids of the records the
// legacy ledger holds, and premium bounds a carried entry's recurring prices
// (floor).
//
// The totals now (seen) are the digest's (Carried, which held peak at most)
// grown, rolled back, or started again (AccrualSeen.restarts):
//   - Grown: the records carried beyond peak are new to the ledger. After a
//     rollback (a backup of the store restored), the records carried again
//     up to peak are counted already.
//   - Started again (a release before v0.47.0, or v0.14.0, saved, dropping
//     the totals, or v0.14.0 brought back records others trimmed, and its
//     own cap dropped the oldest): every record they carry is new to them,
//     and so is every record whose entry was marked as carried into the
//     totals before, now gone.
//
// Each entry, kept or dropped, whose record has left and that isn't marked
// as carried into these totals is a leaver. Oldest first, a leaver the
// totals could carry (AccrualSeen.spans) is marked as carried while there
// are fewer than the records carried since: one peak could carry as carried
// again, any other as carried beyond. Every other leaver is marked as gone:
// it still stands for its record, which the totals don't count. The records
// carried beyond peak that no leaver stands for get a carried entry. A
// dropped leaver is pruned from the digest, as no adoption can find its
// record again. The digest's Carried is then seen, which the ledger stands
// for every record of, and CarriedPeak the most the totals held since they
// started.
func (p accrualPricer) leftLedger(l AccrualLedger, project string, c CarriedTotals, inLedger map[string]bool, premium float64, now time.Time) AccrualLedger {
	was, had := l.Digests[project]
	prev, peak, seen := was.Carried, was.peak(), seenOf(c)
	restart := seen.restarts(peak)
	beyond := seen.less(peak) // carried beyond the most the totals held
	again := 0                // carried again, up to it, after a rollback
	if restart {
		beyond = recordCount{records: seen.Records, bytes: seen.Bytes}
	} else {
		again = seen.less(prev).records - beyond.records // peak holds prev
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
			leavers = append(leavers, leaver{start: e.Start.UTC(), id: e.ID, bytes: e.RawBytes, entry: i})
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
		case !restart && peak.spans(x.start):
			if again > 0 {
				left, again = AccrualLeftCarried, again-1
			}
		case counted.records < beyond.records:
			left, counted = AccrualLeftCarried, counted.plus(x.bytes)
		}
		if x.entry >= 0 {
			l.Entries[x.entry].Left = left
		}
	}
	if residual := beyond.records - counted.records; residual > 0 {
		r := recordCount{records: residual, bytes: max(beyond.bytes-counted.bytes, 0)}
		l.Entries = append(l.Entries, p.carriedEntry(project, c, prev, peak, seen, r, premium, now))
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
// dropped is left out, since the digest holds its accrual.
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
			merged, err := mergeEntry(out.Entries[i], e)
			if err != nil {
				return AccrualLedger{}, err
			}
			out.Entries[i] = merged
			continue
		}
		d := out.Digests[e.Project]
		if d.dropped(e.ID) || !inLedger[e.ID] && d.peak().spans(e.Start.UTC()) {
			continue
		}
		at[e.ID] = len(out.Entries)
		out.Entries = append(out.Entries, e)
	}
	return out, nil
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
	pricer     accrualPricer
	logger     *slog.Logger
	// wait backs off between save attempts; nil is a backoff that stops at
	// the store's context's end.
	wait func(attempt int)
	// clock is the time when the store gives none; nil is time.Now.
	clock func() time.Time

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

	// problem is why the store's ledger couldn't be read, at the last read,
	// or nil. Nothing reads it yet: PR 7 (#1475), which enforces the ledger,
	// refuses while it is set, as isAccrualProblem tells.
	problem error
	// warned is the last warning given, so a long-running process gives each
	// once.
	warned string
	// droppedPending is whether pending entries have been dropped, which is
	// warned of once.
	droppedPending bool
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
			b.problem, b.stored = err, AccrualLedger{}
			b.warn(err)
		} else {
			b.problem, b.stored = nil, r.ledger
			if !r.now.IsZero() {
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
		b.warn(fmt.Errorf("this process's accrual entries don't merge with the store's, so they're left out of the view: %w", err))
		l = b.stored.clone()
	}
	view, skipped := adoptLegacy(l, b.legacy, b.pricer, now)
	if len(skipped) > 0 {
		b.warn(fmt.Errorf("%d legacy records have no time or a negative size, so they aren't adopted into the accrual ledger (only a hand edit makes one): %v", len(skipped), skipped))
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
// records are saved, and a later load adopts them meanwhile.
func (b *accrualBook) save(first accrualRead, readErr error, saved *LedgerState) error {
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
		l, _ = adoptLegacy(l, legacy, b.pricer, cmp.Or(r.now, b.now()))
		if r.now.IsZero() {
			return l, l.Validate()
		}
		return l.Settle(SettlementBoundary(r.now), r.now)
	}, b.wait)
	if err != nil {
		return b.failed(err)
	}
	b.stored, b.pending, b.problem = written, nil, nil
	b.refreshLocked(b.now())
	return nil
}

// failed is a save that failed with err: warned of, and kept as the problem
// when it is one (isAccrualProblem). The caller holds b.mu.
func (b *accrualBook) failed(err error) error {
	if isAccrualProblem(err) {
		b.problem = err
	}
	b.warn(err)
	b.refreshLocked(b.now())
	return err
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
// build can't use: denied it, a newer format's, or unreadable. PR 7 (#1475)
// refuses on one.
func isAccrualProblem(err error) bool {
	return errors.Is(err, errAccrualAccessDenied) || errors.Is(err, errAccrualNewerFormat) || errors.Is(err, ErrBudgetStoreCorrupt)
}

// warn logs err, the reason the ledger can't be read or written, once per
// reason, saying what cargoship does instead. The caller holds b.mu.
func (b *accrualBook) warn(err error) {
	var msg string
	switch {
	case errors.Is(err, errAccrualAccessDenied):
		msg = "budget store: cargoship may not read or write the accrual ledger, so it isn't kept; budgets are enforced on the store's records, as before, and a later load adopts them once the policy allows it"
	case errors.Is(err, errAccrualNewerFormat):
		msg = "budget store: a newer cargoship wrote the accrual ledger; this one doesn't read or write it, and keeps budgets on its own records"
	case errors.Is(err, ErrBudgetStoreCorrupt):
		msg = "budget store: the accrual ledger can't be read, so cargoship won't write it (it is kept as found, for diagnosis); budgets are enforced on the store's records, as before"
	default:
		msg = "budget store: the accrual ledger couldn't be read or saved; budgets are enforced on the store's records, as before, and a later load adopts them"
	}
	if key := msg + err.Error(); key != b.warned {
		b.warned = key
		b.logger.Warn(msg, "error", err)
	}
}
