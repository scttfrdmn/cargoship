package cost

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// Merge-on-save for the budget store (#1031).
//
// Several processes can hold a Manager on the same store at once: an upload, a
// `budget set`, a long-running `ghostship run` or `fleet monitor`, on one machine
// or (with an s3:// store) many. Writing a process's whole in-memory state would
// revert or delete what the others saved since it loaded. Instead a Manager
// remembers what it last read or wrote (a ledgerFingerprint), turns its current
// state into a delta against that, and saveMerged applies the delta to a fresh
// read of the store under a compare-and-swap, retrying on conflict.

const (
	// maxMergeSaveAttempts bounds the re-read/re-apply/CAS loop.
	maxMergeSaveAttempts = 8

	mergeSaveBaseWait = 10 * time.Millisecond
	mergeSaveMaxWait  = 500 * time.Millisecond
)

// ledgerFingerprint is the comparable shape of a LedgerState: enough to tell
// what changed, without aliasing the Manager's live maps and pointers.
type ledgerFingerprint struct {
	budgets map[string]string // project ID -> canonical JSON of its budget
	records map[string]int    // recordKey -> occurrences
	global  string            // canonical JSON of the global budget ("null" when unset)
	alert   string            // canonical JSON of the alert config ("null" when unset)
}

// ledgerDelta is one process's change set against its fingerprint.
type ledgerDelta struct {
	// setBudgets are the budgets this process created or changed, as it holds
	// them, and baseBudgets each one as the fingerprint had it (absent for a
	// budget it created). applyTo takes only the fields that differ between the
	// two, so overlapping partial updates of one budget both apply (#1339).
	setBudgets     map[string]config.ProjectBudget
	baseBudgets    map[string]config.ProjectBudget
	removedBudgets map[string]bool

	// addedRecords are records this process appended; baseRecords holds each
	// one's occurrence count at the fingerprint, so a retry after a partial write
	// (the s3 store writes several objects) does not append them twice.
	addedRecords []CostRecord
	baseRecords  map[string]int
	// removedRecords counts, per recordKey, occurrences this process dropped.
	// Nothing drops recorded spend today: budgets are cumulative (#1278).
	removedRecords map[string]int

	globalChanged bool
	globalBudget  *config.GlobalBudget
	baseGlobal    *config.GlobalBudget // the global budget at the fingerprint; nil when unset
	alertChanged  bool
	alertConfig   *BudgetAlertConfig

	// maxRecords bounds the ledger applyTo writes; 0 = maxLedgerRecords.
	maxRecords int
}

// canonicalJSON renders v for equality checks. Marshal errors cannot occur for
// these plain data types; one would make the value compare as changed, which
// only costs a redundant (idempotent) write.
func canonicalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "\x00unmarshalable"
	}
	return string(b)
}

func countRecords(records []CostRecord) map[string]int {
	n := make(map[string]int, len(records))
	for _, r := range records {
		n[recordKey(r)]++
	}
	return n
}

// fingerprintLedger captures s for a later diffLedger.
func fingerprintLedger(s LedgerState) ledgerFingerprint {
	fp := ledgerFingerprint{
		budgets: make(map[string]string, len(s.ProjectBudgets)),
		records: countRecords(s.Records),
		global:  canonicalJSON(s.GlobalBudget),
		alert:   canonicalJSON(s.AlertConfig),
	}
	for id, b := range s.ProjectBudgets {
		fp.budgets[id] = canonicalJSON(b)
	}
	return fp
}

