package cost

// A balance's accrual (#1473, the amendment of 2026-12-07 to its option A).
// `balance --execute` writes new chunks, stores a manifest that names them,
// and deletes the chunks it vacated. RecordRebalance records that, once the
// manifest is stored, as one change to the ledger:
//   - the new chunks open an entry of their own (AccrualRebalanced), a cohort
//     of the upload's data named by their chunk range (cohort.go), dated at
//     the store's clock, at the current price, with a fresh minimum storage
//     duration from then, as S3 bills a new object. It stands for no record
//     (RawBytes 0), so the volume quota, which counts the data an upload
//     protects, is as the upload left it. Its one-time cost is the
//     balance's own requests (its PUTs, LISTs and GETs; a DELETE is free)
//     and the retrieval it read of an infrequent-access class, which S3
//     bills as an upload's requests are;
//   - the vacated chunks close against the cohort they are in, the upload's
//     own data or an earlier balance's, as any deletion does (planDeletion),
//     booking each one's early deletion at its own entry's rates; what the
//     listing after finds of the new chunks is their cohort's, not left of
//     the vacated ones'.
//
// A replay records nothing twice: the new entry's id is its upload, location,
// class and range, and a deletion's closes are measured (planDeletion).

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// AccrualRebalance is what `balance --execute` did to one upload under one
// location, for RecordRebalance. Give it only once the manifest naming the
// new chunks is stored.
type AccrualRebalance struct {
	// UploadID is the upload balanced.
	UploadID string `json:"upload_id"`
	// Location is the s3://bucket/prefix it is stored under (UploadLocation).
	Location string `json:"location"`
	// Chunks is the IDs of the chunks it wrote, which the stored manifest
	// names: one run's, lowest to highest.
	Chunks ChunkRange `json:"chunks"`
	// Class is the storage class S3 lists the new chunks in; Bytes and
	// Objects are what a listing after the balance found of them.
	Class   string `json:"class"`
	Bytes   int64  `json:"bytes"`
	Objects int64  `json:"objects"`
	// Small is, of the new chunks the listing found, those under 128 KB,
	// their count and bytes (#2608), which the new entry records (Small,
	// #2198), so each chunk is billed as S3 bills it. nil when not known:
	// the entry is then billed on the chunks' average size, which errs low
	// in STANDARD_IA, ONEZONE_IA and GLACIER_IR when they mix sizes.
	Small *pricingfallback.SmallObjects `json:"small_objects,omitempty"`
	// Region is the bucket's region, which the new entry is priced in when no
	// entry of the upload names one.
	Region string `json:"region,omitempty"`
	// Requests is what the balance asked S3 for, and read.
	Requests AccrualRequests `json:"requests"`
	// Vacated is what S3 confirmed deleted of the chunks it vacated, its
	// Reason CloseRebalance, and nil when it deleted none. Its Chunks give
	// the listing's balance chunks, the new ones among them.
	Vacated *AccrualDeletion `json:"vacated,omitempty"`
	// StoredFrom is when the balance first stored a new chunk, on this
	// host's clock: when it sent its first request that stores one (#3083).
	// S3 bills each chunk from then, and the balance is recorded once its
	// manifest is stored, after them all. The record moves it onto the
	// budget store's clock, as it dates the balance (recordRebalance), and
	// the new chunks' entry books their whole size from it, which errs high
	// by what the balance stored later, with its minimum storage duration
	// and requests at the record (AccrualEntry.Resumed). Zero is not known,
	// and the entry starts at the record, as before #3083; so does one at or
	// after the record, as a clock that went back can give.
	StoredFrom time.Time `json:"stored_from,omitzero"`
}

// AccrualRequests counts what a command asked S3 for, as S3 bills it: each
// request at the tier of the class of the object it touches.
type AccrualRequests struct {
	// Puts is its PUT, COPY and POST requests (PutObject, CopyObject, a
	// multipart upload's) of the data it wrote, billed at the PUT tier of
	// the class written.
	Puts int64 `json:"puts,omitempty"`
	// Lists is its LIST requests, billed at STANDARD's PUT tier.
	Lists int64 `json:"lists,omitempty"`
	// Gets is its GET and HEAD requests of data, and the others S3 bills at
	// the GET tier, priced at the class read.
	Gets int64 `json:"gets,omitempty"`
	// StandardPuts and StandardGets are its PUT and GET-tier requests of
	// objects stored in STANDARD whatever the data's class: an upload's
	// manifests, which a balance writes, reads back, and reads of every
	// version under the prefix. They are billed at STANDARD's tiers.
	StandardPuts int64 `json:"standard_puts,omitempty"`
	StandardGets int64 `json:"standard_gets,omitempty"`
	// RetrievedBytes is what it read of objects in the class, which an
	// infrequent-access class bills by the GB.
	RetrievedBytes int64 `json:"retrieved_bytes,omitempty"`
}

