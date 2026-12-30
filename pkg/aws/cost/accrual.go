package cost

// The accrual ledger (#1444, #1472): what CargoShip's stored data costs over
// time, as S3 bills it, in place of one month of storage recorded once per
// upload. This file is the model and its arithmetic only, with no I/O. The
// store is accrual_store.go; adoption of legacy records, and the Manager's
// writes of an entry with each record, are accrual_adopt.go. The legacy
// ledger is written as before. A cost budget is enforced on the accrual
// ledger (#1475, gate.go), and the volume quota on the legacy ledger's
// records.
//
// An entry is one upload's data in one storage class. Its storage accrues
// from its start at the rate frozen when it was recorded (P11) until closes
// (deletions, #1473) end it. The cost of a window [from, to) is:
//   - its storage, over the overlap of each stored span with the window,
//     prorated by UTC calendar month (P10), as S3 bills byte-hours;
//   - its requests, booked at its start;
//   - its early-deletion charges, booked at each close before the class's
//     minimum storage duration;
//   - the settled days of each project's digest that fall in the window.
//
// Settlement folds the accrued past into a per-project daily digest, so the
// entries stay bounded by the data still stored. It never drops an open
// entry.

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// AccrualOrigin says how an accrual entry came to be.
type AccrualOrigin string

// The origins of an accrual entry.
const (
	// AccrualFromRecord is an entry written with its legacy record, by the
	// command that stored the data.
	AccrualFromRecord AccrualOrigin = "record"
	// AccrualAdopted is an entry made from a legacy record that had none: one
	// a release before the accrual ledger wrote.
	AccrualAdopted AccrualOrigin = "adopted"
	// AccrualCarried is an entry made from a project's carried totals
	// (#1275), the records a trim folded away.
	AccrualCarried AccrualOrigin = "carried"
	// AccrualReconciled is an entry `budget reconcile` opened from an S3
	// listing (#1477).
	AccrualReconciled AccrualOrigin = "reconcile"
	// AccrualRebalanced is an entry `balance --execute` opened for the chunks
	// it wrote (#1473): a cohort of its upload's data, named by Chunks.
	AccrualRebalanced AccrualOrigin = "rebalance"
	// AccrualByHand is an entry a change by hand opened (#2036), which its
	// Hand says: a re-attribute's continuation of another project's entry
	// (`budget entry reattribute`), or data `budget reconcile --attribute`
	// attributed to a project.
	AccrualByHand AccrualOrigin = "hand"
)

// CloseReason says what closed part of an accrual entry.
type CloseReason string

// The reasons part of an entry is closed (#1473).
const (
	// CloseDelete is `delete` of the upload.
	CloseDelete CloseReason = "delete"
	// ClosePrune is `dataset prune`, which deletes the objects no kept version
	// names.
	ClosePrune CloseReason = "prune"
	// CloseScuttle is `scuttle` or `ghostship scuttle --purge-data`.
	CloseScuttle CloseReason = "scuttle"
	// CloseReconcile is `budget reconcile`, which found the data gone or
	// changed.
	CloseReconcile CloseReason = "reconcile"
	// CloseRebalance is `balance --execute`, which deletes the chunks it
	// vacated.
	CloseRebalance CloseReason = "rebalance"
	// CloseHand is a change by hand (#2036), which the close's Hand says:
	// `budget entry close`, or `budget entry reattribute`'s close of the
	// entry whose data another project's continuation then stands for.
	CloseHand CloseReason = "hand"
)

// Where an entry's rate came from, for AccrualRate.Source.
const (
	// RateLive is the AWS Price List.
	RateLive = "live"
	// RateTable is the fallback table (pricingfallback), dated by
	// AccrualRate.VerifiedOn.
	RateTable = "table"
	// RateCustom is a price override (cost_control.pricing.price_overrides).
	RateCustom = "custom"
	// RateHighest is the fallback table's highest storage price, for a class
	// it has no price for (pricingfallback.StoragePriceErringHigh), which
	// errs high.
	RateHighest = "highest"
	// RateRegional is the price of an adopted record the AWS Price List
	// didn't price, scaled from the table's by its record's cost or the
	// ledger's evidence. A record outside us-east-1 (the table's region)
	// that cost more than the table prices it at is scaled as far as it was
	// dearer, erring high, and its storage price raised as far as the
	// ledger's entries priced from the Price List show its region's dearer
	// (observedPremiums), up to its class's maxRegionalPremium. A record in
	// us-east-1 is raised by them no further than its record's cost scales
	// the table's. A price the Price List gives is RateLive, whatever the
	// evidence. A provisional adoption (AccrualEntry.Provisional) is priced
	// so until the Price List answers a save for it.
	RateRegional = "regional"
)

// AccrualRate is the prices an entry accrues at, frozen when it was recorded
// (P11): USD per GB-month for storage, at list and net of the contract
// pricing (#1391). Budgets are enforced on net.
type AccrualRate struct {
	// List and Net are the entry's class's storage price.
	List float64 `json:"list"`
	Net  float64 `json:"net"`
	// StandardList and StandardNet are STANDARD's storage price, which S3
	// bills GLACIER's and DEEP_ARCHIVE's 8 KB an object at (#1445).
	StandardList float64 `json:"standard_list,omitempty"`
	StandardNet  float64 `json:"standard_net,omitempty"`
	// MonitoringList and MonitoringNet are INTELLIGENT_TIERING's monitoring
	// fee, per 1,000 objects a month.
	MonitoringList float64 `json:"monitoring_list,omitempty"`
	MonitoringNet  float64 `json:"monitoring_net,omitempty"`
	// Source is where the storage price came from: RateLive, RateTable,
	// RateCustom, RateHighest or RateRegional.
	Source string `json:"source"`
	// PricedAt is when the prices were taken.
	PricedAt time.Time `json:"priced_at"`
	// VerifiedOn is the fallback table's date (pricingfallback.VerifiedOn)
	// when a price came from it.
	VerifiedOn string `json:"verified_on,omitempty"`
	// Discounts names the discounts and price overrides that made Net.
	Discounts []string `json:"discounts,omitempty"`
}

// AccrualClose is a deletion of some or all of an entry's data (#1473). It
// covers only what S3 confirmed deleted.
//
// A whole close (Whole) ends the entry, whatever its byte count: an entry
// priced on raw bytes never adds up to the stored bytes a listing measures. A
// partial close (a prune) gives what it deleted (StoredBytes, Objects) and
// what its listing found left (RemainingBytes, RemainingObjects), in bytes
// and in objects: a listing has both, and Validate requires both. It closes
// the fraction deleted ÷ listed of what is open, and the entry then accrues
// on what is left, as measured. A dimension a close doesn't give follows the
// other's fraction instead, and a partial close that lists nothing closes
// nothing (both err high).
//
// A close dated before the entry's settled accrual (AccrueFrom: another
// writer's clock, or a merge after a settlement) is taken at AccrueFrom, since
// the digest already holds the storage before it, and the rest of the
// minimum is booked there. Settle marks each close it folds (Settled), and a
// settled close books no early deletion again: the digest holds it. A late
// prune dated before a settled one can then charge a little more than S3
// bills at most (about 5%), since the settled prune's charge was priced on
// what was open before the late one; it errs high, and is accepted.
type AccrualClose struct {
	// ID identifies the close, so concurrent writers' closes merge as a set.
	ID string `json:"id"`
	// At is when the data was deleted.
	At time.Time `json:"at"`
	// Whole closes the whole entry.
	Whole bool `json:"whole,omitempty"`
	// StoredBytes and Objects are what a partial close deleted.
	StoredBytes int64 `json:"stored_bytes,omitempty"`
	Objects     int64 `json:"objects,omitempty"`
	// RemainingBytes and RemainingObjects are what a partial close's listing
	// found left.
	RemainingBytes   int64 `json:"remaining_bytes,omitempty"`
	RemainingObjects int64 `json:"remaining_objects,omitempty"`
	// Raw marks a partial close in raw bytes, not a listing's: a resume's
	// close of what it deleted of a class it recorded on its raw size
	// (DeletedClass.Raw, #2115 review). Its sizes can't be compared with what
	// a listing measures, so it closes the share of what is open that it
	// deleted, in each dimension, and leaves the rest on the size it was on
	// (split): an entry on its raw size stays on it (measured), and a
	// reconcile measures it then, booking nothing deleted but missing
	// objects (resize). Read as a listing's, it made the entry measured on
	// its raw remainder, and the reconcile booked the gap between that and
	// what S3 stores as deleted.
	Raw bool `json:"raw,omitempty"`
	// Reason is what deleted the data.
	Reason CloseReason `json:"reason"`
	// By names the writer that deleted it.
	By string `json:"by,omitempty"`
	// Settled marks a close whose effect, its early deletion with it, is in
	// its project's digest.
	Settled bool `json:"settled,omitempty"`
	// SettledFrom is where the entry's unsettled accrual started (its
	// accrueFrom) when Settle folded the close: the close took effect there
	// if it was dated before it (timeline), and its early deletion was
	// booked there. Zero on a close not settled. A re-price replays each
	// settlement from it (AccrualEntry.folded).
	SettledFrom time.Time `json:"settled_from,omitzero"`
	// Hand is the change by hand a close of reason CloseHand is (#2036),
	// zero on every other close.
	Hand AccrualHand `json:"hand,omitzero"`
	// Duplicate marks a reconcile's close of a count another of the
	// upload's entries makes too (ReconcileCountedTwice, #2480, #2532): the
	// data is still stored, and counted there, so nothing was deleted, and
	// the close books no early deletion (timeline). A build that doesn't know it drops
	// it, and books the early deletion, as v0.53.0 did: it errs high, so a
	// document that holds it is still format 1 (AccrualEntry.format).
	Duplicate bool `json:"duplicate,omitempty"`
}

