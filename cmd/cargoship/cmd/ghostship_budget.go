package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// agentBudget is the cost manager a `ghostship run` agent's cycles gate and
// record with, and the context it was loaded under, which its s3:// budget
// store reads and writes under for as long as it is used (#2956). The agent
// loaded it under the command's context, which nothing times out, and which
// the signal that stops the agent doesn't cancel: a store that took a
// cycle's record's save and never answered held the agent, past that
// signal, until a supervisor's SIGKILL lost the record. Its context has the
// command's values, not its cancellation, as a sync's gate's has
// (gateContext), and each of a cycle's calls of the store for a record
// bounds it by costRecordBound from when the call starts (record). A record
// the bound ends has failed, and its cycle leaves its budget reservation,
// which counts what the cycle stored. A manager whose context the bound
// ended can't reach its store, so it is loaded again before it is used
// again (manager), as the agent loaded it when it started, and loaded again
// until a load returns one: once in a cycle of the agent's sources at most,
// and, under --ignore-budget, waiting longer after each that fails
// (backOff). A nil agentBudget is a cycle's run with no agent's, as a
// test's is: it bounds nothing.
type agentBudget struct {
	parent context.Context // the command's, whose values each manager's context has
	mgr    *cost.Manager   // nil for none, as loadAgentManager returns
	ctx    context.Context // the one mgr was loaded under
	cancel context.CancelFunc
	// load loads a manager, as the agent starts and again (manager):
	// loadAgentManager, which a test replaces.
	load func(ctx context.Context, warn io.Writer, ignoreBudget bool) (*cost.Manager, error)
	// gaveUp is what a cycle's gate gave up on, as it ended ctx
	// (readStore), for the errors of the load again to name; "" when the
	// bound of a cost record ended it (endedBy).
	gaveUp string
	// stranded is the read or load of the agent's budget store that was
	// given up on and hasn't returned (strand), nil for none: while it is
	// out, the agent starts no read or load of a budget store (strandedErr,
	// #3090 review, rounds 3 and 4).
	stranded *strandedCall

	// now reads the agent's clocks (systemClock), which a test replaces;
	// started is when the agent's latest cycle began (beginCycle); and, of
	// the loads again since the last that returned a manager, failed is how
	// many failed in a row, why why the last did, failedAt when the cycle
	// that made it began, and, under --ignore-budget, retryAt when the next
	// may be made: at the first cycle that starts then or after, on either
	// clock (backOff, waits).
	now      func() clockReading
	started  clockReading
	failed   int
	why      error
	failedAt clockReading
	retryAt  clockReading
}

// clockReading is a reading of a `ghostship run` agent's two clocks
// (agentBudget.now): wall, the wall clock's, with no monotonic reading,
// which the errors name their times on; and mono, the monotonic clock's,
// since the agent began, which no step of the wall clock moves, and which,
// on Linux and darwin, stops while the host sleeps. A wait for a load again
// ends at its time on either, whichever comes first (agentBudget.waits).
type clockReading struct {
	wall time.Time
	mono time.Duration
}

// add is r, d later on both clocks.
func (r clockReading) add(d time.Duration) clockReading {
	return clockReading{wall: r.wall.Add(d), mono: r.mono + d}
}

// equal reports whether r and s are the same reading.
func (r clockReading) equal(s clockReading) bool { return r.wall.Equal(s.wall) && r.mono == s.mono }

// systemClock returns a reader of time.Now's clocks, for an agent that
// begins now.
func systemClock() func() clockReading {
	began := time.Now()
	return func() clockReading {
		t := time.Now()
		return clockReading{wall: t.Round(0), mono: t.Sub(began)}
	}
}

// reloadBackoffBase is how long a `ghostship run --ignore-budget` agent
// waits to load its budget store again after a load that failed (#2986
// review, round 4, 2): the wait doubles at each failure in a row, to
// reloadBackoffCap. A gated agent doesn't wait (round 6, 2). It is a var so
// a test can shorten it.
var reloadBackoffBase = time.Minute