// diffLedger returns what cur changed relative to base.
func diffLedger(base ledgerFingerprint, cur LedgerState) ledgerDelta {
	d := ledgerDelta{
		setBudgets:     map[string]config.ProjectBudget{},
		baseBudgets:    map[string]config.ProjectBudget{},
		removedBudgets: map[string]bool{},
		baseRecords:    map[string]int{},
		removedRecords: map[string]int{},
	}
	for id, b := range cur.ProjectBudgets {
		was, ok := base.budgets[id]
		if ok && was == canonicalJSON(b) {
			continue
		}
		d.setBudgets[id] = b
		var wasBudget config.ProjectBudget
		if ok && json.Unmarshal([]byte(was), &wasBudget) == nil {
			d.baseBudgets[id] = wasBudget
		}
	}
	for id := range base.budgets {
		if _, ok := cur.ProjectBudgets[id]; !ok {
			d.removedBudgets[id] = true
		}
	}

	// Occurrences beyond the fingerprint's count were appended by this process;
	// the latest ones in ledger order are the new ones.
	seen := map[string]int{}
	for _, r := range cur.Records {
		k := recordKey(r)
		seen[k]++
		if seen[k] > base.records[k] {
			d.addedRecords = append(d.addedRecords, r)
			d.baseRecords[k] = base.records[k]
		}
	}
	for k, was := range base.records {
		if now := seen[k]; now < was {
			d.removedRecords[k] = was - now
		}
	}

	if canonicalJSON(cur.GlobalBudget) != base.global {
		d.globalChanged, d.globalBudget = true, cur.GlobalBudget
		var was *config.GlobalBudget
		if json.Unmarshal([]byte(base.global), &was) == nil {
			d.baseGlobal = was
		}
	}
	if canonicalJSON(cur.AlertConfig) != base.alert {
		d.alertChanged, d.alertConfig = true, cur.AlertConfig
	}
	return d
}

// empty reports whether the delta changes nothing.
func (d ledgerDelta) empty() bool {
	return len(d.setBudgets) == 0 && len(d.removedBudgets) == 0 &&
		len(d.addedRecords) == 0 && len(d.removedRecords) == 0 &&
		!d.globalChanged && !d.alertChanged
}

// applyTo returns fresh with d applied: budgets set or removed, records
// appended or removed, and the global budget and alert config replaced if this
// process changed them. Everything else is kept from fresh, so another
// process's concurrent changes survive. The ledger is then bounded FIFO, the
// trimmed records folded into fresh's carried totals (#1275).
func (d ledgerDelta) applyTo(fresh LedgerState) LedgerState {
	out := LedgerState{
		Version:        StoreVersion,
		ProjectBudgets: make(map[string]config.ProjectBudget, len(fresh.ProjectBudgets)+len(d.setBudgets)),
		GlobalBudget:   fresh.GlobalBudget,
		AlertConfig:    fresh.AlertConfig,
	}
	for id, b := range fresh.ProjectBudgets {
		if !d.removedBudgets[id] {
			out.ProjectBudgets[id] = b
		}
	}
	for id, b := range d.setBudgets {
		// #1339: only the fields this process changed. A budget the store no
		// longer has (another process removed it) is put back whole, as before.
		if f, ok := out.ProjectBudgets[id]; ok {
			b = mergeProjectBudget(d.baseBudgets[id], b, f)
		}
		out.ProjectBudgets[id] = b
	}

	toRemove := make(map[string]int, len(d.removedRecords))
	for k, n := range d.removedRecords {
		toRemove[k] = n
	}
	records := make([]CostRecord, 0, len(fresh.Records)+len(d.addedRecords))
	for _, r := range fresh.Records {
		if k := recordKey(r); toRemove[k] > 0 {
			toRemove[k]--
			continue
		}
		records = append(records, r)
	}
	persisted := len(records)
	// An added record already in fresh beyond the fingerprint's count is one this
	// process wrote on an earlier, partially applied attempt: skip that many.
	inFresh := countRecords(records)
	already := map[string]int{}
	for k, base := range d.baseRecords {
		if extra := inFresh[k] - base; extra > 0 {
			already[k] = extra
		}
	}
	for _, r := range d.addedRecords {
		if k := recordKey(r); already[k] > 0 {
			already[k]--
			continue
		}
		records = append(records, r)
	}
	limit := d.maxRecords
	if limit <= 0 {
		limit = maxLedgerRecords
	}
	out.Records, out.Carried = trimLedger(records, persisted, limit, cloneCarried(fresh.Carried))

	if d.globalChanged {
		out.GlobalBudget = mergeGlobalBudget(d.baseGlobal, d.globalBudget, fresh.GlobalBudget)
	}
	if d.alertChanged {
		out.AlertConfig = d.alertConfig
	}
	return out
}