// AccrualEntry is one upload's data in one storage class, accruing over time
// (#1472). An --auto-tier upload has one entry per class, as it has one
// legacy record per class (#1497).
type AccrualEntry struct {
	// ID is the entry's legacy record's identity (AccrualID), so a record and
	// its entry always match.
	ID string `json:"id"`
	// Project and UploadID are the record's.
	Project  string `json:"project"`
	UploadID string `json:"upload_id"`
	// Location is the upload's s3://bucket/prefix; empty when it isn't known
	// (an adopted entry).
	Location string `json:"location,omitempty"`
	// Class is the storage class the entry is priced by, one CargoShip
	// models (pricingfallback.Classes).
	Class config.StorageClass `json:"class"`
	// RecordedClass is the class the record named when CargoShip doesn't
	// model it (REDUCED_REDUNDANCY, which an old config could name). Class is
	// then STANDARD, whose billing rules (no minimum size or duration) are
	// RRS's too, and the rate must be the recorded class's own price, or one
	// that errs high. Empty otherwise.
	RecordedClass string `json:"recorded_class,omitempty"`
	Region        string `json:"region"`
	// RawBytes is the data protected, the record's SizeBytes: what the volume
	// quota counts. 0 on a reconcile entry (AccrualReconciled), a balance's
	// (AccrualRebalanced) and an attribution (AccrualByHand), which stand for
	// no record: their data was counted by its upload's record, or by none.
	// A continuation's (AccrualByHand) is its entry's open size where that
	// entry was priced on its raw size, so that it is priced, and reconciled,
	// as its entry was; the volume quota is the legacy records', which keep
	// their project (#2036).
	RawBytes int64 `json:"raw_bytes"`
	// StoredBytes is what S3 stores for it (#1702); 0 is not measured, and
	// the entry then accrues on RawBytes (PricedBytes).
	StoredBytes int64 `json:"stored_bytes,omitempty"`
	// Objects is how many data objects it is stored as; 0 is not known, and
	// the entry is priced as AssumedObjects of its size.
	Objects int64       `json:"objects,omitempty"`
	Rate    AccrualRate `json:"rate"`
	// OneTime is the upload's requests, booked at Start.
	OneTime pricelist.Amount `json:"one_time"`
	// MinDays is the class's minimum storage duration when the entry was
	// recorded (pricingfallback.MinStorageDays): at least the class's today,
	// and at most MaxMinDays.
	MinDays int `json:"min_days,omitempty"`
	// Start is when the upload was recorded, the record's timestamp, or, for
	// an entry whose data was stored before its record (Resumed), when that
	// began: when a resumed upload's first run started (#2199), or when the
	// recording run first stored data (#3011). The minimum storage duration
	// counts from the record (recordedAt).
	Start time.Time `json:"start"`
	// StoreAt is when the record was made by the budget store's clock, as
	// the recording host's book reckoned it from the store's own time, an S3
	// response's Date header (accrualBook.storeClock, #3044 review, round
	// 3). It is zero when that wasn't known: a local store, which has no
	// clock of its own; a book that hadn't read the store's time; an
	// adopted entry; one a build before v0.57.0 wrote. A reservation's
	// times are the store's, so the gate judges whether a record settles one
	// by StoreAt, and by its host's clock, with a day's slack, without it
	// (recordTime).
	StoreAt time.Time `json:"store_at,omitzero"`
	// AccrueFrom is where the entry's unsettled accrual starts: Start, or the
	// settlement boundary once its past is in its project's digest.
	AccrueFrom time.Time      `json:"accrue_from"`
	Closes     []AccrualClose `json:"closes,omitempty"`
	Origin     AccrualOrigin  `json:"origin"`
	// Left is what became of the entry's legacy record once it left the
	// legacy ledger, as adoption found it: empty while the record is there,
	// and again once it is back (a v0.14.0 save, or a backup of the store
	// restored, brings back records trimmed since). The entry stands for its
	// record either way.
	Left AccrualLeft `json:"left,omitempty"`
	// Provisional marks an adoption the AWS Price List didn't answer the
	// save for: stored all the same, so the ledger stands for its record
	// whatever becomes of the record, at the prices of an adoption the Price
	// List won't answer (regional). The first save the Price List prices its
	// region and class for re-prices it once, from Start, and clears it
	// (reprice). nil on every other entry.
	Provisional *AccrualProvisional `json:"provisional,omitempty"`
	// Chunks is the cohort the entry stands for (#1473): the data objects of
	// its upload named as `balance --execute` names the chunks it writes,
	// shard-N/chunk-rebalance-M.tar[.zst], with M in the range. It is set on
	// a balance's entry (AccrualRebalanced), and on one a reconcile opens for
	// that cohort's data in another class. nil on an entry of the upload's
	// own data, which stands for every other data object of it, a balance
	// chunk no open entry's range holds among them (cohort.go).
	Chunks *ChunkRange `json:"chunks,omitempty"`
	// Small is the entry's data objects under 128 KB, their count and bytes,
	// when its record knew each object's size (#2198). Each object is then
	// billed at its class's minimum size, and INTELLIGENT_TIERING's fee
	// charged on each of 128 KB or more, as S3 bills them. Once part of the
	// entry is closed, which objects are left isn't known, and what is left,
	// or closed, is billed as if as many of its small objects as can be are
	// among them (pricingfallback.SmallObjects.Bound), erring high. nil when
	// not known: the minimum is then applied to the average object size,
	// which errs low on a mix of sizes, and the fee charged on as many
	// objects as the bytes can hold (pricingfallback.MonitoredAtMost), which
	// errs high. A build before v0.53.0 doesn't read it, and bills the entry
	// so.
	Small *pricingfallback.SmallObjects `json:"small_objects,omitempty"`
	// Repricings are the changes of the entry's rate that `budget reconcile`
	// found (#1883), in the order of their At: from each one's At on, what
	// the entry stores accrues at its Rate, and Rate until the first. Each
	// is priced from the AWS Price List, or a price override, never from the
	// fallback table. The entry keeps its one Start, so its minimum storage
	// duration counts from there whatever its rate. A carried entry's only
	// one caps it at its ceiling (#2280, recapCarried).
	Repricings []AccrualRepricing `json:"repricings,omitempty"`
	// Hand is the change by hand an entry of origin AccrualByHand was opened
	// by (#2036), zero on every other entry.
	Hand AccrualHand `json:"hand,omitzero"`
	// Resumed is, for the entry of an upload whose data was stored before
	// its record, what was stored then: what a resume's interrupted runs had
	// stored (#2199), or, once the recording run's first store is known, its
	// whole size from then (#3011). Start is then when the first of it was
	// stored, and the entry stores Resumed's size from Start until
	// Resumed.At, its record, and its own size from then on. nil on an entry
	// recorded from its record's time.
	Resumed *AccrualResumed `json:"resumed,omitempty"`
}

// AccrualResumed is what of an upload's data was stored before its record
// was made, which S3 billed from then though no record counted it: what a
// resumed upload's interrupted runs had stored before the resume recorded
// it (#2199), and what the recording run itself stored from its first store
// on (#3011).
//
// Storage is booked from the entry's Start, the earliest any of it was
// stored: that errs high, by what was stored later, as the run went on, and
// by what a run after the first stored before an interruption of its own.
// The minimum storage duration counts from At, when the last of the data
// was stored, and the upload's requests are booked there, as for an upload
// recorded at At. S3 counts each object's minimum from when that object was
// stored, so counted from Start, data deleted before its minimum would book
// the rest of the minimum from too early, which errs low in the window that
// holds the deletion. Counted from At, it books more early deletion than S3
// bills, by at most the entry's size over [Start, At), and only for a class
// with a minimum deleted before it ends, which errs high.
//
// A build before v0.53.0 doesn't read it: it books the entry's whole size
// from Start, and its minimum and requests from there, which books early
// deletion low; a document that holds it is format 2 (AccrualEntry.format).
// A build from v0.53.0 to v0.56.0 doesn't read Earlier: it books
// StoredBytes from Start, which errs high, by what the resume's own run
// stored, over the interruption.
type AccrualResumed struct {
	// At is when the upload was recorded: its record's time, after the
	// entry's Start.
	At time.Time `json:"at"`
	// StoredBytes and Objects are the size the entry stores before At, from
	// Earlier.Until, or from Start when Earlier is nil, on the basis it
	// accrues on (PricedBytes), and its data objects (0 is not known:
	// AssumedObjects of its size). Each is no more than the entry's own,
	// which it stores from At. For an upload whose recording run's first
	// store is known (#3011), they are the entry's own: its whole size from
	// then, erring high by what the run stored later.
	StoredBytes int64 `json:"stored_bytes"`
	Objects     int64 `json:"objects,omitempty"`
	// Earlier is, for a resume whose own run began storing after the
	// upload's first run started, what the interrupted runs alone had
	// stored until then (#3011): the entry stores it from Start until
	// Earlier.Until, and StoredBytes from then until At. nil for none: the
	// entry stores StoredBytes from Start. A build that doesn't read it
	// books StoredBytes from Start, which errs high.
	Earlier *AccrualEarlier `json:"earlier,omitempty"`
}

// AccrualEarlier is what a resumed upload's interrupted runs alone had
// stored until its resume's own run began storing (AccrualResumed.Earlier,
// #3011).
type AccrualEarlier struct {
	// Until is when the resume's own run began storing: after the entry's
	// Start, and before its record (AccrualResumed.At).
	Until time.Time `json:"until"`
	// StoredBytes and Objects are what the interrupted runs had stored, on
	// the basis the entry accrues on, each no more than the
	// AccrualResumed's (0 objects is not known: AssumedObjects of its
	// size).
	StoredBytes int64 `json:"stored_bytes"`
	Objects     int64 `json:"objects,omitempty"`
}

// AccrualRepricing is a change of an entry's rate at At: the price
// `budget reconcile` found at its snapshot, which differed from the rate in
// force (#1883). It changes no stretch before At, so a rate is still frozen
// once it applies (P11), and the price change shows as a dated change.
type AccrualRepricing struct {
	// ID identifies it, so concurrent writers' copies merge as a set:
	// reconcileID("reprice", entry, At).
	ID string `json:"id"`
	// At is the snapshot it was found at.
	At time.Time `json:"at"`
	// Rate is the rate from At on: Source RateLive or RateCustom.
	Rate AccrualRate `json:"rate"`
}

// AccrualProvisional is what a provisional adoption is re-priced with: its
// record's list cost in USD (0 for another currency), which floors its
// first month, as adoption's does (accrualPricer.floor). The record may have
// left the legacy ledger by then.
type AccrualProvisional struct {
	RecordedList float64 `json:"recorded_list"`
}

// AccrualLeft is what became of an entry's legacy record when it left the
// legacy ledger (adoptLegacy).
type AccrualLeft string

const (
	// AccrualLeftCarried is a record trimmed into its project's carried
	// totals (#1275), which its digest's Carried counts.
	AccrualLeftCarried AccrualLeft = "carried"
	// AccrualLeftGone is a record that left uncarried: a release before
	// v0.47.0 trimmed it by dropping it, or the store was wiped.
	AccrualLeftGone AccrualLeft = "gone"
)

// AccrualCost is what accrued over a window, at list prices and net.
type AccrualCost struct {
	// Storage is the storage, the minimum sizes, the archive overhead and
	// Intelligent-Tiering's monitoring fee.
	Storage pricelist.Amount `json:"storage,omitzero"`
	// Requests is the requests of the uploads recorded in the window.
	Requests pricelist.Amount `json:"requests,omitzero"`
	// EarlyDeletion is the charges for data deleted before its class's
	// minimum storage duration, in the window that holds each deletion.
	EarlyDeletion pricelist.Amount `json:"early_deletion,omitzero"`
}

// Total is c's components added.
func (c AccrualCost) Total() pricelist.Amount {
	return c.Storage.Plus(c.Requests).Plus(c.EarlyDeletion)
}

// Plus returns c and o added, component by component.
func (c AccrualCost) Plus(o AccrualCost) AccrualCost {
	return AccrualCost{
		Storage:       c.Storage.Plus(o.Storage),
		Requests:      c.Requests.Plus(o.Requests),
		EarlyDeletion: c.EarlyDeletion.Plus(o.EarlyDeletion),
	}
}

// AccrualDigest is a project's settled accrual: what it accrued on each UTC
// day before SettledThrough, keyed by the day (2006-01-02). It is exact for
// every window bounded by UTC midnights, which every budget window is (P10);
// a window starting within a day takes that whole day (Cost).
type AccrualDigest struct {
	SettledThrough time.Time              `json:"settled_through"`
	Days           map[string]AccrualCost `json:"days,omitempty"`
	// Dropped is the entries settlement dropped, sorted by id and each once,
	// so a legacy record whose entry is gone isn't adopted a second time, and
	// a stale copy of the entry isn't counted. Adoption prunes one once its
	// record has left the legacy ledger, counting it in Carried when it was
	// carried; settlement keeps none whose record had already left (Left),
	// which adoption has counted.
	Dropped []AccrualDropped `json:"dropped,omitempty"`
	// Carried is the project's legacy carried totals (#1275) as adoption
	// last saw them, every record of which the ledger stands for: by an
	// entry whose record was trimmed into them (Left carried), a dropped one,
	// or a carried entry for the records no entry stood for (adoptLegacy).
	Carried AccrualSeen `json:"carried,omitzero"`
	// CarriedPeak is the most the carried totals have held since they last
	// started again, when that is more than Carried. Totals that shrink and
	// keep their first record were rolled back (a backup of the store
	// restored): the ledger stands for every record CarriedPeak counts, so
	// the records carried again up to it are counted already.
	CarriedPeak AccrualSeen `json:"carried_peak,omitzero"`
	// Recorded is the records of the command that stored an upload
	// (AccrualFromRecord) that settlement dropped, each as the upload and
	// location it recorded, sorted and each once (#2587). budget reconcile
	// takes a record of an upload at a location as proof, open or closed,
	// that nothing of it is under a rooted root there (#2141): since v0.52.0
	// no storing command stores under one. A class change or a move closes
	// that record, and once settlement dropped it, nothing in the ledger said
	// so, and the upload was listed again and, under a policy whose
	// s3:ListBucket doesn't cover the rooted prefixes, held. One is kept for
	// as long as an open entry of its upload is in the ledger, in any
	// project, which is all reconcile asks of it (keepRecorded), so there are
	// never more than the open entries' records. Records settled before this
	// field have none.
	//
	// v0.53.0 reads a document that holds it as one without it, and its save
	// writes every document it doesn't find unchanged again without it. That
	// only makes reconcile list the upload again, and hold it as before,
	// never close it, so the field leaves the document's format as it was
	// (docFormat).
	Recorded []AccrualRecorded `json:"recorded,omitempty"`
}

// AccrualRecorded is a record settlement dropped, as its project's digest
// keeps it (AccrualDigest.Recorded): the upload it recorded and where, as
// the entry's Location gave it.
type AccrualRecorded struct {
	UploadID string `json:"upload_id"`
	Location string `json:"location"`
}

// compareRecorded orders AccrualRecorded by upload, then location.
func compareRecorded(a, b AccrualRecorded) int {
	return cmp.Or(strings.Compare(a.UploadID, b.UploadID), strings.Compare(a.Location, b.Location))
}

// peak is the most d's carried totals have held since they last started
// again: CarriedPeak, widened by Carried.
func (d AccrualDigest) peak() AccrualSeen {
	return d.CarriedPeak.widen(d.Carried)
}

// AccrualSeen is a project's legacy carried totals as adoption saw them: how
// many records they hold, their raw bytes, and their first and last records'
// times.
type AccrualSeen struct {
	Records int       `json:"records"`
	Bytes   int64     `json:"bytes"`
	First   time.Time `json:"first"`
	Last    time.Time `json:"last"`
}