// RebalanceReport is what RecordRebalance did.
type RebalanceReport struct {
	// At is when the balance is recorded, the store's time: the new entry's
	// record, from which its minimum storage duration and requests count,
	// and the closes' date. The new entry starts earlier, when the balance
	// first stored a new chunk, where it gives that (StoredFrom, #3083).
	At time.Time `json:"at"`
	// Opened is the entry opened for the new chunks, nil when none was.
	Opened *RebalanceOpened `json:"opened,omitempty"`
	// Present is a replay's finding the new chunks' entry in the ledger
	// already: it opened nothing.
	Present bool `json:"present,omitempty"`
	// NotOpened says why no entry was opened for the new chunks, "" when one
	// was, or was present.
	NotOpened string `json:"not_opened,omitempty"`
	// Vacated is what the deletion of the vacated chunks closed and left;
	// nil when the balance gave none.
	Vacated *DeletionReport `json:"vacated,omitempty"`
	// Written is whether the change was saved.
	Written bool `json:"written"`
}

// RebalanceOpened is the entry a balance opened for its new chunks.
type RebalanceOpened struct {
	EntryID string     `json:"entry_id"`
	Project string     `json:"project"`
	Class   string     `json:"class"`
	Chunks  ChunkRange `json:"chunks"`
	Bytes   int64      `json:"bytes"`
	Objects int64      `json:"objects"`
	MinDays int        `json:"min_days"`
	// Rate is the price it accrues at; OneTime the balance's requests.
	Rate    AccrualRate      `json:"rate"`
	OneTime pricelist.Amount `json:"one_time"`
}

// validate returns r's location in UploadLocation's form and its class by
// the name S3 lists it by, or why r can't be recorded.
func (r AccrualRebalance) validate() (string, string, error) {
	if r.UploadID == "" {
		return "", "", errors.New("record a balance: no upload ID")
	}
	loc, err := canonicalLocation(r.Location)
	switch {
	case err != nil:
		return "", "", fmt.Errorf("record the balance of upload %q: %w", r.UploadID, err)
	case loc == "":
		return "", "", fmt.Errorf("record the balance of upload %q: no location", r.UploadID)
	case r.Chunks.From < 0 || r.Chunks.To < r.Chunks.From:
		return "", "", fmt.Errorf("record the balance of upload %q: a chunk range of %d to %d, which isn't one", r.UploadID, r.Chunks.From, r.Chunks.To)
	case r.Bytes < 0 || r.Objects <= 0:
		return "", "", fmt.Errorf("record the balance of upload %q: new chunks of %d bytes in %d objects", r.UploadID, r.Bytes, r.Objects)
	case r.Objects > r.Chunks.To-r.Chunks.From+1:
		return "", "", fmt.Errorf("record the balance of upload %q: %d new chunks, more than its range %s holds", r.UploadID, r.Objects, r.Chunks)
	case r.Small != nil && r.Small.Validate(r.Objects, r.Bytes) != nil:
		return "", "", fmt.Errorf("record the balance of upload %q: its new chunks' small objects: %w", r.UploadID, r.Small.Validate(r.Objects, r.Bytes))
	case r.Requests.Puts < 0 || r.Requests.Lists < 0 || r.Requests.Gets < 0 || r.Requests.RetrievedBytes < 0 ||
		r.Requests.StandardPuts < 0 || r.Requests.StandardGets < 0:
		return "", "", fmt.Errorf("record the balance of upload %q: a negative request count", r.UploadID)
	}
	if v := r.Vacated; v != nil {
		vloc, _, err := v.validate()
		switch {
		case err != nil:
			return "", "", err
		case v.UploadID != r.UploadID || vloc != loc:
			return "", "", fmt.Errorf("record the balance of upload %q: its vacated chunks are of upload %q under %q", r.UploadID, v.UploadID, vloc)
		case v.Reason != CloseRebalance:
			return "", "", fmt.Errorf("record the balance of upload %q: its vacated chunks are closed for %q, not %q", r.UploadID, v.Reason, CloseRebalance)
		}
	}
	return loc, normClass(r.Class), nil
}