// takeChanged sets *out to mine when this process changed the field (mine
// differs from base), and leaves the store's fresh value otherwise.
func takeChanged[T comparable](out *T, base, mine T) {
	if mine != base {
		*out = mine
	}
}

// mergeProjectBudget returns fresh, the budget as the store has it now, with
// the fields this process changed (where mine differs from base, the budget it
// loaded) taken from mine (#1339). Merging the whole budget let one of two
// overlapping partial updates put back the other's field: `budget set --cost`
// alongside `--volume` kept only one. base is the zero budget for one this
// process created. Fields both changed take mine: the later save wins.
func mergeProjectBudget(base, mine, fresh config.ProjectBudget) config.ProjectBudget {
	out := fresh
	takeChanged(&out.ProjectID, base.ProjectID, mine.ProjectID)
	if canonicalJSON(mine.BudgetPeriod) != canonicalJSON(base.BudgetPeriod) {
		out.BudgetPeriod = mine.BudgetPeriod
	}
	takeChanged(&out.MaxBudget, base.MaxBudget, mine.MaxBudget)
	takeChanged(&out.MaxVolumeGB, base.MaxVolumeGB, mine.MaxVolumeGB)
	takeChanged(&out.AlertThreshold, base.AlertThreshold, mine.AlertThreshold)
	takeChanged(&out.VolumeAlertThreshold, base.VolumeAlertThreshold, mine.VolumeAlertThreshold)
	takeChanged(&out.Description, base.Description, mine.Description)
	return out
}

// mergeGlobalBudget is mergeProjectBudget for the global budget (#1339). A
// global budget this process cleared stays cleared, and one the store doesn't
// have is written whole.
func mergeGlobalBudget(base, mine, fresh *config.GlobalBudget) *config.GlobalBudget {
	if mine == nil || fresh == nil {
		return mine
	}
	var was config.GlobalBudget
	if base != nil {
		was = *base
	}
	out := *fresh
	takeChanged(&out.MaxBudget, was.MaxBudget, mine.MaxBudget)
	takeChanged(&out.MaxVolumeGB, was.MaxVolumeGB, mine.MaxVolumeGB)
	takeChanged(&out.AlertThreshold, was.AlertThreshold, mine.AlertThreshold)
	takeChanged(&out.VolumeAlertThreshold, was.VolumeAlertThreshold, mine.VolumeAlertThreshold)
	takeChanged(&out.Description, was.Description, mine.Description)
	return &out
}