// seenOf is c as adoption sees it: zero when c carries no record.
func seenOf(c CarriedTotals) AccrualSeen {
	if c.Records <= 0 {
		return AccrualSeen{}
	}
	return AccrualSeen{Records: c.Records, Bytes: carriedBytes(c), First: c.First.UTC(), Last: c.Last.UTC()}
}

// restarts reports whether s, the carried totals now, started again since
// peak, the most they held: they hold no record (a release before v0.47.0
// saved, which drops them, or a v0.14.0 save), or their first record is
// later than peak's (a trim folded only records newer than any peak holds).
// Totals that shrink and keep their first record, or start earlier, were
// rolled back, not started again.
func (s AccrualSeen) restarts(peak AccrualSeen) bool {
	return s.Records == 0 || s.First.After(peak.First)
}

// less is the records and bytes s holds beyond r, each at least 0.
func (s AccrualSeen) less(r AccrualSeen) recordCount {
	return recordCount{records: max(s.Records-r.Records, 0), bytes: max(s.Bytes-r.Bytes, 0)}
}

// widen is the most of s and r: the more records and bytes, the earlier
// first record and the later last. Totals that hold no record are none.
func (s AccrualSeen) widen(r AccrualSeen) AccrualSeen {
	switch {
	case s.Records <= 0:
		return r
	case r.Records <= 0:
		return s
	}
	first := s.First
	if r.First.Before(first) {
		first = r.First
	}
	return AccrualSeen{Records: max(s.Records, r.Records), Bytes: max(s.Bytes, r.Bytes), First: first, Last: latest(s.Last, r.Last)}
}

// spans reports whether a record at t is one s could carry: t is within
// [First, Last], both ends included.
func (s AccrualSeen) spans(t time.Time) bool {
	return s.Records > 0 && !t.Before(s.First) && !t.After(s.Last)
}

// validate reports why s aren't totals: a negative count, or records with no
// first time or a last before it.
func (s AccrualSeen) validate() error {
	if s.Records < 0 || s.Bytes < 0 || (s.Records > 0 && (s.First.IsZero() || s.Last.Before(s.First))) {
		return fmt.Errorf("%d records of %d bytes, %s to %s, aren't totals",
			s.Records, s.Bytes, s.First.UTC().Format(time.RFC3339), s.Last.UTC().Format(time.RFC3339))
	}
	return nil
}

// AccrualDropped is an entry settlement dropped, as its project's digest
// keeps it: what adoption needs to tell whether the entry's legacy record has
// been trimmed (Start, its record's time: AccrualEntry.recordedAt), and to
// count it then (RawBytes).
type AccrualDropped struct {
	ID       string        `json:"id"`
	Origin   AccrualOrigin `json:"origin"`
	RawBytes int64         `json:"raw_bytes"`
	Start    time.Time     `json:"start"`
}

// recordCount is a number of legacy records and their raw bytes.
type recordCount struct {
	records int
	bytes   int64
}

// plus is c with a record of bytes added.
func (c recordCount) plus(bytes int64) recordCount {
	return recordCount{records: c.records + 1, bytes: c.bytes + bytes}
}

// minus is c with a record of bytes taken away.
func (c recordCount) minus(bytes int64) recordCount {
	return recordCount{records: c.records - 1, bytes: c.bytes - bytes}
}

// dropped reports whether d dropped the entry id.
func (d AccrualDigest) dropped(id string) bool {
	_, found := d.droppedAt(id)
	return found
}

// droppedAt is where id is, or would go, in d.Dropped, and whether it is
// there.
func (d AccrualDigest) droppedAt(id string) (int, bool) {
	return slices.BinarySearchFunc(d.Dropped, id, func(x AccrualDropped, id string) int { return strings.Compare(x.ID, id) })
}

// clone is a copy of d that shares nothing with it.
func (d AccrualDigest) clone() AccrualDigest {
	d.Days, d.Dropped, d.Recorded = maps.Clone(d.Days), slices.Clone(d.Dropped), slices.Clone(d.Recorded)
	return d
}

// MaxMinDays is the longest minimum storage duration an entry may have: ten
// years, far beyond any class's.
const MaxMinDays = 3650

// AccrualLedger is the accrual state: the entries not yet settled away, and
// each project's digest.
type AccrualLedger struct {
	Entries []AccrualEntry
	Digests map[string]AccrualDigest
	// GlobalPeriod is the global budget's window (#1474), nil for lifetime.
	// It is here, not in the legacy global.json, because every release
	// rewrites that object in its own shape, dropping what it doesn't know
	// (R2). Only `budget set --global` sets it; a period this build doesn't
	// support counts as lifetime (WindowOf) and is kept as found. With no
	// global budget in the legacy store it means nothing.
	GlobalPeriod *config.BudgetPeriod
	// Sightings is when an --apply reconcile first listed each upload's
	// data under a location, in a class, that no project's budget counted
	// (#2036): sorted by location, upload and class, each once. It bounds
	// --attribute's TIME, and dates an --adopt of that data, once it is
	// plain untracked. It is kept until the data is gone from there, or
	// counted there. It is no project's, so an S3 store keeps it in
	// meta.json, as it does GlobalPeriod.
	Sightings []AccrualSighting
	// Reattributing is each re-attribute under way (#2036, #2058 review,
	// M1): its first save was made, and its second, which closes its entry,
	// wasn't. Sorted by entry and continuation, each once. An S3 store keeps
	// it in meta.json, which every save writes first, so two re-attributes
	// of one entry run at once can't both make their first save. A settle
	// drops one whose entry is closed or gone, or whose continuation is
	// closed, or settled into its project's digest: nothing is left to
	// finish (round 2).
	Reattributing []AccrualReattributing
	// Closing is each close by hand under way (#2058 review, round 2): its
	// save writes it, with the entry's close, which an S3 store writes after
	// meta.json, which holds it. Sorted by entry and close, each once. A
	// later change by hand drops one whose entry it finds closed or gone. A
	// settle keeps each: the close's own save settles, on S3, and its planned
	// ledger has the entry closed already (round 3).
	Closing []AccrualClosing
}

// AccrualID returns the id of the entry for legacy record r: a hash of its
// identity across writers (recordKey: job, file name and timestamp).
func AccrualID(r CostRecord) string {
	sum := sha256.Sum256([]byte(recordKey(r)))
	return hex.EncodeToString(sum[:16])
}

// NewAccrualEntry returns the entry for legacy record r, stored as objects
// objects (0 when not known), at rate, with the upload's requests oneTime. It
// takes the record's class (STANDARD when it has none), its raw size
// (SizeBytes, or SizeGB for a record that has only that), its stored size
// (StoredBytes, #1702), and its timestamp in UTC as its start. It has no
// Location: a record doesn't say where its data is.
//
// A class CargoShip doesn't model is kept in RecordedClass, and the entry is
// priced by STANDARD's rules (see RecordedClass), so a store holding one
// isn't refused. The caller prices it at that class's rate
// (pricingfallback.StoragePrice has REDUCED_REDUNDANCY's own), or higher.
func NewAccrualEntry(r CostRecord, objects int64, rate AccrualRate, oneTime pricelist.Amount, origin AccrualOrigin) AccrualEntry {
	class := config.StorageClassStandard
	var recorded string
	if r.StorageClass != "" {
		if c, err := pricingfallback.ParseStorageClass(r.StorageClass); err == nil {
			class = c
		} else {
			recorded = r.StorageClass
		}
	}
	raw := r.SizeBytes
	if raw == 0 && r.SizeGB > 0 {
		raw = int64(math.Round(r.SizeGB * (1 << 30)))
	}
	upload := r.JobID
	if upload == "" {
		upload = r.FileName
	}
	start := r.Timestamp.UTC()
	return AccrualEntry{
		ID:            AccrualID(r),
		Project:       r.ProjectID,
		UploadID:      upload,
		Class:         class,
		RecordedClass: recorded,
		Region:        r.Region,
		RawBytes:      raw,
		StoredBytes:   r.StoredBytes,
		Objects:       objects,
		Rate:          rate,
		OneTime:       oneTime,
		MinDays:       pricingfallback.MinStorageDays(class),
		Start:         start,
		AccrueFrom:    start,
		Origin:        origin,
	}
}

// PricedBytes is the size e's storage accrues on: StoredBytes when it was
// measured, RawBytes otherwise. It is the rule archivalRecord prices a
// record by (#1702).
func (e *AccrualEntry) PricedBytes() int64 {
	if e.StoredBytes > 0 {
		return e.StoredBytes
	}
	return e.RawBytes
}

// minimumEnd is when e's minimum storage duration ends: MinDays UTC days
// after its record (recordedAt), with MinDays taken as 0 to MaxMinDays
// (Validate refuses one outside it).
func (e *AccrualEntry) minimumEnd() time.Time {
	return e.recordedAt().UTC().AddDate(0, 0, min(max(e.MinDays, 0), MaxMinDays))
}

// recordedAt is when e's upload was recorded: its Start, or, for an entry
// whose data was stored before its record (Resumed), the record
// (Resumed.At), after its Start (#2199, #3011). For an entry a reconcile
// opened, it is when the reconcile opened it, the snapshot, after its Start
// for an adoption dated from its earliest object's LastModified (#3011
// review, round 2). Its minimum storage duration counts from it, its
// requests are booked at it, and a reconcile, an adoption or a deletion
// takes it for when its record was made, or the entry opened.
func (e *AccrualEntry) recordedAt() time.Time {
	if r := e.Resumed; r != nil {
		return r.At
	}
	return e.Start
}

// storedBefore makes e, the entry of a record made at its Start, store
// what was stored before the record: from, when the recording run first
// stored data (#3011), or, for a balance's entry, when the balance first
// stored a new chunk (#3083), and u, for a resume's record of a whole upload, what
// its interrupted runs stored from u.Since, when its first run started
// (#2199). Its minimum storage duration and requests stay at the record
// (recordedAt).
//   - From from on, e stores its whole size, erring high by what the run
//     stored later.
//   - From u.Since, until from, or until the record when from is zero, e
//     stores what u says the interrupted runs stored: no more than its own
//     size, and, where u doesn't know their objects, or e doesn't know its
//     own, all of e's.
//
// A from not before the record, as a clock skew between the writer and
// the store can give, is the record's: e books nothing before it. So is
// one not after u.Since, which no run of the upload stored before: e
// stores its whole size from u.Since. A u with no Since before the record,
// or no bytes, is none. With neither, e is recorded as an upload is, from
// its record.
func (e *AccrualEntry) storedBefore(from time.Time, u *ResumedUsage) {
	at := e.Start
	if !from.Before(at) {
		from = time.Time{}
	}
	if u == nil || u.Since.IsZero() || !u.Since.Before(at) || u.Bytes <= 0 {
		u = nil
	}
	whole := &AccrualResumed{At: at, StoredBytes: e.PricedBytes(), Objects: e.Objects}
	switch {
	case u == nil && from.IsZero():
		return
	case u == nil:
		e.Resumed = whole
		e.Start = from.UTC()
	case !from.IsZero() && !from.After(u.Since):
		e.Resumed = whole // stored whole, as far as is known, from the first run on
		e.Start = u.Since.UTC()
	default:
		objects := e.Objects
		if u.Objects > 0 && u.Objects < objects {
			objects = u.Objects
		}
		earlier := &AccrualEarlier{Until: from.UTC(), StoredBytes: min(u.Bytes, e.PricedBytes()), Objects: objects}
		switch {
		case from.IsZero(): // as #2199 books it: what they stored, until the record
			e.Resumed = &AccrualResumed{At: at, StoredBytes: earlier.StoredBytes, Objects: earlier.Objects}
		case earlier.StoredBytes == whole.StoredBytes && earlier.Objects == whole.Objects:
			e.Resumed = whole // they stored it all
		default:
			whole.Earlier = earlier
			e.Resumed = whole
		}
		e.Start = u.Since.UTC()
	}
	e.AccrueFrom = e.Start
}

