package cost

import (
	"errors"
	"slices"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// ErrBudgetStoreConflict reports that the budget store changed between the Load
// that produced a Token and the Save that presented it: another process wrote
// first. The write was not applied; the caller re-loads, re-applies its own
// changes, and retries (#1031). Test with errors.Is.
var ErrBudgetStoreConflict = errors.New("budget store changed concurrently")

// ErrBudgetStoreCorrupt reports that the persisted budget store exists but
// cannot be parsed. Budgets cannot be enforced from it, and no store
// implementation overwrites it: the file (or object) is left byte-for-byte as
// found for the user to repair or move aside (#1031). Test with errors.Is.
var ErrBudgetStoreCorrupt = errors.New("budget store is unreadable")

// StoreVersion is the current on-disk schema version for the budget store.
// Version 1 introduced the LedgerState wrapper (project budgets + recorded cost
// ledger); legacy files (a bare map[string]config.ProjectBudget with no version
// field) are migrated to this shape on load. See localStore.Load.
const StoreVersion = 1

// LedgerState is the full persisted budget document: the project budget limits
// and the recorded cost ledger, versioned so future schema changes can migrate.
type LedgerState struct {
	// Version is the schema version (StoreVersion). Zero means a legacy,
	// pre-versioning document that Load migrates in memory.
	Version int `json:"version"`

	// ProjectBudgets maps project ID (manifest upload ID) to its budget limits.
	ProjectBudgets map[string]config.ProjectBudget `json:"project_budgets"`

	// Records is the recorded cost ledger — the running history of upload costs
	// that backs `budget status` spend/volume totals. Bounded by the caller
	// (FIFO rotation) so the file can't grow without limit.
	Records []CostRecord `json:"records,omitempty"`

	// Carried holds, per project ID, the totals of the records the FIFO rotation
	// trimmed from Records (#1275); the "" key holds records with no project.
	// Budgets are cumulative, so every total adds these to the records: a trim
	// never lowers one. A record is in Records or in Carried, never both. Only a
	// save's own trim (ledgerDelta.applyTo) changes Carried; it is never part of
	// a process's change set, so a writer folds what it trims into the value it
	// just read rather than replaying a stale copy, and concurrent trims cannot
	// count each other's records twice. Omitted when empty, so a store that has
	// never trimmed, and every store written before #1275, round-trips unchanged.
	Carried map[string]CarriedTotals `json:"carried,omitempty"`

	// GlobalBudget is the persisted org/team-wide budget ceiling (#246 Phase B
	// PR2). Pointer + omitempty so pre-PR2 documents (and every local file
	// written before this) round-trip unchanged: absent → nil.
	GlobalBudget *config.GlobalBudget `json:"global_budget,omitempty"`

	// AlertConfig is the persisted alert-channel configuration (#630). Pointer +
	// omitempty so older documents round-trip unchanged. Its secret fields are
	// tagged json:"-", so persisting it never writes plaintext credentials; secrets
	// are sourced from the environment at notifier-build time (see withSecretsFromEnv).
	AlertConfig *BudgetAlertConfig `json:"alert_config,omitempty"`
}

// CarriedTotals is the carried-forward summary of one project's ledger records
// that the FIFO rotation trimmed from the store (#1275): their count, spend,
// discount, volume, and the timestamps of the oldest and newest of them. First
// keeps a project's period_start, and so its burn rate, at its first record
// after that record is trimmed.
//
// Cost is the records' net cost and DiscountApplied their savings, so both
// their list and net totals carry forward (#1391): Amount. Discounts names
// the discounts and price overrides they were priced with.
//
// Operations is how many operations (uploads) the records were (#1609): an
// --auto-tier upload is a record per storage class (#1497). A ledger trimmed
// before Operations was carried has none, and each of its records counts as
// one operation (operations), as each counted as a file before.
type CarriedTotals struct {
	Records         int       `json:"records"`
	Operations      int       `json:"operations,omitempty"`
	Cost            float64   `json:"cost"`
	DiscountApplied float64   `json:"discount_applied,omitempty"`
	Discounts       []string  `json:"discounts,omitempty"`
	SizeBytes       int64     `json:"size_bytes,omitempty"`
	SizeGB          float64   `json:"size_gb"`
	First           time.Time `json:"first"`
	Last            time.Time `json:"last"`
}

// add folds record r into c.
func (c *CarriedTotals) add(r CostRecord) {
	if c.Records == 0 || r.Timestamp.Before(c.First) {
		c.First = r.Timestamp
	}
	if c.Records == 0 || r.Timestamp.After(c.Last) {
		c.Last = r.Timestamp
	}
	c.Records++
	c.Cost += r.Cost
	c.DiscountApplied += r.DiscountApplied
	c.Discounts = pricelist.MergeNames(c.Discounts, r.Discounts...)
	c.SizeBytes += r.SizeBytes
	c.SizeGB += r.SizeGB
}

// operations is how many operations c holds: Operations, or for a ledger
// trimmed before Operations was carried (#1609), one per record.
func (c CarriedTotals) operations() int {
	if c.Operations == 0 {
		return c.Records
	}
	return c.Operations
}

// addOperations folds records, whole operations of one project, into c.
func (c *CarriedTotals) addOperations(records []CostRecord) {
	ops := c.operations() + countOperations(records)
	for _, r := range records {
		c.add(r)
	}
	c.Operations = ops
}

// Amount is the carried records' cost at list prices and net (#1391), as
// CostRecord.Amount is a record's.
func (c CarriedTotals) Amount() pricelist.Amount {
	return pricelist.NewAmount(c.Cost+c.DiscountApplied, c.Cost)
}

// overlaps reports whether c may hold records from the window [start, end); a
// zero end leaves the window open. Carried totals keep no per-record times, so a
// windowed sum that overlaps them counts them whole: a trim never lowers it. It
// overstates the sum only when the window starts inside the trimmed history,
// which takes more than maxLedgerRecords records since the window started.
func (c CarriedTotals) overlaps(start, end time.Time) bool {
	if c.Records == 0 || c.Last.Before(start) {
		return false
	}
	return end.IsZero() || c.First.Before(end)
}

// cloneCarried copies m, so a merge never writes into a state it read.
func cloneCarried(m map[string]CarriedTotals) map[string]CarriedTotals {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]CarriedTotals, len(m))
	for id, c := range m {
		c.Discounts = slices.Clone(c.Discounts)
		out[id] = c
	}
	return out
}

// Token is an opaque optimistic-concurrency token returned by Load and passed
// back to Save. The local file store carries a content hash of the file it read;
// the S3 store (#246 Phase B) carries the per-object ETags for If-Match writes.
type Token string

// BudgetStore abstracts durable persistence of budget limits and the cost
// ledger. Load returns the current state plus a concurrency token; Save writes
// state, passing back the token from the prior Load.
//
// Save is a compare-and-swap (#1031): if the store changed since that Load, it
// writes nothing and returns an error wrapping ErrBudgetStoreConflict. Callers
// that must not lose another process's update (Manager.saveState) re-load,
// re-apply only their own changes, and retry. An empty token means "no prior
// Load" and is accepted unconditionally by the local store. No implementation
// overwrites a store it cannot parse: Load and Save both return an error
// wrapping ErrBudgetStoreCorrupt instead.
type BudgetStore interface {
	Load() (LedgerState, Token, error)
	Save(state LedgerState, token Token) error
}
