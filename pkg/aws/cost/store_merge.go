package cost

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	// minMergeSaveAttempts is the fewest attempts a merge save's
	// re-read/re-apply/CAS loop makes before it gives up (saveMerged,
	// saveAccrualMerged).
	minMergeSaveAttempts = 8

	// mergeSaveBudget is how long a merge save keeps trying once it has made
	// minMergeSaveAttempts (#3096). An attempt is lost only to another
	// writer's save made between its read and its write, so a save that gave
	// up after 8 attempts, however little time they took, failed once 8 other
	// saves landed while it retried, as 16 or 32 uploads finishing at once on
	// one store do. Bounded by time, it gives up only when the store kept
	// changing for that long, and then loudly.
	mergeSaveBudget = 30 * time.Second

	// mergeSaveFirstBudget and mergeSaveThenBudget split mergeSaveBudget
	// between an operation's two saves when the second depends on the first
	// (#3096 review, round 2): a record's of its ledger and then of its
	// accrual entries, and a global budget's and then of its window. The
	// first keeps trying for mergeSaveFirstBudget, and the second for
	// mergeSaveThenBudget of its own, from when it begins, however long the
	// first took. Sharing 30 s left the second only its minimum attempts once
	// the first had taken them, so the records were saved and their entries
	// not, or the limits and not the window.
	mergeSaveFirstBudget = 20 * time.Second
	mergeSaveThenBudget  = 10 * time.Second

	// mergeSaveBusyAfter is how long an operation's saves retry before it
	// says, once, that the budget store is busy and it is still trying
	// (#3096 review, round 1), so a wait of up to mergeSaveBudget isn't
	// silent.
	mergeSaveBusyAfter = 5 * time.Second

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
// timestamp before cutting, and the cut splits no operation (ledgerCut).
func trimLedger(records []CostRecord, persisted, limit int, carried map[string]CarriedTotals) ([]CostRecord, map[string]CarriedTotals) {
	want := min(len(records)-limit, persisted)
	if want <= 0 {
		return records, carried
	}
	old := records[:persisted]
	sort.SliceStable(old, func(i, j int) bool { return old[i].Timestamp.Before(old[j].Timestamp) })
	trim := ledgerCut(operationGroups(records), persisted, want)
	if trim == 0 {
		return records, carried
	}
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

// ledgerCut returns how many of the oldest records trimLedger folds: want or
// more, at a cut that splits no operation, grouped as group has them
// (operationGroups, as countOperations groups them). group's first persisted
// entries are the store's records, oldest first, and the rest are this save's.
//
// #1609: an operation split by the cut (an --auto-tier upload's records, one
// per storage class) counts on both sides of it. So the cut moves past the
// last record of each operation it would split. An operation that reaches into
// this save's records can't be folded whole, since a save never folds its own
// additions, so the cut stops before its first record: as close to want as
// it can get there, and short of it if it must be. The ledger then stays over
// the cap until a later save, which has all of that operation's records and
// folds it whole. The cut used to run past it into this save's records, and
// was then cut back to every persisted record, so one such operation folded
// the whole stored ledger and the reports lost all their detail (the review's
// round 6).
func ledgerCut(group []int, persisted, want int) int {
	last := map[int]int{}
	for i, g := range group {
		last[g] = i
	}
	stop := persisted // the first record of the first operation into this save's
	for i := range persisted {
		if last[group[i]] >= persisted {
			stop = i
			break
		}
	}
	// A cut before record k splits nothing when no operation before it ends
	// at or after it.
	cut, reach := 0, -1
	for k := 1; k <= stop; k++ {
		reach = max(reach, last[group[k-1]])
		if reach < k {
			cut = k
			if k >= want {
				break
			}
		}
	}
	return cut
}

// saveMerged applies d to a fresh read of store and writes the result with the
// read's token, retrying when another writer got in first: a Save's conflict,
// or a read that kept meeting other writers' moves (#1609). It never writes when
// the read fails, so an unreadable store is never overwritten. wait(attempt)
// backs off between attempts; nil uses jittered exponential backoff. It gives
// up, loudly, once it has tried for mergeSaveBudget and made
// minMergeSaveAttempts (#3096).
func saveMerged(store BudgetStore, d ledgerDelta, wait func(attempt int)) error {
	return saveMergedWithin(context.Background(), store, d, wait, nil)
}

// saveMergedWithin is saveMerged under ctx, the store's
// (Manager.storeContext), and within bound, the deadline of the operation it
// saves for; nil is one of its own, on this host's clock. Once ctx has ended
// it makes no further attempt, and its backoff (nil wait) is cut short: a
// signal or a cancelled caller waited out the bound (#3096 review, round 1).
func saveMergedWithin(ctx context.Context, store BudgetStore, d ledgerDelta, wait func(attempt int), bound *mergeSaveDeadline) error {
	if bound == nil {
		bound = newMergeSaveDeadline(nil, nil)
	}
	var lastErr error
	attempt := 0
	for ; bound.more(attempt); attempt++ {
		if attempt > 0 {
			if err := bound.backoff(ctx, attempt, wait); err != nil {
				return fmt.Errorf("save budget store: %w, after %d save attempts in %s (the last: %w)", err, attempt,
					bound.elapsed(), lastErr)
			}
		}
		// Every attempt after the first is a re-read after another writer got
		// in first.
		fresh, tok, err := loadFor(store, attempt > 0)
		if errors.Is(err, ErrBudgetStoreConflict) {
			// #1609: writers kept moving the store's objects while it was read;
			// back off and read it again, as after a Save's conflict. The s3
			// store reads once for these re-reads (s3Store.reread), so its own
			// retries aren't nested in these (the review's round 4).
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
	return fmt.Errorf("budget store kept changing across %d save attempts in %s: %w", attempt, bound.elapsed(), lastErr)
}

// mergeSaveOp is one operation's merge saves (#3096 review, rounds 1 and
// 2): when it began, by now, and whether it has said that the store is
// busy, which it says once, with busy, once mergeSaveBusyAfter has passed
// since it began. Each of its saves keeps trying within a deadline of its
// own (deadline). It is used by one goroutine at a time.
type mergeSaveOp struct {
	now      func() time.Time
	start    time.Time
	busy     func(elapsed time.Duration)
	saidBusy bool
}

// newMergeSaveOp is an operation that begins now, by now, nil being
// time.Now, and says with busy, nil for nothing, that the store is busy.
func newMergeSaveOp(now func() time.Time, busy func(elapsed time.Duration)) *mergeSaveOp {
	if now == nil {
		now = time.Now
	}
	return &mergeSaveOp{now: now, start: now(), busy: busy}
}

// deadline is the deadline of a save of o that begins now and keeps trying
// for budget.
func (o *mergeSaveOp) deadline(budget time.Duration) *mergeSaveDeadline {
	return &mergeSaveDeadline{op: o, start: o.now(), budget: budget}
}

// mergeSaveDeadline bounds one merge save of an operation (#3096): it makes
// minMergeSaveAttempts at least, and another while less than budget has
// passed since the save began, by its operation's clock.
type mergeSaveDeadline struct {
	op     *mergeSaveOp
	start  time.Time
	budget time.Duration
}

// newMergeSaveDeadline is the deadline of a lone save, an operation of its
// own, which keeps trying for mergeSaveBudget, by now (nil is time.Now), and
// says with busy, nil for nothing, that the store is busy.
func newMergeSaveDeadline(now func() time.Time, busy func(elapsed time.Duration)) *mergeSaveDeadline {
	return newMergeSaveOp(now, busy).deadline(mergeSaveBudget)
}

// more reports whether to make attempt, from 0, of a save: before it backs
// off for it, so the last attempt isn't followed by a backoff.
func (b *mergeSaveDeadline) more(attempt int) bool {
	return attempt < minMergeSaveAttempts || !b.past()
}

// past reports whether the save's budget has passed since it began.
func (b *mergeSaveDeadline) past() bool {
	return b.op.now().Sub(b.start) >= b.budget
}

// elapsed is how long the save has tried, to the millisecond.
func (b *mergeSaveDeadline) elapsed() time.Duration {
	return b.op.now().Sub(b.start).Round(time.Millisecond)
}

// backoff waits before attempt with wait, or, when wait is nil, for
// mergeSaveDelay's backoff, cut short when ctx ends (waitReservation). Once
// mergeSaveBusyAfter has passed since the operation began, it first says,
// once for the operation, that the store is busy. It returns ctx's error
// once ctx has ended, and then no further attempt is to be made.
func (b *mergeSaveDeadline) backoff(ctx context.Context, attempt int, wait func(int)) error {
	if o := b.op; o.busy != nil && !o.saidBusy {
		if e := o.now().Sub(o.start); e >= mergeSaveBusyAfter {
			o.saidBusy = true
			o.busy(e.Round(time.Millisecond))
		}
	}
	if wait == nil {
		waitReservation(ctx, attempt)
	} else {
		wait(attempt)
	}
	return ctx.Err()
}

// busyNotice is a mergeSaveOp's busy that says on logger, in one line
// (stderr's, in the CLI), that the budget store is busy and the save is still
// trying (#3096 review, round 1). A nil logger says nothing.
func busyNotice(logger *slog.Logger) func(elapsed time.Duration) {
	if logger == nil {
		return nil
	}
	return func(elapsed time.Duration) {
		logger.Warn("budget store is busy: other writers keep saving to it first; still trying to save",
			"elapsed", elapsed.String())
	}
}

// rereader is a BudgetStore with a read of its own for saveMerged's re-read
// after another writer got in first (#1609): the s3 store's reads once
// (s3Store.reread).
type rereader interface {
	reread() (LedgerState, Token, error)
}

// loadFor reads store for saveMerged: with its reread, if it has one, when
// this is a re-read after another writer got in first, and with Load
// otherwise. saveMerged says which it is. The s3 store used to guess, taking
// any Load within 2s of another writer getting in first for saveMerged's
// re-read, so a budget gate reading then read once too, and failed on a move
// a full Load reads through (the review's round 6).
func loadFor(store BudgetStore, reread bool) (LedgerState, Token, error) {
	if r, ok := store.(rereader); ok && reread {
		return r.reread()
	}
	return store.Load()
}

// mergeSaveDelay is a merge save's backoff before attempt: jittered, so
// contending writers spread out instead of colliding in lockstep, and growing
// exponentially up to mergeSaveMaxWait.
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