// validateResumed reports why e's Resumed can't be booked: on an entry that
// isn't an upload's record, a continuation of one, one a reconcile opened
// (an adoption dated before its snapshot, #3011 review, round 2), or a
// balance's (its new chunks from its first store, #3083); recorded at or
// before its Start; or of a negative size, or one above e's own.
func (e *AccrualEntry) validateResumed() error {
	r := e.Resumed
	switch {
	case r == nil:
		return nil
	case e.Origin != AccrualFromRecord && e.Origin != AccrualByHand && e.Origin != AccrualReconciled && e.Origin != AccrualRebalanced:
		return fmt.Errorf("it records what a resume's interrupted runs stored, but a %s entry records no resume", e.Origin)
	case !r.At.After(e.Start):
		return fmt.Errorf("its resume's record at %s isn't after its start (%s)", r.At.UTC().Format(time.RFC3339Nano), e.Start.UTC().Format(time.RFC3339Nano))
	case r.StoredBytes < 0 || r.Objects < 0:
		return fmt.Errorf("what its interrupted runs stored has a negative size: %d bytes, %d objects", r.StoredBytes, r.Objects)
	case r.StoredBytes > e.PricedBytes() || r.Objects > e.Objects:
		return fmt.Errorf("what its interrupted runs stored, %d bytes in %d objects, is more than it stores, %d bytes in %d objects",
			r.StoredBytes, r.Objects, e.PricedBytes(), e.Objects)
	}
	x := r.Earlier
	switch {
	case x == nil:
		return nil
	case !x.Until.After(e.Start) || !x.Until.Before(r.At):
		return fmt.Errorf("its resume's own run began storing at %s, not between its start (%s) and its record (%s)",
			x.Until.UTC().Format(time.RFC3339Nano), e.Start.UTC().Format(time.RFC3339Nano), r.At.UTC().Format(time.RFC3339Nano))
	case x.StoredBytes < 0 || x.Objects < 0:
		return fmt.Errorf("what its interrupted runs stored before its resume's own run has a negative size: %d bytes, %d objects",
			x.StoredBytes, x.Objects)
	case x.StoredBytes > r.StoredBytes || x.Objects > r.Objects:
		return fmt.Errorf("what its interrupted runs stored before its resume's own run, %d bytes in %d objects, is more than it "+
			"stores from then until its record, %d bytes in %d objects", x.StoredBytes, x.Objects, r.StoredBytes, r.Objects)
	}
	return nil
}

// openedByAListing reports whether a reconcile opened e from its listing:
// an entry it opened (AccrualReconciled), or an --attribute entry
// (HandAttribute, #3065), which it opens by hand.
func (e *AccrualEntry) openedByAListing() bool {
	return e.Origin == AccrualReconciled || e.Origin == AccrualByHand && e.Hand.Op == HandAttribute
}

// listedIn reports whether a listing opened e: a reconcile
// (openedByAListing) or a balance (AccrualRebalanced), or, for a
// re-attribute's continuation, the entry it continues. A continuation says
// so itself (AccrualHand.ContinuesListed, #3088 review, round 7); one that
// doesn't, as a release before v0.57.0 wrote it, is listed as the entry it
// continues is, found in byID, the ledger's entries by id, and so on through
// a chain of re-attributes (round 8). Where that entry isn't in byID, as
// once settlement dropped it, the continuation's own record alone says. A
// nil byID reads each record alone.
func (e *AccrualEntry) listedIn(byID map[string]*AccrualEntry) bool {
	seen := map[string]bool{}
	for {
		switch {
		case e.openedByAListing() || e.Origin == AccrualRebalanced:
			return true
		case e.Origin != AccrualByHand || e.Hand.Op != HandReattribute:
			return false
		case e.Hand.ContinuesListed:
			return true
		case seen[e.ID]:
			return false // a cycle, which no save writes
		}
		seen[e.ID] = true
		x, ok := byID[e.Hand.Entry]
		if !ok {
			return false
		}
		e = x
	}
}

// ledgerEntriesByID is l's entries by id, the first of each (live), for
// listedIn.
func ledgerEntriesByID(l *AccrualLedger) map[string]*AccrualEntry {
	byID := make(map[string]*AccrualEntry, len(l.Entries))
	for i := range l.Entries {
		if _, ok := byID[l.Entries[i].ID]; !ok {
			byID[l.Entries[i].ID] = &l.Entries[i]
		}
	}
	return byID
}

// standsForARecord reports whether e is the entry of one legacy record (its
// id the record's AccrualID): one written with its record or adopted from
// it, not a carried or reconciled one.
func (e *AccrualEntry) standsForARecord() bool {
	return e.Origin == AccrualFromRecord || e.Origin == AccrualAdopted
}

// accrueFrom is where e's unsettled accrual starts: AccrueFrom, but never
// before Start.
func (e *AccrualEntry) accrueFrom() time.Time {
	if e.AccrueFrom.Before(e.Start) {
		return e.Start
	}
	return e.AccrueFrom
}

// accrualSpan is a stretch of time over which an entry stores bytes as
// objects objects, at rate. A zero to is open: it runs on.
type accrualSpan struct {
	from, to       time.Time
	bytes, objects int64
	rate           *AccrualRate
	// listed is what is open as a partial close's listing found it, or
	// what is left of that (listedRemainder): a listing that may hold
	// objects the entry's Small doesn't describe, so its
	// INTELLIGENT_TIERING fee is charged on as many objects as its bytes can
	// hold (#2275 review).
	listed bool
}

// accrualCharge is an early-deletion charge, booked at at by the close
// whose ID is close.
type accrualCharge struct {
	at     time.Time
	close  string
	amount pricelist.Amount
}

// timeline returns the spans e stores data over, in order, and its
// early-deletion charges. The last span is open unless e is fully closed.
// A span is at the rate in force over it (rateAt): spans split at each
// re-pricing (#1883), which changes the rate and nothing else.
//
// Closes apply in orderedCloses' order. A close takes effect at its At, or at
// the entry's settled accrual (accrueFrom) when it is dated before it: the
// digest already holds the storage before that, so the rest of the minimum is
// booked there. A settled close books no charge: its early deletion is in the
// digest. Nor does a re-attribute's (transfers), nor a duplicate's
// (Duplicate, #2480): its data is still stored, and another entry stands for
// it. A charge is the rest of the minimum, which counts from the
// entry's record (recordedAt) whatever the re-pricings, at the rate in force
// where the close takes effect: a later re-pricing changes no charge booked
// before it.
//
// An entry whose data was stored before its record (Resumed) stores what
// was stored then from Start until its record, and its own size from then
// (#2199, #3011): what a resume's interrupted runs alone stored until its
// own run began storing (Earlier), and then Resumed's size. A close dated
// before the record takes effect there, a re-attribute's too (#3088
// review, round 5): storage before the record stays with the project it was
// recorded under. Settle reads where each close takes effect (replay).
//
// Known, and accepted because it errs high: a late prune dated before a
// settled prune applies before it, by their At, though its charge is booked
// at the boundary. The settled prune's charge, folded into the digest, was
// priced on what was open before the late prune, so together they can
// charge a little more than S3 bills at most for deleting it all early
// (GLACIER_IR, 10 GiB: $0.127134 against $0.121290). It takes another
// writer's clock and a merge after a settlement.
func (e *AccrualEntry) timeline() ([]accrualSpan, []accrualCharge) {
	return e.replay(nil)
}

// replay is timeline. Where took isn't nil, it is given each of e's closes,
// in the order they apply (orderedCloses), with where it takes effect: a
// close the timeline doesn't apply, one that lists nothing or one after the
// close that closes the entry, where it would. settle reads it (#3088
// review, round 4).
func (e *AccrualEntry) replay(took func(c AccrualClose, at time.Time)) ([]accrualSpan, []accrualCharge) {
	var spans []accrualSpan
	var charges []accrualCharge
	cur := accrualSpan{from: e.Start.UTC(), bytes: e.PricedBytes(), objects: e.Objects}
	if r := e.Resumed; r != nil && r.At.After(e.Start) {
		// #2199: what the interrupted runs stored, until the resume's
		// record, and the whole upload from it. A close dated before the
		// record takes effect there (cur.from). #3011: what the recording
		// run stored before its record, and a resume's own run's from when
		// it began storing (Earlier).
		at := r.At.UTC()
		bytes, objects := min(max(r.StoredBytes, 0), cur.bytes), min(max(r.Objects, 0), cur.objects)
		if x := r.Earlier; x != nil && x.Until.After(cur.from) && x.Until.Before(at) {
			until := x.Until.UTC()
			spans = e.atRates(spans, accrualSpan{from: cur.from, to: until, bytes: min(max(x.StoredBytes, 0), bytes),
				objects: min(max(x.Objects, 0), objects)})
			cur.from = until
		}
		spans = e.atRates(spans, accrualSpan{from: cur.from, to: at, bytes: bytes, objects: objects})
		cur.from = at
	}
	lo := e.accrueFrom().UTC()
	minEnd := e.minimumEnd()
	closes := e.orderedCloses()
	for i, c := range closes {
		at := latest(c.At.UTC(), lo, cur.from)
		if took != nil {
			took(c, at)
		}
		closedBytes, closedObjects, leftBytes, leftObjects, ok := c.split(cur.bytes, cur.objects)
		if !ok {
			continue
		}
		if at.After(cur.from) {
			spans = e.atRates(spans, accrualSpan{from: cur.from, to: at, bytes: cur.bytes, objects: cur.objects})
		}
		if !c.Settled && !c.transfers() && !c.Duplicate && at.Before(minEnd) && (closedBytes > 0 || closedObjects > 0) {
			charges = append(charges, accrualCharge{
				at:     at,
				close:  c.ID,
				amount: e.monthlyAt(e.rateAt(at), closedBytes, closedObjects).Times(storageMonths(at, minEnd)),
			})
		}
		if leftBytes <= 0 && leftObjects <= 0 {
			for _, d := range closes[i+1:] {
				if took != nil {
					took(d, latest(d.At.UTC(), lo, at))
				}
			}
			return spans, charges // fully closed at at
		}
		cur = accrualSpan{from: at, bytes: leftBytes, objects: leftObjects, listed: cur.listed || c.listedRemainder()}
	}
	return e.atRates(spans, cur), charges
}

// listedRemainder reports whether what c leaves open is what a listing
// found (#2275 review): every partial close's but one in raw bytes (Raw),
// which leaves the share of what was open it didn't delete. A reconcile's
// resize lists the data as it is now, and a deletion (delete, prune,
// scuttle, balance) lists what is left after it, every data object under
// the upload's root. Either may hold objects the entry's set didn't: copies
// a direct upload before v0.44.0 left, which the budget doesn't count,
// objects a lifecycle rule moved into the class, or balance chunks no
// cohort's range holds. So what is left isn't shown to be part of that set,
// which SmallObjects.Bound's count of the objects INTELLIGENT_TIERING
// monitors assumes: from 990 objects of 4 KiB and 10 of 1 MiB, the 14 of
// 1 MiB a listing finds after the small ones were merged, or deleted beside
// 4 of 200,000 B it holds too, counted 10. #2428 review, round 2: a deletion
// was taken for part of the set, which billed that low. A change by hand
// (CloseHand) gives what is left too. What a raw close leaves is part of
// what was open, and listed when that was (timeline).
func (c AccrualClose) listedRemainder() bool {
	return !c.Whole && !c.Raw
}

// atRates is spans with s appended, split at each of e's re-pricings
// within it, each part at the rate in force over it.
func (e *AccrualEntry) atRates(spans []accrualSpan, s accrualSpan) []accrualSpan {
	for _, r := range e.orderedRepricings() {
		if at := r.At.UTC(); at.After(s.from) && (s.to.IsZero() || at.Before(s.to)) {
			part := s
			part.to, part.rate = at, e.rateAt(s.from)
			spans = append(spans, part)
			s.from = at
		}
	}
	s.rate = e.rateAt(s.from)
	return append(spans, s)
}

// orderedRepricings is e's re-pricings by their At, then ID (Validate
// requires them so, each later than the one before).
func (e *AccrualEntry) orderedRepricings() []AccrualRepricing {
	if slices.IsSortedFunc(e.Repricings, compareRepricings) {
		return e.Repricings
	}
	return slices.SortedStableFunc(slices.Values(e.Repricings), compareRepricings)
}

// compareRepricings orders re-pricings by their At, then ID.
func compareRepricings(a, b AccrualRepricing) int {
	return cmp.Or(a.At.Compare(b.At), strings.Compare(a.ID, b.ID))
}

// rateAt is the rate e accrues at at t: its latest re-pricing at or before
// t's (#1883), or Rate before any.
func (e *AccrualEntry) rateAt(t time.Time) *AccrualRate {
	r := &e.Rate
	var in time.Time
	for i := range e.Repricings {
		if at := e.Repricings[i].At; !at.After(t) && !at.Before(in) {
			r, in = &e.Repricings[i].Rate, at
		}
	}
	return r
}