// reloadBackoffCap is the longest wait for a load again (reloadBackoffBase).
const reloadBackoffCap = time.Hour

// newAgentBudget returns the agentBudget of the command whose context is
// parent, with no manager yet: the caller loads one (start), and defers its
// stop.
func newAgentBudget(parent context.Context) *agentBudget {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	return &agentBudget{parent: parent, ctx: ctx, cancel: cancel, load: loadAgentManager, now: systemClock()}
}

// loadAgentManager loads a `ghostship run` agent's cost manager under ctx,
// as the agent loads it when it starts, and again once the bound of a
// record ended the context it was loaded under (agentBudget.manager):
// through the budget gate (loadBudgetGate), which refuses a budget store
// that exists and can't be loaded, and a config file that sets a budget,
// and skips the check, with a warning on warn, when there is no store; and,
// under --ignore-budget, through ignoredBudgetLoad, whose error, of a store
// that exists and can't be loaded, is an ignoredLoadError, which refuses
// nothing (#2171). #2986 review, round 2, 2: the load again went another
// way, by loadCostManager, so a cycle was refused where a restarted agent
// warns and runs.
func loadAgentManager(ctx context.Context, warn io.Writer, ignoreBudget bool) (*cost.Manager, error) {
	if !ignoreBudget {
		return loadBudgetGate(ctx, warn, "run")
	}
	mgr, err := ignoredBudgetLoad(ctx)
	if err != nil {
		return nil, &ignoredLoadError{err: err}
	}
	return mgr, nil
}

// ignoredLoadError is loadAgentManager's error under --ignore-budget: of a
// budget store that exists and can't be loaded, which the flag doesn't
// refuse. The agent's start warns of it and runs with no manager, recording
// no cycle's cost, as v0.55.0 did; a reload logs it for its cycle, which runs
// unrecorded, and the next cycle loads again (agentBudget.reload).
type ignoredLoadError struct{ err error }

// Error is the load's.
func (e *ignoredLoadError) Error() string { return e.err.Error() }

// Unwrap returns the load's error.
func (e *ignoredLoadError) Unwrap() error { return e.err }

// errNoManagerAgain is agentBudget.manager's error of a load again that
// returned no manager and no error: of no budget store, which a start runs
// with no manager, its check skipped. The cycle does as a start does, and
// the next cycle loads again, with no wait (agentBudget.reload): a store
// made meanwhile gates the next cycle, as it would a restarted agent's.
var errNoManagerAgain = errors.New("no cost manager was loaded again")

// beginCycle notes that the agent's loop begins a cycle of its sources: a
// load again of the budget store that waits is made at the first cycle that
// starts at or after its time (manager), so the cycle's other sources wait
// on one that failed in it. A nil b notes nothing.
func (b *agentBudget) beginCycle() {
	if b == nil {
		return
	}
	b.started = b.now()
}

// cycleStart is when the cycle that loads began: as the agent's loop began
// its latest (beginCycle), or now for a caller with no loop.
func (b *agentBudget) cycleStart() clockReading {
	if b.started.wall.IsZero() {
		return b.now()
	}
	return b.started
}

// start loads b's first manager, as the agent starts, with its warnings on
// warn: an error refuses the run. Under --ignore-budget, a store that exists
// and can't be loaded refuses nothing: the agent runs with no manager, and
// records no cycle's cost, which warn says, as v0.55.0 did.
func (b *agentBudget) start(warn io.Writer, ignoreBudget bool) error {
	mgr, err := b.load(b.ctx, warn, ignoreBudget)
	if ignored := (*ignoredLoadError)(nil); errors.As(err, &ignored) {
		_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: the budget store could not be loaded, so no cycle's "+
			"cost is recorded: %v\n", ignored.err)
		mgr, err = nil, nil
	}
	b.mgr = mgr
	return err
}

// stop ends b's context, as the agent returns.
func (b *agentBudget) stop() { b.cancel() }