// trimLedger bounds the ledger at limit records (maxLedgerRecords outside
// tests), dropping the oldest (#246) and folding each into carried under its
// project ID, so the spend and volume it recorded still count (#1275). It
// returns the kept records and carried, allocated if it was nil and a record
// was folded.
//
// records[:persisted] were read from the store and records[persisted:] are this
// save's additions, which are never folded. The s3 store writes several objects,
// and a save that lands partly and retries recognises its own additions only by
// finding them among the store's records. An addition folded by the save that
// first wrote it would be missing from them and appended a second time. So the
// oldest persisted records are trimmed, and if a save adds more records than the
// cap, the ledger stays over the cap until a later save. Records merged from
// several writers are not in time order, so the persisted ones are ordered by
// timestamp before cutting.
func trimLedger(records []CostRecord, persisted, limit int, carried map[string]CarriedTotals) ([]CostRecord, map[string]CarriedTotals) {
	trim := min(len(records)-limit, persisted)
	if trim <= 0 {
		return records, carried
	}
	old := records[:persisted]
	sort.SliceStable(old, func(i, j int) bool { return old[i].Timestamp.Before(old[j].Timestamp) })
	// #1609: the cut never splits an operation's persisted records (an
	// --auto-tier upload's, one per storage class), or the operation would
	// count on both sides of it. It moves past the last record of every
	// operation it would cut, grouped as countOperations groups them. If that
	// reaches this save's own records, every persisted record is folded: the
	// cut can't fold additions, and moving it back could leave the ledger
	// never trimmed. Only then can an operation be split, one whose records
	// are partly in the store and partly this save's, and count twice.
	group := operationGroups(records)
	last := map[int]int{}
	for i, g := range group {
		last[g] = i
	}
	for i := 0; i < trim && trim < persisted; i++ {
		trim = max(trim, last[group[i]]+1)
	}
	trim = min(trim, persisted)
	if carried == nil {
		carried = make(map[string]CarriedTotals)
	}
	byProject := map[string][]CostRecord{}
	var ids []string
	for _, r := range old[:trim] {
		if _, ok := byProject[r.ProjectID]; !ok {
			ids = append(ids, r.ProjectID)
		}
		byProject[r.ProjectID] = append(byProject[r.ProjectID], r)
	}
	for _, id := range ids {
		c := carried[id]
		c.addOperations(byProject[id])
		carried[id] = c
	}
	return records[trim:], carried
}

// saveMerged applies d to a fresh read of store and writes the result with the
// read's token, retrying when another writer got in first: a Save's conflict,
// or a read that kept meeting other writers' moves (#1609). It never writes when
// the read fails, so an unreadable store is never overwritten. wait(attempt)
// backs off between attempts; nil uses jittered exponential backoff.
func saveMerged(store BudgetStore, d ledgerDelta, wait func(attempt int)) error {
	if wait == nil {
		wait = mergeSaveBackoff
	}
	var lastErr error
	for attempt := 0; attempt < maxMergeSaveAttempts; attempt++ {
		if attempt > 0 {
			wait(attempt)
		}
		fresh, tok, err := store.Load()
		if errors.Is(err, ErrBudgetStoreConflict) {
			// #1609: writers kept moving the store's objects while it was read;
			// back off and read it again, as after a Save's conflict. The s3
			// store reads once for these re-reads (s3Store.rereadSince), so its
			// own retries aren't nested in these (the review's round 4).
			lastErr = fmt.Errorf("read budget store before save: %w", err)
			continue
		}
		if err != nil {
			return fmt.Errorf("read budget store before save: %w", err)
		}
		err = store.Save(d.applyTo(fresh), tok)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("budget store kept changing across %d save attempts: %w", maxMergeSaveAttempts, lastErr)
}

// mergeSaveBackoff sleeps a jittered, exponentially growing interval so
// contending writers spread out instead of colliding in lockstep.
func mergeSaveBackoff(attempt int) {
	time.Sleep(mergeSaveDelay(attempt))
}

// mergeSaveDelay is mergeSaveBackoff's interval for attempt: jittered, and
// growing exponentially up to mergeSaveMaxWait.
func mergeSaveDelay(attempt int) time.Duration {
	wait := mergeSaveBaseWait << attempt
	if wait <= 0 || wait > mergeSaveMaxWait {
		wait = mergeSaveMaxWait
	}
	return wait/2 + jitter(wait/2)
}

// jitter returns a random duration in [0, limit]. It reads crypto/rand, since
// the repo's SAST policy rejects the non-crypto generator. The value only
// spreads retries out, so if the read fails it falls back to half the limit.
func jitter(limit time.Duration) time.Duration {
	if limit <= 0 {
		return 0
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return limit / 2
	}
	return time.Duration(binary.LittleEndian.Uint64(b[:]) % (uint64(limit) + 1))
}