// orderedCloses is e's closes in the order they apply, each id once (Validate
// refuses an id twice): by their At, except that an unsettled whole close is
// placed where it takes effect, latest(At, accrueFrom); at one instant,
// partial closes before whole ones, and a duplicate's (Duplicate) before
// the rest; then by ID.
//
// A whole close dated before a settled prune then closes what the prune
// left, rather than all of it, which would charge the pruned bytes' early
// deletion a second time; and at one instant a delete closes what a prune's
// listing left, whatever their ids. Partial closes keep the order of their
// At, because each one's listing measures what the ones before it left. A
// reconcile that ends a count made twice and closes the rest of what the
// entry counted writes both at its snapshot, the duplicate's listing what
// is open before the other (#2496 review, round 2). A build that doesn't
// know Duplicate orders them by ID, and may then leave open what the
// duplicate's listed, which errs high until a reconcile corrects it.
func (e *AccrualEntry) orderedCloses() []AccrualClose {
	lo := e.accrueFrom().UTC()
	order := func(c AccrualClose) time.Time {
		if c.Whole && !c.Settled {
			return latest(c.At.UTC(), lo)
		}
		return c.At.UTC()
	}
	whole := func(c AccrualClose) int {
		if c.Whole {
			return 1
		}
		return 0
	}
	other := func(c AccrualClose) int {
		if c.Duplicate {
			return 0
		}
		return 1
	}
	closes := slices.Clone(e.Closes)
	slices.SortStableFunc(closes, func(a, b AccrualClose) int {
		return cmp.Or(order(a).Compare(order(b)), cmp.Compare(whole(a), whole(b)), cmp.Compare(other(a), other(b)),
			strings.Compare(a.ID, b.ID))
	})
	seen := make(map[string]bool, len(closes))
	return slices.DeleteFunc(closes, func(c AccrualClose) bool {
		dup := seen[c.ID]
		seen[c.ID] = true
		return dup
	})
}

// split applies c to bytes stored as objects objects: what it closed and
// what is left. What is left is what c's listing found, in each dimension it
// lists; a dimension it doesn't list closes the other's fraction, and keeps
// the rest. A close in raw bytes (Raw) lists nothing a listing measured, so
// it closes its fraction in each dimension, exactly what it gives where that
// is what is open, and keeps the rest. ok is false for a partial close that
// lists nothing, which closes nothing.
func (c AccrualClose) split(bytes, objects int64) (closedBytes, closedObjects, leftBytes, leftObjects int64, ok bool) {
	if c.Whole {
		return bytes, objects, 0, 0, true
	}
	listedBytes := c.StoredBytes + c.RemainingBytes
	listedObjects := c.Objects + c.RemainingObjects
	if listedBytes <= 0 && listedObjects <= 0 {
		return 0, 0, bytes, objects, false
	}
	byBytes := fraction(c.StoredBytes, listedBytes)
	byObjects := fraction(c.Objects, listedObjects)
	if listedBytes <= 0 {
		byBytes = byObjects
	}
	if listedObjects <= 0 {
		byObjects = byBytes
	}
	closedBytes = int64(math.Round(float64(bytes) * byBytes))
	closedObjects = int64(math.Round(float64(objects) * byObjects))
	if c.Raw {
		if bytes == listedBytes {
			closedBytes = c.StoredBytes
		}
		if objects == listedObjects {
			closedObjects = c.Objects
		}
		return closedBytes, closedObjects, bytes - closedBytes, objects - closedObjects, true
	}
	leftBytes, leftObjects = c.RemainingBytes, c.RemainingObjects
	if listedBytes <= 0 {
		leftBytes = bytes - closedBytes
	}
	if listedObjects <= 0 {
		leftObjects = objects - closedObjects
	}
	return closedBytes, closedObjects, leftBytes, leftObjects, true
}

// fraction is part ÷ whole, 0 when whole isn't positive.
func fraction(part, whole int64) float64 {
	if whole <= 0 {
		return 0
	}
	return float64(part) / float64(whole)
}

// format is the oldest accrual format that holds e (#2306): 2 where a
// build of format 1, which knows neither Resumed nor Small and drops both
// when it rewrites the entry, would then bill it low, and 1 where it would
// bill it the same or higher, so a store of such entries is still shared
// with those builds.
//   - Resumed: without it, the minimum storage duration and the requests
//     count from the first run's start, not from the record, which books
//     early deletion low. And the entry's record is taken to have been made
//     then: budget reconcile then takes data recorded within its MinAge
//     for older (recentAt, written), and adoption matches the record
//     against the carried totals at the wrong time. Since #3011 every
//     record whose run's first store is known holds it, in any class: so
//     even in STANDARD, which has no minimum, a store this build records
//     an upload in is format 2, and no longer shared with v0.52.x or
//     v0.53.0. Its Earlier needs no other format: a build that doesn't
//     read it books more, from Start.
//   - Small, in a class that bills each object under 128 KB at 128 KB
//     (STANDARD_IA, ONEZONE_IA, GLACIER_IR; pricingfallback.BilledObjects):
//     without it the minimum is applied to the average size, a lower bound.
//     That holds with no small objects too: an object a listing finds beyond
//     the entry's count is billed at the minimum with it
//     (SmallObjects.Bound), and at the average without.
//   - Small in any other class: STANDARD and the archive classes bill no
//     object by it (GLACIER and DEEP_ARCHIVE add their overhead to every
//     object), and without it INTELLIGENT_TIERING's fee is charged on as
//     many objects as the bytes can hold (MonitoredAtMost), never fewer
//     than with it.
//
// A carried entry re-priced to its ceiling (#2280, recapCarried) is 2 too:
// a build of format 1 refuses any re-pricing of a carried entry, so it would
// find the document corrupt, where format 2 tells it a newer cargoship
// wrote it. Format 2 is v0.54.0's, which no earlier release reads.
//
// An entry a reconcile opened with Resumed, dated before the snapshot that
// opened it (openedByAListing), is 3: an adoption dated from its earliest
// object's LastModified (#3011 review, round 2) or, since #3065, from its
// first sighting, a move dated from its copy's LastModified or by
// --moved-at, or an --attribute entry. A build of format 2 refuses Resumed
// on an entry a reconcile opened, so it would find the document corrupt;
// and without it, an entry's Start is when the reconcile opened it, which
// its --min-age and a deletion's openedSince read, so they would take it
// for older than it is and close it, erring low. A build of format 2 reads
// an --attribute entry's Resumed as a resumed upload's, but its deletions
// still close data the listing saw stored. Format 3 is v0.57.0's, which no
// earlier release reads.
//
// So is a re-attribute's continuation of an entry a listing opened, or of
// such a continuation (AccrualHand.ContinuesListed, #3088 review, round 7),
// whether or not that entry was dated before its snapshot. A build of
// format 2 reads it as a continuation of an upload's own entry, and closes
// it on a deletion dated before the listing, erring low. On an S3 store it
// is in its own project's shard, which need hold nothing else of format 3,
// and settlement drops the entry it continues.
func (e *AccrualEntry) format() int {
	switch {
	case e.Resumed != nil && e.openedByAListing():
		return 3
	case e.Resumed != nil && e.Origin == AccrualRebalanced:
		// #3083: a balance's new chunks from its first store, before its
		// record. A build of format 2 refuses Resumed on a balance's entry,
		// so it would find the document corrupt.
		return 3
	case e.Origin == AccrualByHand && e.Hand.ContinuesListed:
		return 3
	case e.Resumed != nil:
		return 2
	case e.Small != nil && pricingfallback.MinBillableObjectBytes(e.Class) == pricingfallback.SmallObjectBytes:
		return 2
	case e.Origin == AccrualCarried && len(e.Repricings) > 0:
		return 2
	}
	return 1
}

// validateSmall reports why e's Small can't be its small objects: they are
// part of its own, and an entry whose objects aren't known has none to say.
func (e *AccrualEntry) validateSmall() error {
	if e.Small == nil {
		return nil
	}
	if e.Objects <= 0 {
		return errors.New("it records its small objects, but not how many objects it stores")
	}
	if err := e.Small.Validate(e.Objects, e.PricedBytes()); err != nil {
		return fmt.Errorf("its small objects: %w", err)
	}
	return nil
}

// openSmall is the small objects (Small, #2198) of what is open of e, for
// an entry that stands for it alone, a re-attribute's continuation (#2608):
// e's own where all of it is open, and otherwise small objects bounded from
// them (pricingfallback.SmallObjects.Part), which bill it as e bills it,
// and any part of it later deleted no lower than S3 bills that. nil where e
// records none, where none of it, or no object count, is open, and in
// INTELLIGENT_TIERING where what is open is what a partial close's listing
// found (accrualSpan.listed): e then charges its fee on as many objects as
// the bytes can hold, as an entry without them does. Without them the
// continuation was billed on its average object size, which bills a mix of
// sizes low in a class with a 128 KB minimum.
func (e *AccrualEntry) openSmall() *pricingfallback.SmallObjects {
	if e.Small == nil {
		return nil
	}
	spans, _ := e.timeline()
	if len(spans) == 0 {
		return nil
	}
	last := spans[len(spans)-1]
	if !last.to.IsZero() || last.objects <= 0 || last.listed && e.Class == config.StorageClassIntelligentTiering {
		return nil
	}
	s := e.Small.Part(e.Class, e.Objects, e.PricedBytes(), last.objects, last.bytes)
	return &s
}

// monthly is a calendar month of bytes stored as objects objects in e's
// class at e's rate, as S3 bills it and as EstimateArchivalCost prices it:
// the billed size (pricingfallback.BilledObjects) at the class's price, the
// archive classes' 8 KB an object at STANDARD's, and Intelligent-Tiering's
// monitoring fee. Each object is billed at the class's minimum where e knows
// its small objects (Small), and on the average where it doesn't (#2198).
func (e *AccrualEntry) monthly(bytes, objects int64) pricelist.Amount {
	return e.monthlyAt(&e.Rate, bytes, objects)
}

// monthlyAt is monthly at rate r, one of e's (rateAt).
func (e *AccrualEntry) monthlyAt(r *AccrualRate, bytes, objects int64) pricelist.Amount {
	return e.monthlyOf(r, bytes, objects, false)
}

// monthlyOf is monthlyAt, of what a partial close's listing found when
// listed (accrualSpan.listed): its INTELLIGENT_TIERING fee is then charged
// on as many objects as its bytes can hold (MonitoredAtMost), which errs
// high, as it is for an entry with no Small, since it may not be part of
// the set Small describes (#2275 review). Its storage is billed as
// monthlyAt bills it, never below the average's rule.
func (e *AccrualEntry) monthlyOf(r *AccrualRate, bytes, objects int64, listed bool) pricelist.Amount {
	if bytes <= 0 && objects <= 0 {
		return pricelist.Amount{}
	}
	bytes = max(bytes, 0)
	if objects <= 0 {
		objects = AssumedObjects(float64(bytes) / (1 << 30))
	}
	// #2198: each object at the class's minimum, and the fee on each of 128
	// KB or more, where e knows its small objects.
	billed, monitored := pricingfallback.BilledObjects(e.Class, objects, bytes, e.Small, e.Objects, e.PricedBytes())
	if listed {
		monitored = pricingfallback.MonitoredAtMost(objects, bytes)
	}
	m := pricelist.Rate{List: r.List, Net: r.Net}.Cost(billed.ClassGB)
	if billed.StandardGB > 0 {
		m = m.Plus(pricelist.Rate{List: r.StandardList, Net: r.StandardNet}.Cost(billed.StandardGB))
	}
	if fee := pricingfallback.MonitoringCostOf(e.Class, monitored); fee > 0 {
		thousands := fee / pricingfallback.IntelligentTieringMonitoringFee
		m = m.Plus(pricelist.Rate{List: r.MonitoringList, Net: r.MonitoringNet}.Cost(thousands))
	}
	return m
}

// firstMonth is a flat month of e at list prices, with nothing closed: a
// month of its storage, and its requests, as a record prices an upload's
// month. Adoption takes how much dearer a record was than it (dearer), a
// ratio of prices. What e books in its first calendar month is firstSpan.
func (e *AccrualEntry) firstMonth() float64 {
	return e.monthly(e.PricedBytes(), e.Objects).ListCost + e.OneTime.ListCost
}

// firstSpan is what e books at list prices from its start to a calendar
// month on, [Start, Start.AddDate(0, 1, 0)), with nothing closed: its
// storage over that span by the time in each calendar month over the
// month's length, as S3 bills it (storageMonths), and its requests. It is
// firstMonth only where the two calendar months the span runs over are as
// long: from 02-15 it holds about 0.95 of a month's storage, from 02-28
// about 0.905, from 01-15 about 1.05, and from 01-28 to 01-31 about 1.10 (a
// month on from 01-29 to 01-31 is in March) (#2455). Adoption's floor takes
// the lesser of the two.
func (e *AccrualEntry) firstSpan() float64 {
	start := e.Start.UTC()
	return e.monthly(e.PricedBytes(), e.Objects).ListCost*storageMonths(start, start.AddDate(0, 1, 0)) + e.OneTime.ListCost
}

// ClosedAt returns when e was fully closed, and false while any of it is
// still stored.
func (e *AccrualEntry) ClosedAt() (time.Time, bool) {
	spans, _ := e.timeline()
	if len(spans) == 0 {
		return e.Start.UTC(), true // closed at its start
	}
	if last := spans[len(spans)-1]; !last.to.IsZero() {
		return last.to, true
	}
	return time.Time{}, false
}