// record bounds b's budget store by costRecordBound from now, for a call of
// it a cycle makes for a record, signal or none. end, which the caller calls
// as the call returns, stops the bound, and reports whether the bound ended
// the store's context first: b's manager then can't reach its store, and is
// loaded again before it is used again. A nil b, or one with no manager,
// bounds nothing.
func (b *agentBudget) record() (end func() (expired bool)) {
	if b == nil || b.mgr == nil {
		return func() bool { return false }
	}
	ctx := b.ctx
	stop := recordBoundAfter(costRecordBound, b.cancel)
	return func() bool {
		stop()
		return ctx.Err() != nil
	}
}

// cycleGateBound bounds a cycle's budget gate's read of the agent's budget
// store again (agentBudget.readStore, #2987), as costRecordBound bounds a
// record's calls. A var of its own, so a test that shortens a record's
// bound doesn't bound its cycles' gates by it too, whose reads a healthy
// store, slowed by the race detector on a loaded runner, may answer past it
// (#3050).
var cycleGateBound = costRecordBound

// gateContext is ctx, the agent's, for a cycle's budget gate: its read of
// b's store again is readStore (withGateRead, #2987). A nil b, a cycle's
// run with no agent's, is ctx.
func (b *agentBudget) gateContext(ctx context.Context) context.Context {
	if b == nil {
		return ctx
	}
	return withGateRead(ctx, func(mgr *cost.Manager) error { return b.readStore(ctx, mgr) })
}

// gateReadKey is the key of the value withGateRead gives a context.
type gateReadKey struct{}

// withGateRead returns ctx, with read as the budget gate's read of its
// manager's store again (reloadGate), which the gate makes before it checks
// anything.
func withGateRead(ctx context.Context, read func(*cost.Manager) error) context.Context {
	return context.WithValue(ctx, gateReadKey{}, read)
}

// reloadGate is the budget gate's read of mgr's store again, under ctx,
// the gate's: the read withGateRead gave ctx, a ghostship cycle's, which is
// bounded (#2987), or mgr.Reload, as every other command's gate reads it.
func reloadGate(ctx context.Context, mgr *cost.Manager) error {
	if read, ok := ctx.Value(gateReadKey{}).(func(*cost.Manager) error); ok {
		return read(mgr)
	}
	return mgr.Reload()
}

// readStore is a cycle's budget gate's read of the agent's budget store
// again (#2987): mgr.Reload, given up on once cycleGateBound has passed, or
// once ctx, the agent's, ends, as its stop signal ends it. The read ran with
// neither, under the context b's manager was loaded under, which the signal
// doesn't cancel, so a store that took it and never answered held the agent
// past the signal, until a supervisor that waits for its stop timeout killed
// it. A local store's read takes no context, so a hung NFS mount held it
// whatever a context said: the read runs on its own, and, past giveUpGrace,
// is left to end, or not, as the store has it. That is safe for a read: it
// writes nothing, and nothing is stored yet at the gate, so the signal ends
// it at once, where it doesn't end a record, which outlives it. A read given
// up on is the gate's error, which refuses the cycle, as a store that can't
// be read does; it wraps ctx.Err() after the signal, so a --once run exits
// 130 or 143 (stoppedBySignal). b's store's context is ended with it, so an
// s3:// store's requests end, and b's manager, which the read left may still
// write to, is loaded again before a cycle uses one again (manager). Only
// the read is bounded: the gate's live prices keep their own bound, and its
// read and write of its reservation theirs (cost.Manager.ReserveUploads).
// One given up on that doesn't return within giveUpGrace is stranded: until
// it returns, each cycle is refused at once, with no read of its own
// (strandedErr), so a hung mount holds one call of the agent's, not one
// more each cycle. A nil b is mgr.Reload.
func (b *agentBudget) readStore(ctx context.Context, mgr *cost.Manager) error {
	if b == nil {
		return mgr.Reload()
	}
	if err := b.strandedErr(); err != nil {
		return err
	}
	store := shownStore()
	read := make(chan error, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		read <- mgr.Reload()
	}()
	bound := make(chan struct{})
	var once sync.Once
	stop := recordBoundAfter(cycleGateBound, func() { once.Do(func() { close(bound) }) })
	defer stop()
	select {
	case err := <-read:
		return err
	case <-ctx.Done():
		b.cancel()
		b.giveUp(returned, "read", "as the agent was stopping", store)
		b.gaveUp = "a budget gate's read of it that the agent's stop signal cut short"
		return fmt.Errorf("its read was cut short, as the agent is stopping (%v): %w", context.Cause(ctx), ctx.Err())
	case <-bound:
		b.cancel()
		b.giveUp(returned, "read", fmt.Sprintf("after %v", cycleGateBound), store)
		b.gaveUp = fmt.Sprintf("a budget gate's read of it that didn't finish within %v", cycleGateBound)
		return fmt.Errorf("the budget store didn't answer within %v, the bound of a cycle's budget gate; the agent's "+
			"next cycle loads it again", cycleGateBound)
	}
}

