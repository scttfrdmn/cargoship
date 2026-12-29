package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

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
// at each cycle until a load returns one. A nil agentBudget is a cycle's run
// with no agent's, as a test's is: it bounds nothing.
type agentBudget struct {
	parent context.Context // the command's, whose values each manager's context has
	mgr    *cost.Manager   // nil for none, as loadAgentManager returns
	ctx    context.Context // the one mgr was loaded under
	cancel context.CancelFunc
	// load loads a manager, as the agent starts and again (manager):
	// loadAgentManager, which a test replaces.
	load func(ctx context.Context, warn io.Writer, ignoreBudget bool) (*cost.Manager, error)
}

// newAgentBudget returns the agentBudget of the command whose context is
// parent, with no manager yet: the caller loads one (start), and defers its
// stop.
func newAgentBudget(parent context.Context) *agentBudget {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	return &agentBudget{parent: parent, ctx: ctx, cancel: cancel, load: loadAgentManager}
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
// the next cycle loads again (agentBudget.reload).
var errNoManagerAgain = errors.New("no cost manager was loaded again")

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
	t := time.AfterFunc(costRecordBound, b.cancel)
	return func() bool {
		t.Stop()
		return ctx.Err() != nil
	}
}

// manager is the manager a cycle gates and records with, nil for none, as
// loadAgentManager returns: b's, or, once the bound of a record ended the
// context b's was loaded under, another, loaded under a context of its own
// as the agent loads its first (start), with its warnings on warn, so the
// agent does as a restarted one would. ctx, the agent's, which its signal
// cancels, ends the load, as costRecordBound does: the store that didn't
// answer a record's call may not answer the load either, and the cycle has
// stored nothing yet. A load either ended, or that failed, is the error, as
// is one that returned no manager (errNoManagerAgain), and none of them is
// kept, so the next cycle loads again. #2986 review, round 3: one that
// returned none was kept under a live context, so a quick failure of one
// load under --ignore-budget stopped each later cycle's record for the
// agent's life, with no word, where a restarted agent records.
func (b *agentBudget) manager(ctx context.Context, warn io.Writer, ignoreBudget bool) (*cost.Manager, error) {
	if b.ctx.Err() == nil {
		return b.mgr, nil
	}
	if ctx.Err() != nil {
		return nil, b.stopping(ctx)
	}
	lctx, cancel := context.WithCancel(context.WithoutCancel(b.parent))
	unlink := context.AfterFunc(ctx, cancel)
	bound := time.AfterFunc(costRecordBound, cancel)
	var said strings.Builder
	mgr, err := b.load(lctx, &said, ignoreBudget)
	bound.Stop()
	unlink()
	switch {
	case ctx.Err() != nil:
		cancel()
		return nil, b.stopping(ctx)
	case lctx.Err() != nil:
		cancel() // the next cycle loads again
		return nil, fmt.Errorf("the budget store didn't answer within %v as it was loaded again, after a cost "+
			"record that didn't finish within that bound either", costRecordBound)
	}
	_, _ = io.WriteString(warn, said.String())
	if err != nil || mgr == nil {
		cancel() // the next cycle loads again
		if err == nil {
			return nil, fmt.Errorf("%w, after a cost record that didn't finish within %v", errNoManagerAgain,
				costRecordBound)
		}
		return nil, fmt.Errorf("loading the budget store again, after a cost record that didn't finish within %v: "+
			"%w", costRecordBound, err)
	}
	b.mgr, b.ctx, b.cancel = mgr, lctx, cancel
	return mgr, nil
}

// stopping is manager's error once ctx, the agent's, ended: it wraps
// ctx.Err(), so a --once run the signal stopped exits 130 or 143
// (stoppedBySignal), as one whose cycle the signal ended does.
func (b *agentBudget) stopping(ctx context.Context) error {
	return fmt.Errorf("the budget store, after a cost record that didn't finish within %v, wasn't loaded again, as "+
		"the agent is stopping (%v): %w", costRecordBound, context.Cause(ctx), ctx.Err())
}

// reload is manager for a cycle of p, with its warnings on warn. One that
// can't be loaded again refuses the cycle, as the agent refuses to start,
// unless the agent runs with --ignore-budget, which skips the check, not
// the record (#2171), or the load found no budget store, which a start runs
// with its check skipped (errNoManagerAgain). The cycle then runs with no
// manager, so its cost isn't recorded, which warn says, each such cycle,
// with the command that records it, and the next cycle loads again. A nil
// b, a cycle's run with no agent's, is p.costMgr.
func (b *agentBudget) reload(ctx context.Context, p syncRunParams, warn io.Writer) (*cost.Manager, error) {
	if b == nil {
		return p.costMgr, nil
	}
	mgr, err := b.manager(ctx, warn, p.ignoreBudget)
	if err == nil || (!p.ignoreBudget && !errors.Is(err, errNoManagerAgain)) {
		return mgr, err
	}
	again := ", and the next cycle loads the budget store again"
	if ctx.Err() != nil {
		again = "" // the agent is stopping
	}
	_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: %v, so this cycle's cost isn't recorded%s; `%s` records it\n",
		err, again, cost.ReconcileCommand(p.projectID, cost.UploadLocation(p.bucket, p.prefix)))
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