// Cost is what e accrued in [from, to), past its settled accrual: storage
// over the overlap of each stored span with the window, its requests if it
// was recorded in the window (recordedAt), and the early-deletion charges
// booked in it. A window that runs past now projects the open spans to its
// end.
func (e *AccrualEntry) Cost(from, to time.Time) AccrualCost {
	var c AccrualCost
	if !to.After(from) {
		return c
	}
	lo := e.accrueFrom()
	spans, charges := e.timeline()
	for _, s := range spans {
		a := latest(s.from, from, lo)
		b := to
		if !s.to.IsZero() && s.to.Before(b) {
			b = s.to
		}
		if b.After(a) {
			c.Storage = c.Storage.Plus(e.monthlyOf(s.rate, s.bytes, s.objects, s.listed).Times(storageMonths(a, b)))
		}
	}
	if at := e.recordedAt(); within(at, from, to) && !at.Before(lo) { // #2199: a resume's at its record
		c.Requests = e.OneTime
	}
	for _, ch := range charges { // never before lo, nor a settled close's
		if within(ch.at, from, to) {
			c.EarlyDeletion = c.EarlyDeletion.Plus(ch.amount)
		}
	}
	return c
}

// latest is the latest of ts.
func latest(ts ...time.Time) time.Time {
	return slices.MaxFunc(ts, func(a, b time.Time) int { return a.Compare(b) })
}

// within reports whether t is in [from, to).
func within(t, from, to time.Time) bool {
	return !t.Before(from) && t.Before(to)
}

// storageMonths is how many months of storage [from, to) is as S3 bills it:
// per UTC calendar month, the time in the month over the month's length. A
// day of February is 1/28 of a month and a day of March 1/31.
func storageMonths(from, to time.Time) float64 {
	from, to = from.UTC(), to.UTC()
	var months float64
	for m := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC); m.Before(to); {
		next := m.AddDate(0, 1, 0)
		a, b := latest(m, from), to
		if next.Before(b) {
			b = next
		}
		if b.After(a) {
			months += float64(b.Sub(a)) / float64(next.Sub(m))
		}
		m = next
	}
	return months
}

// isAmount reports whether a holds only finite, non-negative figures.
func isAmount(a pricelist.Amount) bool {
	for _, v := range []float64{a.ListCost, a.NetCost} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
	}
	return !math.IsNaN(a.Savings) && !math.IsInf(a.Savings, 0)
}

// Validate reports why e can't be priced or applied, or nil. The store
// refuses an entry that fails it rather than reading it as zero.
func (e *AccrualEntry) Validate() error {
	if err := e.validate(); err != nil {
		return fmt.Errorf("accrual entry %q: %w", e.ID, err)
	}
	return nil
}

func (e *AccrualEntry) validate() error {
	switch {
	case e.ID == "":
		return errors.New("it has no id")
	case e.Start.IsZero():
		return errors.New("it has no start")
	case e.RawBytes < 0 || e.StoredBytes < 0 || e.Objects < 0:
		return fmt.Errorf("a negative size: %d raw bytes, %d stored, %d objects", e.RawBytes, e.StoredBytes, e.Objects)
	case !slices.Contains(pricingfallback.Classes(), e.Class):
		return fmt.Errorf("storage class %q isn't one CargoShip prices", e.Class)
	}
	if e.RecordedClass != "" {
		if c, err := pricingfallback.ParseStorageClass(e.RecordedClass); err == nil {
			return fmt.Errorf("recorded class %q is %s, one CargoShip prices: it is the entry's class, not a recorded one", e.RecordedClass, c)
		}
	}
	if err := e.validateMinDays(); err != nil {
		return err
	}
	switch e.Origin {
	case AccrualFromRecord, AccrualAdopted, AccrualCarried, AccrualReconciled, AccrualRebalanced, AccrualByHand:
	default:
		return fmt.Errorf("unknown origin %q", e.Origin)
	}
	if err := e.validateHand(); err != nil {
		return err
	}
	if err := e.validateChunks(); err != nil {
		return err
	}
	if err := e.validateSmall(); err != nil {
		return err
	}
	switch e.Left {
	case "":
	case AccrualLeftCarried, AccrualLeftGone:
		if !e.standsForARecord() {
			return fmt.Errorf("it is marked as its record having left the legacy ledger (%q), but a %s entry has no record", e.Left, e.Origin)
		}
	default:
		return fmt.Errorf("unknown left %q", e.Left)
	}
	if p := e.Provisional; p != nil {
		switch {
		case e.Origin != AccrualAdopted:
			return fmt.Errorf("it is marked provisional, but only an adoption is (it is %s)", e.Origin)
		case math.IsNaN(p.RecordedList) || math.IsInf(p.RecordedList, 0) || p.RecordedList < 0:
			return fmt.Errorf("its provisional record cost %v isn't a cost", p.RecordedList)
		}
	}
	if err := e.validateRate(); err != nil {
		return err
	}
	if !isAmount(e.OneTime) {
		return fmt.Errorf("its one-time cost %+v isn't a cost", e.OneTime)
	}
	seen := make(map[string]bool, len(e.Closes))
	for _, c := range e.Closes {
		if err := c.validate(); err != nil {
			return fmt.Errorf("close %q: %w", c.ID, err)
		}
		if seen[c.ID] {
			return fmt.Errorf("close %q is in it twice", c.ID)
		}
		seen[c.ID] = true
		if c.Settled && !c.At.Before(e.accrueFrom()) {
			return fmt.Errorf("close %q is marked settled, but isn't before the entry's settled accrual (%s)", c.ID, e.accrueFrom().UTC().Format(time.RFC3339))
		}
		if !c.SettledFrom.IsZero() && (c.SettledFrom.Before(e.Start) || !c.SettledFrom.Before(e.accrueFrom())) {
			return fmt.Errorf("close %q was settled from %s, outside the entry's settled accrual (%s to %s)", c.ID,
				c.SettledFrom.UTC().Format(time.RFC3339), e.Start.UTC().Format(time.RFC3339), e.accrueFrom().UTC().Format(time.RFC3339))
		}
	}
	if err := e.validateRepricings(); err != nil {
		return err
	}
	if err := e.validateResumed(); err != nil {
		return err
	}
	return e.validateListings()
}

// validateRepricings refuses a re-pricing (#1883) with no id or time, or an
// id twice; one not after the entry's start, or not after the one before
// it; one at or after the entry's whole close, which would price nothing;
// one priced otherwise than from the AWS Price List or a price override
// (reconcile never re-prices to the fallback table), or at a rate that
// isn't a price (validateRate); and any on a provisional adoption, which a
// save re-prices from its start. A carried entry stands for no upload's
// data, so no reconcile re-prices it: it has at most one re-pricing, to its
// ceiling (#2280, recapCarried), priced at the regional bound or a price
// override (RateRegional or RateCustom), at no price above its rate's
// (validateCarriedRepricing).
func (e *AccrualEntry) validateRepricings() error {
	if len(e.Repricings) == 0 {
		return nil
	}
	sources, from := [2]string{RateLive, RateCustom}, "a re-pricing is priced from the AWS Price List or a price override"
	switch {
	case e.Provisional != nil:
		return errors.New("it is a provisional adoption, which a save re-prices from its start, so it has no re-pricing")
	case e.Origin == AccrualCarried:
		if err := e.validateCarriedRepricing(); err != nil {
			return err
		}
		sources, from = [2]string{RateRegional, RateCustom}, "a carried entry, which stands for no upload's data, is re-priced only to its ceiling, at the regional bound or a price override"
	}
	seen := make(map[string]bool, len(e.Repricings))
	for i, r := range e.Repricings {
		switch {
		case r.ID == "":
			return errors.New("a re-pricing has no id")
		case seen[r.ID]:
			return fmt.Errorf("re-pricing %q is in it twice", r.ID)
		case r.At.IsZero():
			return fmt.Errorf("re-pricing %q has no time", r.ID)
		case !r.At.After(e.Start):
			return fmt.Errorf("re-pricing %q at %s isn't after the entry's start (%s)", r.ID,
				r.At.UTC().Format(time.RFC3339Nano), e.Start.UTC().Format(time.RFC3339Nano))
		case i > 0 && !r.At.After(e.Repricings[i-1].At):
			return fmt.Errorf("re-pricing %q at %s isn't after the one before it (%s)", r.ID,
				r.At.UTC().Format(time.RFC3339Nano), e.Repricings[i-1].At.UTC().Format(time.RFC3339Nano))
		case r.Rate.Source != sources[0] && r.Rate.Source != sources[1]:
			return fmt.Errorf("re-pricing %q is priced from %q, but %s (%q or %q)", r.ID, r.Rate.Source, from, sources[0], sources[1])
		}
		seen[r.ID] = true
		if err := validateRate(e.Class, r.Rate); err != nil {
			return fmt.Errorf("re-pricing %q: %w", r.ID, err)
		}
	}
	if end, closed := e.ClosedAt(); closed {
		if last := e.Repricings[len(e.Repricings)-1]; !last.At.Before(end) {
			return fmt.Errorf("re-pricing %q at %s is at or after the entry was closed (%s), so it prices nothing", last.ID,
				last.At.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano))
		}
	}
	return nil
}

// validateCarriedRepricing refuses, of a carried entry, a second
// re-pricing, and one at a price above its rate's, list or net, for its
// storage, STANDARD's overhead or the monitoring fee: its one re-pricing
// caps it, and never raises what it accrues (#2280; the #2427 review, N2).
func (e *AccrualEntry) validateCarriedRepricing() error {
	if len(e.Repricings) > 1 {
		return fmt.Errorf("it is a carried entry, which has at most one re-pricing, to its ceiling, and it has %d", len(e.Repricings))
	}
	r, was := e.Repricings[0].Rate, e.Rate
	for _, p := range []struct {
		name      string
		now, then float64
	}{
		{"list storage", r.List, was.List}, {"net storage", r.Net, was.Net},
		{"list STANDARD overhead", r.StandardList, was.StandardList}, {"net STANDARD overhead", r.StandardNet, was.StandardNet},
		{"list monitoring", r.MonitoringList, was.MonitoringList}, {"net monitoring", r.MonitoringNet, was.MonitoringNet},
	} {
		if p.now > p.then {
			return fmt.Errorf("it is a carried entry, whose re-pricing %q caps its rate, but its %s price, %g, is above the entry's, %g",
				e.Repricings[0].ID, p.name, p.now, p.then)
		}
	}
	return nil
}

// validateListings refuses a partial close that doesn't list both bytes and
// objects, deleted and remaining, of what is open when it applies, in the
// order timeline applies them. A dimension with nothing open needn't be
// listed: a prune of empty objects, even after another prune took all the
// bytes, lists none.
func (e *AccrualEntry) validateListings() error {
	bytes, objects := e.PricedBytes(), e.Objects
	for _, c := range e.orderedCloses() {
		if c.Whole {
			return nil // nothing is open after it
		}
		if (c.StoredBytes+c.RemainingBytes <= 0 && bytes > 0) || (c.Objects+c.RemainingObjects <= 0 && objects > 0) {
			return fmt.Errorf("close %q: a partial close must list both bytes and objects, deleted and remaining, of what is open (%d bytes, %d objects)", c.ID, bytes, objects)
		}
		_, _, leftBytes, leftObjects, ok := c.split(bytes, objects)
		if !ok {
			continue // lists nothing: validate refuses it
		}
		if leftBytes <= 0 && leftObjects <= 0 {
			return nil
		}
		bytes, objects = leftBytes, leftObjects
	}
	return nil
}

// validateMinDays refuses a minimum storage duration below e's class's
// today, since a lower one books too little early deletion, or above
// MaxMinDays. One above the class's is a minimum since lowered, and stands.
func (e *AccrualEntry) validateMinDays() error {
	floor := pricingfallback.MinStorageDays(e.Class)
	switch {
	case e.MinDays < 0:
		return fmt.Errorf("a negative minimum storage duration: %d days", e.MinDays)
	case e.MinDays < floor:
		return fmt.Errorf("a minimum storage duration of %d days, below %s's minimum of %d", e.MinDays, e.Class, floor)
	case e.MinDays > MaxMinDays:
		return fmt.Errorf("a minimum storage duration of %d days, over the most an entry may have (%d)", e.MinDays, MaxMinDays)
	}
	return nil
}

// validateRate refuses a rate that isn't a price, and one that leaves a part
// of e's storage at $0: a list price of 0 for the class, for STANDARD's 8 KB
// an object (GLACIER, DEEP_ARCHIVE), or for INTELLIGENT_TIERING's
// monitoring. A net of 0 is a price (credits).
func (e *AccrualEntry) validateRate() error {
	return validateRate(e.Class, e.Rate)
}