// giveUpGrace is how long a read or a load of the agent's budget store is
// waited for once its context is ended, by its bound or the agent's
// signal, before it is given up on: an s3:// store's ends with its context,
// within it, and a local store's, which takes none, may not end at all.
const giveUpGrace = time.Second

// giveUp waits up to giveUpGrace for a read or load of b's store, what,
// that a bound or the signal ended, how, to return, as returned is closed.
// What it returns is dropped, then too: it was given up on. One that
// doesn't return is stranded (strand); store names the store it was of.
func (b *agentBudget) giveUp(returned <-chan struct{}, what, how, store string) {
	select {
	case <-returned:
	case <-time.After(giveUpGrace):
		b.strand(returned, what, how, store)
	}
}

// strandedCall is a read or a load of the agent's budget store that was
// given up on, and that hadn't returned within giveUpGrace (giveUp). On a
// hung NFS mount it may not return for as long as the mount hangs, holding
// a goroutine, and the OS thread it blocks in the kernel, until it does.
type strandedCall struct {
	returned <-chan struct{} // closed as it returns
	what     string          // "read" or "load"
	how      string          // how it was given up on: "after 2m0s", or as the agent was stopping
	at       time.Time       // when, on the wall clock
	store    string          // the store it was of, as it started (shownStore)
}

// shownStore is the location of the agent's budget store, as a read or
// load of it starts, made safe to show (termsafe): its spec where it can't
// be resolved, or "the budget store". It is only what the error of a call
// that is stranded names: the agent waits on one of any store (strandedErr).
func shownStore() string {
	gate, err := gateBudgetStore()
	if err != nil {
		return "the budget store"
	}
	where, err := cost.StoreLocation(gate.spec)
	if err != nil {
		where = gate.spec
	}
	return termsafe.Line(where)
}

// strand notes a read or load of the agent's budget store, store, what,
// given up on, how, that hasn't returned, as returned is closed: until it
// does, b starts no read or load of a budget store (strandedErr). #3090
// review, round 3: each cycle started one more on a hung mount, each
// holding an OS thread, until the agent reached Go's limit of 10,000 and
// crashed, in days.
func (b *agentBudget) strand(returned <-chan struct{}, what, how, store string) {
	b.stranded = &strandedCall{returned: returned, what: what, how: how, at: b.now().wall, store: store}
}

// strandedErr is the error of a read or load of a budget store that b
// would start while one given up on hasn't returned (strand), nil when
// none is out. One that has returned is forgotten, and what it returned
// dropped, so the next call is made as before. So the agent has no more
// than one call stranded at a time. #3090 review, round 4: not by store,
// as round 3 had it: the store was resolved again for each check, so a
// config that named another, a path through a symlink, or one that didn't
// resolve missed the call stranded, and a second call of a hung store was
// stranded too. An agent has one store.
func (b *agentBudget) strandedErr() error {
	c := b.stranded
	if c == nil {
		return nil
	}
	select {
	case <-c.returned:
		b.stranded = nil
		return nil
	default:
	}
	return fmt.Errorf("the budget store's previous %s, given up on %s at %s, hasn't returned, so the store \"%s\" may "+
		"be hung: the agent reads and loads no budget store until that one returns", c.what, c.how,
		c.at.UTC().Format(time.RFC3339), c.store)
}

