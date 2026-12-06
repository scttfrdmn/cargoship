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
//   - The records the legacy ledger's cap trimmed into carried totals (#1275)
//     keep no detail. The carried records no entry stands for become a
//     carried entry, erring high: the first save to a store turns its carried
//     totals into one, and a later trim of records no binary of this version
//     saw adds another.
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
// class's own storage price.
func (p accrualPricer) rate(class config.StorageClass, recorded string, now time.Time) (AccrualRate, bool) {
	priced := config.StorageClass(cmp.Or(recorded, string(class)))
	list, own := pricingfallback.StoragePriceErringHigh(priced)
	storage := p.contract.Rate(priced, pricingfallback.ComponentStorage, "", list)
	r := AccrualRate{List: storage.List, Net: storage.Net, Source: RateTable, PricedAt: now.UTC(), VerifiedOn: pricingfallback.VerifiedOn}
	switch {
	case storage.Override:
		r.Source = RateCustom
	case !own:
		r.Source = RateHighest
	}
	applied := []pricelist.Rate{storage}
	if pricingfallback.BilledStorageGB(class, 1, 1, 1<<20).StandardGB > 0 {
		stdList, _ := pricingfallback.StoragePriceErringHigh(config.StorageClassStandard)
		std := p.contract.Rate(config.StorageClassStandard, pricingfallback.ComponentStorage, "", stdList)
		r.StandardList, r.StandardNet = std.List, std.Net
		applied = append(applied, std)
	}
	if pricingfallback.MonitoringCost(class, 1, 1<<20) > 0 {
		m := p.contract.Rate(priced, pricingfallback.ComponentMonitoring, "", pricingfallback.IntelligentTieringMonitoringFee)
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
// under the contract, or at the table's highest for a class it doesn't price
// (own false).
func (p accrualPricer) requests(e *AccrualEntry, own bool) pricelist.Amount {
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
	return p.contract.Rate(priced, pricingfallback.ComponentRequests, "PUT", put).Cost(reqs.Puts / 1000).
		Plus(p.contract.Rate(priced, pricingfallback.ComponentRequests, pricingfallback.VerbPart, part).Cost(reqs.Parts / 1000))
}

// adoptedEntry is the entry adoption makes for legacy record r at now: the
// record's class, size and time (NewAccrualEntry), no object count (priced
// as AssumedObjects), the table's rate for the record's class, erring high,
// and its requests as RequestsToUpload counts them.
func (p accrualPricer) adoptedEntry(r CostRecord, now time.Time) AccrualEntry {
	e := NewAccrualEntry(r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
	rate, own := p.rate(e.Class, e.RecordedClass, now)
	e.Rate = rate
	e.OneTime = p.requests(&e, own)
	return e
}

// carriedEntry is the entry for residual, legacy records of project trimmed
// into carried totals c that no entry stands for, after the covered ones the
// project's carried entries already do. It errs high (§2.4): STANDARD, the
// dearest class CargoShip uploads to, on the records' raw bytes, all of it
// from the first trimmed record's time, as one object a record. Its id is
// the project's and the records it covers, so every writer makes the same
// one.
func (p accrualPricer) carriedEntry(project string, c CarriedTotals, covered, residual AccrualCount, now time.Time) AccrualEntry {
	sum := sha256.Sum256([]byte("carried\x00" + project + "\x00" + strconv.Itoa(covered.Records) + "\x00" + strconv.Itoa(covered.Records+residual.Records)))
	start := c.First.UTC()
	e := AccrualEntry{
		ID:         hex.EncodeToString(sum[:16]),
		Project:    project,
		UploadID:   CarriedForwardKey,
		Class:      config.StorageClassStandard,
		RawBytes:   residual.Bytes,
		Objects:    int64(residual.Records),
		Start:      start,
		AccrueFrom: start,
		Origin:     AccrualCarried,
	}
	rate, own := p.rate(e.Class, "", now)
	e.Rate = rate
	e.OneTime = p.requests(&e, own)
	return e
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
//   - each project's carried records no entry stands for get a carried entry
//     (carriedEntry), counted in its digest's Carried;
//   - each dropped entry whose record has been trimmed is pruned from its
//     digest's Dropped, and counted in its Trimmed.
//
// A record has been trimmed when it isn't in the ledger and is no later than
// the newest record trimmed from its project (CarriedTotals.Last): a record
// another writer saved after legacy was read isn't. The carried records an
// entry stands for are its carried entries' (Carried), its pruned ones'
// (Trimmed), and its entries' and dropped entries' whose record has been
// trimmed, each record once; the rest, if any, are the residual.
//
// It returns the ids of the records it couldn't adopt: only a hand edit
// makes one (no time, or a negative size).
func adoptLegacy(l AccrualLedger, legacy LedgerState, p accrualPricer, now time.Time) (AccrualLedger, []string) {
	out := l.clone()
	have := make(map[string]bool, len(out.Entries))
	for _, e := range out.Entries {
		have[e.ID] = true
	}
	inLedger := make(map[string]bool, len(legacy.Records))
	var skipped []string
	for _, r := range legacy.Records {
		id := AccrualID(r)
		inLedger[id] = true
		if have[id] || out.Digests[r.ProjectID].dropped(id) {
			continue
		}
		e := p.adoptedEntry(r, now)
		if e.Validate() != nil {
			skipped = append(skipped, id)
			continue
		}
		out.Entries = append(out.Entries, e)
		have[id] = true
	}

	for _, project := range slices.Sorted(maps.Keys(legacy.Carried)) {
		c := legacy.Carried[project]
		last := c.Last.UTC()
		trimmed := func(id string, origin AccrualOrigin, start time.Time) bool {
			return (origin == AccrualFromRecord || origin == AccrualAdopted) && !inLedger[id] &&
				!start.IsZero() && !start.After(last)
		}
		was, ok := out.Digests[project]
		d := was.clone()
		d.Dropped = nil
		for _, x := range was.Dropped {
			if trimmed(x.ID, x.Origin, x.Start) {
				d.Trimmed = d.Trimmed.plus(AccrualCount{Records: 1, Bytes: x.RawBytes})
				continue
			}
			d.Dropped = append(d.Dropped, x)
		}
		covered := d.Carried.plus(d.Trimmed)
		for _, e := range out.Entries {
			if e.Project == project && trimmed(e.ID, e.Origin, e.Start) {
				covered = covered.plus(AccrualCount{Records: 1, Bytes: e.RawBytes})
			}
		}
		residual := AccrualCount{Records: c.Records - covered.Records, Bytes: max(carriedBytes(c)-covered.Bytes, 0)}
		if residual.Records > 0 && !c.First.IsZero() {
			out.Entries = append(out.Entries, p.carriedEntry(project, c, d.Carried, residual, now))
			d.Carried = d.Carried.plus(AccrualCount{Records: residual.Records, Bytes: residual.Bytes})
		}
		if ok || d.Carried != was.Carried || d.Trimmed != was.Trimmed {
			if out.Digests == nil {
				out.Digests = map[string]AccrualDigest{}
			}
			out.Digests[project] = d
		}
	}
	return out, skipped
}

// applyOwnEntries returns fresh, a fresh read of the ledger, with own, the
// entries this process recorded and hasn't saved, applied: an entry fresh
// doesn't have is added; one it has is merged into its copy (mergeEntry), so
// an entry written with its record takes over an adoption of the record; and
// one its project's digest dropped is left out, since the digest holds its
// accrual.
func applyOwnEntries(fresh AccrualLedger, own []AccrualEntry) (AccrualLedger, error) {
	out := fresh.clone()
	at := make(map[string]int, len(out.Entries))
	for i, e := range out.Entries {
		at[e.ID] = i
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
		if out.Digests[e.Project].dropped(e.ID) {
			continue
		}
		at[e.ID] = len(out.Entries)
		out.Entries = append(out.Entries, e)
	}
	return out, nil
}

// accrualBook is a Manager's accrual ledger: the store's, the entries of the
// uploads this process recorded and hasn't saved, and the view of them with
// the legacy ledger adopted.
type accrualBook struct {
	mu sync.Mutex

	// store is the ledger's store; nil for a budget store that keeps none (a
	// test's), and then the book is the view alone.
	store  accrualStore
	pricer accrualPricer
	logger *slog.Logger
	// wait backs off between save attempts; nil is mergeSaveBackoff.
	wait func(attempt int)
	// clock is the time when the store gives none; nil is time.Now.
	clock func() time.Time

	// stored is the ledger as last read from or written to the store.
	stored AccrualLedger
	// pending is the entries of the uploads this process recorded, not yet
	// saved.
	pending []AccrualEntry
	// view is stored with pending applied and the legacy ledger adopted.
	view AccrualLedger

	// problem is why the store's ledger couldn't be read, at the last read,
	// or nil. While it is set the ledger is never written: the next save
	// reads it again first.
	problem error
	// warned is the last warning given, so a long-running process gives each
	// once.
	warned string
}

// now is the book's clock.
func (b *accrualBook) now() time.Time {
	if b.clock != nil {
		return b.clock().UTC()
	}
	return time.Now().UTC()
}

// load reads the store's ledger and makes the view, with the legacy ledger
// legacy adopted. A ledger that can't be read is warned of (warn), and the
// view is then the legacy ledger's adoption alone.
func (b *accrualBook) load(legacy LedgerState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.store != nil {
		r, err := b.store.loadAccrual()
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
	b.refreshLocked(legacy, now)
}

// refresh makes the view again, with no read: after a save of the legacy
// ledger, legacy.
func (b *accrualBook) refresh(legacy LedgerState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refreshLocked(legacy, b.now())
}

func (b *accrualBook) refreshLocked(legacy LedgerState, now time.Time) {
	l, err := applyOwnEntries(b.stored, b.pending)
	if err != nil {
		b.warn(fmt.Errorf("this process's accrual entries don't merge with the store's, so they're left out of the view: %w", err))
		l = b.stored.clone()
	}
	view, skipped := adoptLegacy(l, legacy, b.pricer, now)
	if len(skipped) > 0 {
		b.warn(fmt.Errorf("%d legacy records have no time or a negative size, so they aren't adopted into the accrual ledger (only a hand edit makes one): %v", len(skipped), skipped))
	}
	b.view = view
}

// record adds the entries of an upload this process recorded, to be saved
// after its records.
func (b *accrualBook) record(entries ...AccrualEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = append(b.pending, entries...)
}

// save writes the ledger, after a save of the legacy ledger that wrote
// legacy: a fresh read of the store, this process's pending entries applied,
// legacy adopted, and the past settled when the read gives the store's time
// (S3's Date header; a local store's clock). A ledger that can't be read is
// never written. A save that fails is warned of (warn) and returned, and the
// pending entries are kept for the next save; their records are saved, and
// a later load adopts them meanwhile.
func (b *accrualBook) save(legacy LedgerState) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.store == nil {
		b.stored, b.pending = applyOrKeep(b.stored, b.pending), nil
		b.refreshLocked(legacy, b.now())
		return nil
	}
	saved, err := saveAccrualMerged(b.store, func(r accrualRead) (AccrualLedger, error) {
		l, err := applyOwnEntries(r.ledger, b.pending)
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
		if isAccrualProblem(err) {
			b.problem = err
		}
		b.warn(err)
		b.refreshLocked(legacy, b.now())
		return err
	}
	b.stored, b.pending, b.problem = saved, nil, nil
	b.refreshLocked(legacy, b.now())
	return nil
}

// applyOrKeep is l with own applied, or l when they don't merge.
func applyOrKeep(l AccrualLedger, own []AccrualEntry) AccrualLedger {
	if out, err := applyOwnEntries(l, own); err == nil {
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
// build can't use: denied it, a newer format's, or unreadable.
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