// validateRate is AccrualEntry.validateRate for a rate r of an entry of
// class: its own, or a re-pricing's.
func validateRate(class config.StorageClass, r AccrualRate) error {
	for _, v := range []float64{r.List, r.Net, r.StandardList, r.StandardNet, r.MonitoringList, r.MonitoringNet} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("a rate of %v isn't a price", v)
		}
	}
	switch {
	case r.List <= 0:
		return fmt.Errorf("no storage rate for %s: a list price of 0 would price it at $0", class)
	case pricingfallback.BilledStorageGB(class, 1, 1, 1<<20).StandardGB > 0 && r.StandardList <= 0:
		return fmt.Errorf("no STANDARD rate for %s's 8 KB an object (standard_list)", class)
	case pricingfallback.MonitoringCost(class, 1, 1<<20) > 0 && r.MonitoringList <= 0:
		return fmt.Errorf("no monitoring rate for %s (monitoring_list)", class)
	}
	return nil
}

// validate reports why c can't be applied to any entry. Whether a partial
// close lists enough of what is open is the entry's (validateListings).
func (c AccrualClose) validate() error {
	switch {
	case c.ID == "":
		return errors.New("a close has no id")
	case c.At.IsZero():
		return errors.New("the close has no time")
	case c.StoredBytes < 0 || c.Objects < 0 || c.RemainingBytes < 0 || c.RemainingObjects < 0:
		return errors.New("the close has a negative size")
	case !c.Whole && c.StoredBytes+c.RemainingBytes <= 0 && c.Objects+c.RemainingObjects <= 0:
		return errors.New("a partial close that lists nothing can't say what it deleted")
	case c.Whole && c.Raw:
		return errors.New("a whole close has no raw sizes: it closes all of the entry")
	case !c.Settled && !c.SettledFrom.IsZero():
		return errors.New("the close says where it was settled from, but isn't settled")
	case c.Duplicate && c.Reason != CloseReconcile:
		return fmt.Errorf("a close of reason %q says it ends a count another entry makes too, which only a reconcile's does", c.Reason)
	}
	switch c.Reason {
	case CloseDelete, ClosePrune, CloseScuttle, CloseReconcile, CloseRebalance, CloseHand:
	default:
		return fmt.Errorf("the close has an unknown reason %q", c.Reason)
	}
	return c.validateHand()
}

// Cost is what d settled in [from, to): each day whose start is in the
// window, with from taken back to its UTC midnight. It is exact when from and
// to are UTC midnights; a window starting within a day takes that whole day,
// and so errs high. Two windows split within a day both take that day, so
// their sum counts it twice: high again, and no budget window is split so
// (P10).
func (d AccrualDigest) Cost(from, to time.Time) AccrualCost {
	f := from.UTC()
	from = time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, time.UTC)
	var c AccrualCost
	for _, k := range slices.Sorted(maps.Keys(d.Days)) {
		day, err := time.Parse(time.DateOnly, k)
		if err != nil {
			continue // Validate refuses it
		}
		if within(day, from, to) {
			c = c.Plus(d.Days[k])
		}
	}
	return c
}

// Validate reports why d can't be read, or nil: a day that isn't a date, a
// day at or after SettledThrough, or a figure that isn't a cost.
func (d AccrualDigest) Validate() error {
	for _, k := range slices.Sorted(maps.Keys(d.Days)) {
		day, err := time.Parse(time.DateOnly, k)
		if err != nil {
			return fmt.Errorf("accrual digest day %q isn't a day (YYYY-MM-DD)", k)
		}
		if !day.Before(d.SettledThrough) {
			return fmt.Errorf("accrual digest day %s is not before its settled_through %s", k, d.SettledThrough.UTC().Format(time.DateOnly))
		}
		c := d.Days[k]
		if !isAmount(c.Storage) || !isAmount(c.Requests) || !isAmount(c.EarlyDeletion) {
			return fmt.Errorf("accrual digest day %s holds a figure that isn't a number of dollars", k)
		}
	}
	return nil
}

// ProjectCost is what project accrued in [from, to): its digest's days and
// its entries' (each counted once; see live).
func (l AccrualLedger) ProjectCost(project string, from, to time.Time) AccrualCost {
	c := l.Digests[project].Cost(from, to)
	for _, i := range l.live() {
		if l.Entries[i].Project == project {
			c = c.Plus(l.Entries[i].Cost(from, to))
		}
	}
	return c
}

// TotalCost is what every project accrued in [from, to), for the global
// ceiling.
func (l AccrualLedger) TotalCost(from, to time.Time) AccrualCost {
	var c AccrualCost
	for _, p := range slices.Sorted(maps.Keys(l.Digests)) {
		c = c.Plus(l.Digests[p].Cost(from, to))
	}
	for _, i := range l.live() {
		c = c.Plus(l.Entries[i].Cost(from, to))
	}
	return c
}

// live is the indexes of l's entries that count: each id's first entry,
// unless its project's digest dropped it (its accrual is in the digest).
// Validate refuses a ledger where these differ from all of them.
func (l AccrualLedger) live() []int {
	seen := make(map[string]bool, len(l.Entries))
	out := make([]int, 0, len(l.Entries))
	for i := range l.Entries {
		e := &l.Entries[i]
		if seen[e.ID] || l.Digests[e.Project].dropped(e.ID) {
			continue
		}
		seen[e.ID] = true
		out = append(out, i)
	}
	return out
}

// Validate reports why l can't be read, or nil: an entry or a digest that
// fails its own Validate, an entry id twice, an entry its project's digest
// dropped, an entry whose settled accrual (AccrueFrom after Start) its
// project's digest doesn't hold, or a Dropped list that isn't sorted with
// each id once.
func (l AccrualLedger) Validate() error {
	if err := validateSightings(l.Sightings); err != nil {
		return err
	}
	if err := validateReattributing(l.Reattributing); err != nil {
		return err
	}
	if err := validateClosing(l.Closing); err != nil {
		return err
	}
	for _, p := range slices.Sorted(maps.Keys(l.Digests)) {
		d := l.Digests[p]
		if err := d.Validate(); err != nil {
			return fmt.Errorf("project %q: %w", p, err)
		}
		for i, x := range d.Dropped {
			if x.ID == "" || x.RawBytes < 0 {
				return fmt.Errorf("project %q: accrual digest drops an entry with no id or a negative size", p)
			}
			if i > 0 && d.Dropped[i-1].ID >= x.ID {
				return fmt.Errorf("project %q: accrual digest's dropped ids aren't sorted, each once (%q, then %q)", p, d.Dropped[i-1].ID, x.ID)
			}
		}
		for i, x := range d.Recorded {
			if x.UploadID == "" || x.Location == "" {
				return fmt.Errorf("project %q: accrual digest keeps a dropped record with no upload or location", p)
			}
			if i > 0 && compareRecorded(d.Recorded[i-1], x) >= 0 {
				return fmt.Errorf("project %q: accrual digest's dropped records aren't sorted, each once (%+v, then %+v)", p,
					d.Recorded[i-1], x)
			}
		}
		if err := d.Carried.validate(); err != nil {
			return fmt.Errorf("project %q: accrual digest's carried totals: %w", p, err)
		}
		if err := d.CarriedPeak.validate(); err != nil {
			return fmt.Errorf("project %q: accrual digest's most carried: %w", p, err)
		}
	}
	seen := make(map[string]bool, len(l.Entries))
	for i := range l.Entries {
		e := &l.Entries[i]
		if err := e.Validate(); err != nil {
			return err
		}
		if seen[e.ID] {
			return fmt.Errorf("accrual entry %q is in the ledger twice", e.ID)
		}
		seen[e.ID] = true
		d := l.Digests[e.Project]
		if d.dropped(e.ID) {
			return fmt.Errorf("accrual entry %q was dropped into project %q's digest, and is in the ledger again", e.ID, e.Project)
		}
		if e.AccrueFrom.After(e.settledSince()) && d.SettledThrough.Before(e.AccrueFrom) {
			return fmt.Errorf("accrual entry %q accrues from %s, but project %q's digest has settled only through %s",
				e.ID, e.AccrueFrom.UTC().Format(time.RFC3339), e.Project, d.SettledThrough.UTC().Format(time.RFC3339))
		}
	}
	return nil
}

// SettlementBoundary is where settlement folds accrual up to at now: the UTC
// month start a full month before now's month. On 15 April it is 1 March.
func SettlementBoundary(now time.Time) time.Time {
	n := now.UTC()
	return time.Date(n.Year(), n.Month()-1, 1, 0, 0, 0, 0, time.UTC)
}