// endedBy is what ended the context b's manager was loaded under, as the
// errors of the load again (manager) name it: the bound of a cost record,
// unless a cycle's gate gave up on its read of the store (readStore).
func (b *agentBudget) endedBy() string {
	if b.gaveUp != "" {
		return b.gaveUp
	}
	return fmt.Sprintf("a cost record that didn't finish within %v", costRecordBound)
}

// recordBoundAfter calls end, which ends the agent's budget store, once d
// has passed, as the bound of a cycle's record does (agentBudget.record),
// and returns what stops it. A var, so a test whose store stalls a record
// ends the bound as the stall begins, with a bound wide enough for the
// record's calls the store answers (#3050): a short one alone also ended
// a record whose calls a healthy store, slowed by the race detector on a
// loaded runner, answered late, before the stall was reached.
var recordBoundAfter = func(d time.Duration, end func()) (stop func() bool) {
	return time.AfterFunc(d, end).Stop
}

// manager is the manager a cycle gates and records with, nil for none, as
// loadAgentManager returns: b's, or, once the bound of a record, or a
// cycle's gate that gave up on its read (readStore), ended the context b's
// was loaded under, another, loaded under a context of its own as the agent
// loads its first (start), with its warnings on warn, so the agent does as a
// restarted one would. ctx, the agent's, which its signal cancels, ends the
// load, as costRecordBound does: the store that didn't answer a record's
// call may not answer the load either, and the cycle has stored nothing yet.
// A load either ends is given up on, a local store's too, whose load takes
// no context (#3090 review, 1); while a read or load given up on hasn't
// returned, none is started (strandedErr). A load either ended, or that
// failed, is the
// error, as is one that returned no manager (errNoManagerAgain), and none of
// them is kept, so a later cycle loads again. #2986 review, round 3: one
// that returned none was kept under a live context, so a quick failure of
// one load under --ignore-budget stopped each later cycle's record for the
// agent's life, with no word, where a restarted agent records. A load that
// failed, or that its bound ended, is the error of the rest of its cycle,
// and, under --ignore-budget, of each cycle until the next is due (backOff),
// which loads nothing; one the signal ended, or that returned no manager,
// sets no wait.
func (b *agentBudget) manager(ctx context.Context, warn io.Writer, ignoreBudget bool) (*cost.Manager, error) {
	if b.ctx.Err() == nil {
		return b.mgr, nil
	}
	if ctx.Err() != nil {
		return nil, b.stopping(ctx)
	}
	if b.waits() {
		return nil, b.waiting()
	}
	if err := b.strandedErr(); err != nil {
		return nil, err
	}
	store := shownStore()
	lctx, cancel := context.WithCancel(context.WithoutCancel(b.parent))
	unlink := context.AfterFunc(ctx, cancel)
	bound := time.AfterFunc(costRecordBound, cancel)
	// #3090 review, 1: a local store's load takes no context, so a hung
	// NFS mount held the agent whatever lctx said, past its signal too. The
	// load runs on its own, and is given up on as lctx ends, which is safe
	// for a load: it writes nothing, and what it returns is dropped.
	type loaded struct {
		mgr  *cost.Manager
		err  error
		said string
	}
	got := make(chan loaded, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		var said strings.Builder
		mgr, err := b.load(lctx, &said, ignoreBudget)
		got <- loaded{mgr: mgr, err: err, said: said.String()}
	}()
	var l loaded
	select {
	case l = <-got:
	case <-lctx.Done():
		how := fmt.Sprintf("after %v", costRecordBound)
		if ctx.Err() != nil {
			how = "as the agent was stopping"
		}
		b.giveUp(returned, "load", how, store) // what it returns is dropped
	}
	bound.Stop()
	unlink()
	switch {
	case ctx.Err() != nil:
		cancel()
		return nil, b.stopping(ctx)
	case lctx.Err() != nil:
		cancel()
		after := "a cost record that didn't finish within that bound either"
		if b.gaveUp != "" {
			after = b.gaveUp
		}
		return nil, b.backOff(fmt.Errorf("the budget store didn't answer within %v as it was loaded again, after %s",
			costRecordBound, after), ignoreBudget)
	}
	_, _ = io.WriteString(warn, l.said)
	mgr, err := l.mgr, l.err
	if err != nil {
		cancel()
		return nil, b.backOff(fmt.Errorf("loading the budget store again, after %s: %w", b.endedBy(), err),
			ignoreBudget)
	}
	b.failed, b.why, b.failedAt, b.retryAt = 0, nil, clockReading{}, clockReading{} // the load returned: the wait ends
	if mgr == nil {
		// #2986 review, round 5, 1: no store, which isn't a failure, so no
		// wait. One left a gated agent's cycles unchecked, and unrecorded,
		// for as long as an hour after the store was made again.
		cancel()
		return nil, fmt.Errorf("%w, after %s", errNoManagerAgain, b.endedBy())
	}
	b.mgr, b.ctx, b.cancel, b.gaveUp = mgr, lctx, cancel, ""
	return mgr, nil
}