// rebalanceID is the id of the entry a balance opens for its new chunks: a
// hash of its upload, location, class and range, so a replay finds it.
func rebalanceID(loc, upload, class string, r ChunkRange) string {
	parts := []string{"rebalance", loc, upload, class, strconv.FormatInt(r.From, 10), strconv.FormatInt(r.To, 10)}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// planRebalance returns l with r recorded at at, and the report of it: the
// new chunks' entry opened, priced by price, then the vacated chunks closed
// against the ledger with it in, so the listing's new chunks are its cohort's.
// It changes nothing in l.
func planRebalance(l AccrualLedger, r AccrualRebalance, at time.Time, price func(*AccrualEntry)) (AccrualLedger, RebalanceReport, error) {
	loc, class, err := r.validate()
	if err != nil {
		return AccrualLedger{}, RebalanceReport{}, err
	}
	if at.IsZero() {
		return AccrualLedger{}, RebalanceReport{}, fmt.Errorf("record the balance of upload %q: no time", r.UploadID)
	}
	at = at.UTC()
	out := l.clone()
	rep := RebalanceReport{At: at}
	id := rebalanceID(loc, r.UploadID, class, r.Chunks)
	switch why, err := openRebalanced(&out, r, id, loc, class, at, price); {
	case err != nil:
		return AccrualLedger{}, RebalanceReport{}, err
	case why == "":
		e := &out.Entries[len(out.Entries)-1]
		rep.Opened = &RebalanceOpened{EntryID: e.ID, Project: e.Project, Class: e.listedClass(), Chunks: r.Chunks,
			Bytes: e.StoredBytes, Objects: e.Objects, MinDays: e.MinDays, Rate: e.Rate, OneTime: e.OneTime}
	case why == rebalancePresent:
		rep.Present = true
	default:
		rep.NotOpened = why
	}
	if r.Vacated != nil {
		planned, drep, err := planDeletion(out, *r.Vacated, at)
		if err != nil {
			return AccrualLedger{}, RebalanceReport{}, err
		}
		out, rep.Vacated = planned, &drep
	}
	return out, rep, nil
}

// rebalancePresent is openRebalanced's finding the entry in the ledger.
const rebalancePresent = "present"

// openRebalanced appends to l the entry of r's new chunks, id, at at, priced
// by price, and returns "", or rebalancePresent when l has it already (open,
// closed, or settled and dropped), or why it can't: the upload has no open
// entry under loc to take its project from, or has them in more than one
// project. An entry with no location stands for the upload here unless
// another is recorded elsewhere, as for a deletion (planDeletion).
func openRebalanced(l *AccrualLedger, r AccrualRebalance, id, loc, class string, at time.Time, price func(*AccrualEntry)) (string, error) {
	if slices.ContainsFunc(l.Entries, func(e AccrualEntry) bool { return e.ID == id }) {
		return rebalancePresent, nil
	}
	for _, d := range l.Digests {
		if d.dropped(id) {
			return rebalancePresent, nil
		}
	}
	projects := map[string]bool{}
	var here, unlocated []*AccrualEntry
	elsewhere := false
	for _, i := range l.live() {
		e := &l.Entries[i]
		if e.UploadID != r.UploadID || e.Origin == AccrualCarried {
			continue
		}
		if _, _, open := e.openSize(); !open {
			continue
		}
		switch key, err := canonicalLocation(e.Location); {
		case err != nil:
		case key == "":
			unlocated = append(unlocated, e)
		case key == loc:
			here = append(here, e)
		default:
			elsewhere = true
		}
	}
	if !elsewhere {
		here = append(here, unlocated...)
	}
	for _, e := range here {
		projects[e.Project] = true
	}
	switch len(projects) {
	case 0:
		return fmt.Sprintf("the budget store has no open entry of upload %q under %q to take its project from", r.UploadID, loc), nil
	case 1:
	default:
		return fmt.Sprintf("upload %q's open entries under %q are in more than one project (%s)", r.UploadID, loc,
			strings.Join(quoteAll(slices.Sorted(maps.Keys(projects))), ", ")), nil
	}
	c, recorded := config.StorageClassStandard, ""
	if parsed, err := pricingfallback.ParseStorageClass(class); err == nil {
		c = parsed
	} else {
		recorded = class
	}
	region := r.Region
	for _, e := range here {
		if e.Region != "" {
			region = e.Region
			break
		}
	}
	chunks := r.Chunks
	e := AccrualEntry{
		ID: id, Project: here[0].Project, UploadID: r.UploadID, Location: loc,
		Class: c, RecordedClass: recorded, Region: region,
		StoredBytes: r.Bytes, Objects: r.Objects,
		MinDays: pricingfallback.MinStorageDays(c),
		Start:   at, AccrueFrom: at, Origin: AccrualRebalanced, Chunks: &chunks,
	}
	if r.Small != nil { // #2608: each chunk billed as S3 bills it
		small := *r.Small
		e.Small = &small
	}
	// #3083: its whole size from the balance's first store, recorded at the
	// record (Resumed), which makes the document format 3.
	e.storedBefore(r.StoredFrom, nil)
	price(&e)
	if err := e.Validate(); err != nil {
		return "", fmt.Errorf("record the balance of upload %q: open an entry for its new chunks: %w", r.UploadID, err)
	}
	l.Entries = append(l.Entries, e)
	return "", nil
}

// requestsOf is what reqs cost for an entry like e: its PUTs and GETs of
// data at e's class's request prices, those of STANDARD objects (its
// manifests) and its LISTs at STANDARD's, and what it read at e's class's
// retrieval price, the table's, under the contract.
func (p accrualPricer) requestsOf(e *AccrualEntry, reqs AccrualRequests) pricelist.Amount {
	priced := config.StorageClass(cmp.Or(e.RecordedClass, string(e.Class)))
	std := config.StorageClassStandard
	return p.contract.Rate(priced, pricingfallback.ComponentRequests, "PUT", pricingfallback.PutRequestPrice(e.Class)).Cost(float64(reqs.Puts) / 1000).
		Plus(p.contract.Rate(std, pricingfallback.ComponentRequests, "LIST", pricingfallback.PutRequestPrice(std)).Cost(float64(reqs.Lists) / 1000)).
		Plus(p.contract.Rate(priced, pricingfallback.ComponentRequests, "GET", pricingfallback.GetRequestPrice(e.Class)).Cost(float64(reqs.Gets) / 1000)).
		Plus(p.contract.Rate(std, pricingfallback.ComponentRequests, "PUT", pricingfallback.PutRequestPrice(std)).Cost(float64(reqs.StandardPuts) / 1000)).
		Plus(p.contract.Rate(std, pricingfallback.ComponentRequests, "GET", pricingfallback.GetRequestPrice(std)).Cost(float64(reqs.StandardGets) / 1000)).
		Plus(p.contract.Rate(priced, pricingfallback.ComponentRetrieval, "", pricingfallback.RetrievalPricePerGB(e.Class, "")).Cost(float64(reqs.RetrievedBytes) / (1 << 30)))
}

// rebalanced prices e, the entry a balance opens for its new chunks, at at:
// its storage as an entry reconcile opens is priced (adopt), the AWS Price
// List's price where it answers, and its one-time cost the balance's
// requests (requestsOf).
func (p accrualPricer) rebalanced(e *AccrualEntry, prem premiums, at time.Time, reqs AccrualRequests) {
	p.adopt(e, 0, prem, at)
	e.OneTime = p.requestsOf(e, reqs)
}

// recordRebalance writes r (savePlannedLocked), dated at the store's time,
// its first store moved onto the store's clock (#3083), planned again on each fresh read of the store, so a replay, or another
// writer's close of the same chunks, isn't counted twice. It refuses a
// ledger that can't be used.
func (b *accrualBook) recordRebalance(ctx context.Context, r AccrualRebalance) (RebalanceReport, error) {
	if _, _, err := r.validate(); err != nil {
		return RebalanceReport{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.unusableLocked(); err != nil {
		return RebalanceReport{}, fmt.Errorf("record the balance of upload %q: the accrual ledger can't be used: %w", r.UploadID, err)
	}
	at := b.storeNowLocked()
	if !r.StoredFrom.IsZero() {
		// #3083: on the store's clock, as at is, so the two are on one.
		r.StoredFrom = r.StoredFrom.Add(b.skew)
	}
	pricer := b.pricer
	pricer.live = b.lookup.at(ctx)
	var rep RebalanceReport
	wrote, _, err := b.savePlannedLocked(ctx, func(l AccrualLedger) (AccrualLedger, bool, error) {
		prem := observedPremiums(l.Entries)
		planned, pr, err := planRebalance(l, r, at, func(e *AccrualEntry) { pricer.rebalanced(e, prem, at, r.Requests) })
		rep = pr
		changed := pr.Opened != nil || pr.Vacated != nil && len(pr.Vacated.Closed) > 0
		return planned, changed, err
	})
	if err != nil {
		return RebalanceReport{}, fmt.Errorf("record the balance of upload %q: %w", r.UploadID, err)
	}
	rep.Written = wrote
	return rep, nil
}

// RecordRebalance records r, what `balance --execute` did to an upload once
// its manifest is stored (#1473): an entry of its own for the new chunks, and
// closes of the chunks it vacated, dated at the budget store's time, and
// saved with a compare-and-swap, as every save is. The report says what it
// opened and closed, and why it opened nothing.
func (m *Manager) RecordRebalance(ctx context.Context, r AccrualRebalance) (RebalanceReport, error) {
	return m.accrualBook().recordRebalance(ctx, r)
}