// Settle returns l with the accrual before boundary (a UTC midnight; a time
// within a day is taken to that day's start) folded into each project's
// digest, day by day. An entry's AccrueFrom moves up to the boundary, or to
// less (settledTo) where a close dated before the boundary takes effect at or
// after it. An entry is dropped, and its id kept in the digest's Dropped, only when it is
// fully closed before the boundary, so all its accrual, its early deletion
// with it, is in the digest. An open entry is never dropped. No window
// bounded by UTC midnights changes its total.
//
// Each close folded, one that takes effect before the entry's accrual is
// settled to, is marked Settled, so the entry doesn't book its early
// deletion again, with where the entry's accrual was settled from then
// (SettledFrom).
//
// Settle is a pure function of l and boundary: it doesn't change l, and
// settling again at the same boundary changes nothing. It refuses a ledger
// Validate refuses: from an entry id twice (a stale copy beside a settled
// one) or an entry its digest dropped, it would fold accrual the digest holds
// a second time, and its result would pass Validate. It refuses a boundary
// after now, which would fold storage not yet accrued into the digest.
func (l AccrualLedger) Settle(boundary, now time.Time) (AccrualLedger, error) {
	if err := l.Validate(); err != nil {
		return AccrualLedger{}, fmt.Errorf("settle accrual: %w", err)
	}
	if boundary.After(now) {
		return AccrualLedger{}, fmt.Errorf("settle accrual: boundary %s is after now (%s)", boundary.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	return l.settle(boundary), nil
}

func (l AccrualLedger) settle(boundary time.Time) AccrualLedger {
	b := boundary.UTC()
	boundary = time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	out := AccrualLedger{Digests: make(map[string]AccrualDigest, len(l.Digests)), GlobalPeriod: clonePeriod(l.GlobalPeriod), Sightings: slices.Clone(l.Sightings)}
	for p, d := range l.Digests {
		out.Digests[p] = d.clone()
	}
	for _, e := range l.Entries { // Validate: each id once, none dropped
		e.Closes = slices.Clone(e.Closes)
		e.Rate.Discounts = slices.Clone(e.Rate.Discounts)
		e.Repricings = cloneRepricings(e.Repricings)
		lo := e.accrueFrom()
		took := make(map[string]time.Time, len(e.Closes))
		e.replay(func(c AccrualClose, at time.Time) { took[c.ID] = at })
		to := e.settledTo(took, boundary)
		if !lo.Before(to) {
			out.Entries = append(out.Entries, e)
			continue
		}
		d := out.Digests[e.Project]
		if d.Days == nil {
			d.Days = map[string]AccrualCost{}
		}
		for day := utcDay(lo); day.Before(to); day = day.AddDate(0, 0, 1) {
			c := e.Cost(day, day.AddDate(0, 0, 1))
			if c != (AccrualCost{}) {
				k := day.Format(time.DateOnly)
				d.Days[k] = d.Days[k].Plus(c)
			}
		}
		if boundary.After(d.SettledThrough) {
			d.SettledThrough = boundary
		}
		if end, closed := e.ClosedAt(); closed && end.Before(to) {
			// One whose record has left the legacy ledger, which adoption has
			// counted, isn't kept: no adoption can find the record again.
			if i, found := d.droppedAt(e.ID); !found && e.Left == "" {
				d.Dropped = slices.Insert(d.Dropped, i, AccrualDropped{ID: e.ID, Origin: e.Origin, RawBytes: e.RawBytes, Start: e.recordedAt().UTC()})
			}
			// #2587: a record's upload and location are kept, whatever
			// became of its legacy record, which adoption prunes Dropped by.
			if e.Origin == AccrualFromRecord && e.UploadID != "" && e.Location != "" {
				d.Recorded = append(d.Recorded, AccrualRecorded{UploadID: e.UploadID, Location: e.Location})
			}
		} else {
			for j := range e.Closes {
				if c := &e.Closes[j]; !c.Settled && tookEffectBefore(took, c.ID, to) {
					c.Settled, c.SettledFrom = true, lo.UTC() // takes effect before what is folded (timeline)
				}
			}
			e.AccrueFrom = to
			out.Entries = append(out.Entries, e)
		}
		out.Digests[e.Project] = d
	}
	keepRecorded(out)
	// A re-attribute under way is kept while its entry is open: closed, or
	// settled away, there is nothing for it to finish; nor where its
	// continuation is closed, or settled into its project's digest (#2058
	// review, round 2). A close under way is kept, whatever became of its
	// entry: the close's own save settles a ledger whose entry it has closed
	// already, and must write its mark (round 3). A later change by hand
	// drops it (doneClosing).
	open := openIDs(out)
	for _, r := range l.Reattributing {
		if !open[r.Entry] {
			continue
		}
		if continuationWritten(out, r) && !open[r.Continuation] {
			continue
		}
		out.Reattributing = append(out.Reattributing, r)
	}
	out.Closing = slices.Clone(l.Closing)
	return out
}

// settledTo is how far settle folds e's accrual at boundary (#3088 review,
// rounds 4 and 5): the boundary, but no further than the start of the day of
// a close dated before it that takes effect at or after it (took, where
// replay put each close's). Such a close is a deletion dated before an
// entry's record, which takes effect at the record and books its early
// deletion there. Marked settled, it would book that charge in no window;
// left unsettled but dated before the entry's settled accrual, it would be
// placed by that accrual (orderedCloses), not its date, and could change
// places with another close at the next settlement. So no close left
// unsettled is dated before what is folded, every close dated before it
// takes effect before it, and the order of e's closes is the same after as
// before. Repeated, as a day earlier may hold another such close.
func (e *AccrualEntry) settledTo(took map[string]time.Time, boundary time.Time) time.Time {
	to := boundary
	for {
		next := to
		for _, c := range e.Closes {
			if !c.Settled && c.At.Before(to) && !tookEffectBefore(took, c.ID, to) {
				next = earliest(next, utcDay(c.At))
			}
		}
		if !next.Before(to) {
			return to
		}
		to = next
	}
}

// tookEffectBefore reports whether the close of id takes effect before t, by
// took, where replay put each close's: one it doesn't name (none) doesn't.
func tookEffectBefore(took map[string]time.Time, id string, t time.Time) bool {
	at, ok := took[id]
	return ok && at.Before(t)
}

// keepRecorded sorts each digest's Recorded of l, each once, and keeps of it
// only the records of an upload with an open entry in l, in any project:
// reconcile asks it only of those (#2587), so it is never longer than the
// open entries, however many records settlement drops.
func keepRecorded(l AccrualLedger) {
	open := map[string]bool{}
	for i := range l.Entries {
		if _, closed := l.Entries[i].ClosedAt(); !closed && l.Entries[i].UploadID != "" {
			open[l.Entries[i].UploadID] = true
		}
	}
	for p, d := range l.Digests {
		if len(d.Recorded) == 0 {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(d.Recorded), func(r AccrualRecorded) bool { return !open[r.UploadID] })
		slices.SortFunc(kept, compareRecorded)
		kept = slices.Compact(kept)
		if len(kept) == 0 {
			kept = nil
		}
		d.Recorded = kept
		l.Digests[p] = d
	}
}

// mergeClose merges other, a copy of a close, into fresh, the fresh read's
// copy of it (mergeEntry). A close is written once, by the writer that
// deleted the data, and only Settled and SettledFrom change after, as a
// settlement folds it into the digest that holds its entry. The digest
// kept is the fresh read's, so fresh's are kept: a re-price replays each
// close as that digest folded it (refold), and a copy settled into a digest
// that isn't kept would leave its early deletion booked nowhere, or replay
// it from where that one was settled (the #1768 review, round 9). Copies
// that differ in anything else are refused.
func mergeClose(fresh, other AccrualClose) (AccrualClose, error) {
	x, y := fresh, other
	x.At, y.At, x.Settled, y.Settled, x.SettledFrom, y.SettledFrom = time.Time{}, time.Time{}, false, false, time.Time{}, time.Time{}
	x.Hand, y.Hand = AccrualHand{}, AccrualHand{} // its times are compared as instants
	if x != y || !fresh.At.Equal(other.At) || !sameHand(fresh.Hand, other.Hand) {
		return AccrualClose{}, fmt.Errorf("two copies of close %q differ: %+v and %+v", fresh.ID, fresh, other)
	}
	return fresh, nil
}

// mergeEntry merges other, a writer's copy of an entry, into fresh, the copy
// a fresh read of the store holds, whose project's digest is the one kept:
// the store applies each writer's changes to a fresh read of the ledger and
// settles again (applyOwnEntries). What was settled is fresh's, since that
// digest folded it: its AccrueFrom, and its closes' Settled and SettledFrom
// (mergeClose). A close only other holds was folded into no digest kept,
// and is taken unsettled, for the next settlement to book. A stale copy's
// AccrueFrom would count the settled stretch again, and its unsettled close
// book its early deletion again; a copy settled further than fresh was
// settled into a digest that isn't kept.
//
// What an entry was recorded with doesn't change, except that a record can
// be adopted by a writer that loaded the store between the record's save and
// its entry's, or by two writers, each pricing it. The copy written with the
// record wins over an adoption, at any rate (its rate is the upload's, P11),
// with its object count, stored size and minimum, which an adoption can't
// know. Between adoptions, the copy at the higher net rate, then list rate,
// wins (errs high), and then the one that sorts last, so the recording kept
// is the same either way round. Copies of different recordings (project,
// size, class, start) are refused.
func mergeEntry(fresh, other AccrualEntry) (AccrualEntry, error) {
	if fresh.ID != other.ID {
		return AccrualEntry{}, fmt.Errorf("merge accrual entries: ids %q and %q differ", fresh.ID, other.ID)
	}
	keep, err := preferRecording(fresh, other)
	if err != nil {
		return AccrualEntry{}, err
	}
	a, b := fresh, other
	if keep {
		a, b = other, fresh
	}
	// a is the copy whose recording is kept; b is the other. An adoption
	// can't know what the upload measured: it has no object count, a release
	// before #1702 dropped the record's stored size when it rewrote the
	// record (R5), and its minimum is the adopting binary's table. So against
	// the copy written with the record, those are the record's copy's.
	adoption := (a.Origin == AccrualFromRecord) != (b.Origin == AccrualFromRecord)
	// #2199: an adoption of a resume's record starts at the record, and the
	// copy written with it at the first run's start (Resumed). The record's
	// copy is kept, and accrues from its start, unless the adoption's accrual
	// was settled past the record.
	resumed := adoption && a.Origin == AccrualFromRecord && a.Resumed != nil && a.Resumed.At.Equal(b.Start)
	if a.Project != b.Project || a.UploadID != b.UploadID || a.Class != b.Class ||
		a.RecordedClass != b.RecordedClass || a.Region != b.Region || a.RawBytes != b.RawBytes ||
		a.Chunks.key() != b.Chunks.key() ||
		!a.Start.Equal(b.Start) && !resumed || !sameHand(a.Hand, b.Hand) ||
		!adoption && (a.StoredBytes != b.StoredBytes || a.Objects != b.Objects || a.MinDays != b.MinDays) {
		return AccrualEntry{}, fmt.Errorf("two copies of accrual entry %q differ in what was recorded", a.ID)
	}
	// What became of the record is the ledger's, which adoption sets: a copy
	// that says wins over one that doesn't (a writer's own, which never
	// does), and the next adoption corrects it. Two that say differently are
	// two adoptions' of one ledger, which no save makes.
	if a.Left != "" && b.Left != "" && a.Left != b.Left {
		return AccrualEntry{}, fmt.Errorf("two copies of accrual entry %q differ in what became of its record (%q, %q)", a.ID, a.Left, b.Left)
	}
	a.Left = cmp.Or(a.Left, b.Left)
	a.AccrueFrom = fresh.AccrueFrom
	if resumed && fresh.Origin != AccrualFromRecord && !fresh.AccrueFrom.After(fresh.Start) {
		a.AccrueFrom = a.Start // the adoption's, which nothing settled
	}
	byID := make(map[string]AccrualClose, len(fresh.Closes)+len(other.Closes))
	for _, c := range fresh.Closes {
		byID[c.ID] = c
	}
	for _, c := range other.Closes {
		if f, ok := byID[c.ID]; ok {
			if c, err = mergeClose(f, c); err != nil {
				return AccrualEntry{}, fmt.Errorf("accrual entry %q: %w", a.ID, err)
			}
		} else {
			c.Settled, c.SettledFrom = false, time.Time{}
		}
		byID[c.ID] = c
	}
	a.Closes = slices.SortedFunc(maps.Values(byID), func(x, y AccrualClose) int {
		return cmp.Or(x.At.Compare(y.At), strings.Compare(x.ID, y.ID))
	})
	if len(a.Closes) == 0 {
		a.Closes = nil
	}
	if a.Repricings, err = mergeRepricings(fresh.Repricings, other.Repricings); err != nil {
		return AccrualEntry{}, fmt.Errorf("accrual entry %q: %w", a.ID, err)
	}
	// One at or after the whole close prices nothing: a reconcile's, merged
	// with a deletion dated before its snapshot.
	a.dropRepricingsPastClose()
	return a, nil
}

// dropRepricingsPastClose drops e's re-pricings at or after its close, when
// it is closed: they price nothing, and Validate refuses them. A planner
// closes an entry at a time it took before its fresh read of the store
// (planDeletion, planReconcile, planRebalance), and the store's time comes
// from a Date header to the second, so the read can hold a re-pricing a
// reconcile saved after that time; the close is kept, and the re-pricing
// dropped, as a merge drops it (#1962 review, F1). The entry's slice is
// replaced, never changed in place, so a copy that shares it is unchanged.
func (e *AccrualEntry) dropRepricingsPastClose() {
	if end, closed := e.ClosedAt(); closed {
		e.Repricings = slices.DeleteFunc(slices.Clone(e.Repricings), func(r AccrualRepricing) bool { return !r.At.Before(end) })
	}
	if len(e.Repricings) == 0 {
		e.Repricings = nil
	}
}

// mergeRepricings merges two copies' re-pricings as a set, by ID, in the
// order of their At (#1883). A re-pricing is written once, by the reconcile
// that found the price, and never changes, so copies of one that differ are
// refused.
func mergeRepricings(fresh, other []AccrualRepricing) ([]AccrualRepricing, error) {
	byID := make(map[string]AccrualRepricing, len(fresh)+len(other))
	for _, r := range fresh {
		byID[r.ID] = r
	}
	for _, r := range other {
		if f, ok := byID[r.ID]; ok && !sameRepricing(f, r) {
			return nil, fmt.Errorf("two copies of re-pricing %q differ: %+v and %+v", r.ID, f, r)
		}
		byID[r.ID] = r
	}
	out := slices.SortedFunc(maps.Values(byID), compareRepricings)
	return cloneRepricings(out), nil
}

// sameRepricing reports whether a and b are the same re-pricing.
func sameRepricing(a, b AccrualRepricing) bool {
	x, y := a.Rate, b.Rate
	return a.ID == b.ID && a.At.Equal(b.At) && x.PricedAt.Equal(y.PricedAt) && slices.Equal(x.Discounts, y.Discounts) &&
		x.List == y.List && x.Net == y.Net && x.StandardList == y.StandardList && x.StandardNet == y.StandardNet &&
		x.MonitoringList == y.MonitoringList && x.MonitoringNet == y.MonitoringNet && x.Source == y.Source && x.VerifiedOn == y.VerifiedOn
}

// cloneRepricings is rs, sharing nothing with it.
func cloneRepricings(rs []AccrualRepricing) []AccrualRepricing {
	if rs == nil {
		return nil
	}
	out := slices.Clone(rs)
	for i := range out {
		out[i].Rate.Discounts = slices.Clone(out[i].Rate.Discounts)
	}
	return out
}

// preferRecording reports whether b's recording (its rate, one-time cost,
// origin and location) is kept over a's: the copy written with the upload's
// record (AccrualFromRecord), whose rate was frozen at the upload (P11) and
// which knows its location; then the higher net rate, then list rate; then
// the one whose encoding sorts last.
func preferRecording(a, b AccrualEntry) (bool, error) {
	fromRecord := func(e AccrualEntry) int {
		if e.Origin == AccrualFromRecord {
			return 1
		}
		return 0
	}
	if c := cmp.Or(
		cmp.Compare(fromRecord(b), fromRecord(a)),
		cmp.Compare(b.Rate.Net, a.Rate.Net),
		cmp.Compare(b.Rate.List, a.Rate.List),
	); c != 0 {
		return c > 0, nil
	}
	recording := func(e AccrualEntry) ([]byte, error) {
		e.AccrueFrom, e.Closes, e.Left, e.Repricings = time.Time{}, nil, "", nil
		return json.Marshal(e)
	}
	x, err := recording(a)
	if err != nil {
		return false, fmt.Errorf("merge accrual entry %q: %w", a.ID, err)
	}
	y, err := recording(b)
	if err != nil {
		return false, fmt.Errorf("merge accrual entry %q: %w", b.ID, err)
	}
	return bytes.Compare(y, x) > 0, nil
}