// waits reports whether the cycle that loads waits on a load again that
// failed (backOff), and so loads nothing. The failed load's own cycle does,
// so its other sources wait on it; and, under --ignore-budget, so does each
// that starts before retryAt on both clocks. The wait ends at retryAt on
// either, whichever comes first (#2986 review, round 7): on the monotonic
// clock alone, a step of the wall clock forward, or a sleep of the host,
// which stops the monotonic clock, let the time the error names pass with
// no load; on the wall clock alone, a step back held the load as long
// (round 6, 1). No cycle that starts before the failed load's on the wall
// clock waits, as only a step back can.
func (b *agentBudget) waits() bool {
	start := b.cycleStart()
	switch {
	case b.failed == 0, start.wall.Before(b.failedAt.wall):
		return false
	case start.equal(b.failedAt):
		return true
	case b.retryAt.wall.IsZero(): // a gated agent's: its next cycle loads
		return false
	}
	return start.mono < b.retryAt.mono && start.wall.Before(b.retryAt.wall)
}

// backOff notes a load again that failed with err, or that its bound
// ended, and returns the error of the cycle that made it (#2986 review,
// rounds 4 to 6). The cycle's other sources wait on it (waits), and are
// refused with it, or, under --ignore-budget, run unrecorded. A gated
// agent's next cycle loads again: it refuses its cycles while the store
// can't be loaded, so a wait spares it nothing, and delays the first cycle
// it can run, after the store recovers, where a restarted agent runs at
// once. Under --ignore-budget, the cycles run, and a load each would delay
// each by a bound when the store doesn't answer: the next load is made at
// the first cycle that starts at or after retryAt, the start of the cycle
// that made the load, plus reloadBackoffBase after the first failure in a
// row, doubled at each after it, to reloadBackoffCap. That is wall time, so
// a cycle longer than the agent's interval, or a scan_interval it adopts,
// moves neither when the next load is made, nor what the error says of it.
// retryAt is moved on, on both clocks, to the second the error names, which
// the load is made at, or before, as the monotonic clock comes to it first
// (waits).
func (b *agentBudget) backOff(err error, ignoreBudget bool) error {
	b.failed++
	b.why, b.failedAt, b.retryAt = err, b.cycleStart(), clockReading{}
	if !ignoreBudget {
		return b.waiting()
	}
	wait := reloadBackoffBase
	for i := 1; i < b.failed && wait < reloadBackoffCap; i++ {
		wait *= 2
	}
	if wait > reloadBackoffCap {
		wait = reloadBackoffCap
	}
	at := b.failedAt.add(wait)
	if part := at.wall.Sub(at.wall.Truncate(time.Second)); part > 0 { // of a second, on the wall clock
		at = at.add(time.Second - part)
	}
	b.retryAt = at
	return b.waiting()
}

// waiting is the error of a cycle whose load again waits on loads that
// failed (backOff): the last one's, and when the next is tried.
func (b *agentBudget) waiting() error {
	return &reloadError{err: b.why, failed: b.failed, at: b.retryAt.wall}
}

// reloadError is a load again of an agent's manager that failed, or that
// a cycle didn't make, as it waits on one that failed (agentBudget.backOff).
type reloadError struct {
	err    error     // the last failed load's
	failed int       // loads that failed in a row
	at     time.Time // the next is made at the first cycle that starts then or after, or sooner; zero: the next cycle
}

// Error says why the last load failed, and when the next is tried: a gated
// agent's next cycle, or, under --ignore-budget, its first that starts at
// or after a time, or sooner, as the monotonic clock comes to it first.
func (e *reloadError) Error() string {
	if e.at.IsZero() {
		return fmt.Sprintf("%v; the agent's next cycle loads the budget store again (%d failed in a row)", e.err,
			e.failed)
	}
	return fmt.Sprintf("%v; it is loaded again at the agent's first cycle that starts at or after %s (%d failed in "+
		"a row; the wait doubles at each, from %v to %v)", e.err, e.at.UTC().Format(time.RFC3339), e.failed,
		reloadBackoffBase, reloadBackoffCap)
}

// Unwrap returns the last failed load's error.
func (e *reloadError) Unwrap() error { return e.err }

// stopping is manager's error once ctx, the agent's, ended: it wraps
// ctx.Err(), so a --once run the signal stopped exits 130 or 143
// (stoppedBySignal), as one whose cycle the signal ended does.
func (b *agentBudget) stopping(ctx context.Context) error {
	return fmt.Errorf("the budget store, after %s, wasn't loaded again, as the agent is stopping (%v): %w",
		b.endedBy(), context.Cause(ctx), ctx.Err())
}

// reload is manager for a cycle of p, with its warnings on warn. One that
// can't be loaded again refuses the cycle, as the agent refuses to start,
// unless the agent runs with --ignore-budget, which skips the check, not
// the record (#2171), or the load found no budget store, which a start runs
// with its check skipped (errNoManagerAgain). The cycle then runs with no
// manager, so its cost isn't recorded, which warn says, each such cycle,
// with when the store is loaded again and the command that records the
// cycle. Once the agent's signal ended ctx, its error is the cycle's, as
// the agent stops, --ignore-budget or not: it starts no cycle under a
// context the signal ended, and wraps ctx.Err(), so a --once run exits 130
// or 143 (stoppedBySignal; #2986 review, round 4, 1). A nil b, a cycle's
// run with no agent's, is p.costMgr.
func (b *agentBudget) reload(ctx context.Context, p syncRunParams, warn io.Writer) (*cost.Manager, error) {
	if b == nil {
		return p.costMgr, nil
	}
	mgr, err := b.manager(ctx, warn, p.ignoreBudget)
	switch {
	case err == nil:
		return mgr, nil
	case ctx.Err() != nil:
		if !errors.Is(err, ctx.Err()) {
			err = b.stopping(ctx)
		}
		return nil, err
	case !p.ignoreBudget && !errors.Is(err, errNoManagerAgain):
		return nil, err
	}
	next := "" // a reloadError says when the store is loaded again
	if r := (*reloadError)(nil); !errors.As(err, &r) {
		next = ", and the next cycle loads the budget store again"
	}
	_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: %v, so this cycle's cost isn't recorded%s; %s\n", // #3013
		err, next, cost.AdoptText(p.projectID, cost.UploadLocation(p.bucket, p.prefix), "", ""))
	return nil, nil
}

// cycleManager is reload for the agent's loop, as a cycle of p, one of its
// sources, starts, with the warnings on log.
func (b *agentBudget) cycleManager(ctx context.Context, p syncRunParams, log *slog.Logger) (*cost.Manager, error) {
	var warn strings.Builder
	mgr, err := b.reload(ctx, p, &warn)
	if said := noteLines(warn.String()); said != "" {
		log.Warn("budget store", "warning", said)
	}
	return mgr, err
}
