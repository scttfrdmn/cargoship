package cmd

import (
	"context"
	"fmt"
	"log/slog"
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
// (gateContext), and each record bounds it by costRecordBound from when the
// record starts (record). A record the bound ends has failed, and its cycle
// leaves its budget reservation, which counts what the cycle stored. A
// manager whose context the bound ended can't reach its store, so the next
// cycle loads another (manager). A nil agentBudget is a cycle's run with no
// agent's, as a test's is: it bounds nothing.
type agentBudget struct {
	parent context.Context // the command's, whose values each manager's context has
	mgr    *cost.Manager   // nil for none: no budget store as the agent started
	ctx    context.Context // the one mgr was loaded under
	cancel context.CancelFunc
	// load loads a manager again (manager): loadCostManager, which a test
	// replaces.
	load func(context.Context) (*cost.Manager, error)
}

// newAgentBudget returns the agentBudget of the command whose context is
// parent, with no manager yet: the caller loads one under its ctx, sets its
// mgr, and defers its stop.
func newAgentBudget(parent context.Context) *agentBudget {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	return &agentBudget{parent: parent, ctx: ctx, cancel: cancel, load: loadCostManager}
}

// stop ends b's context, as the agent returns.
func (b *agentBudget) stop() { b.cancel() }

// record bounds b's budget store by costRecordBound from now, for a record
// of a cycle's cost, signal or none. end, which the record calls as it
// returns, stops the bound, and reports whether the bound ended the store's
// context first: b's manager then can't reach its store, and the next cycle
// loads another. A nil b, or one with no manager, bounds nothing.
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

// expired is the error of a record, or a gate, that a cycle can't make once
// the bound of a record it made before ended the context b's manager was
// loaded under, nil while the manager can reach its store. The next cycle
// loads it again (manager).
func (b *agentBudget) expired() error {
	if b == nil || b.ctx.Err() == nil {
		return nil
	}
	return fmt.Errorf("the budget store didn't answer an earlier cost record of this cycle within %v, so this cycle "+
		"can't reach it; the next cycle loads it again", costRecordBound)
}

// manager is the manager a cycle gates and records with, nil for none: b's,
// or, once the bound of a record ended the context b's was loaded under,
// another, loaded under a context of its own, as the agent's first was.
// ctx, the agent's, which its signal cancels, ends the load, as
// costRecordBound does: the store that didn't answer the record may not
// answer the load either, and the cycle has stored nothing yet. A load that
// fails, or that either ended, is the error, and the next cycle loads again.
func (b *agentBudget) manager(ctx context.Context) (*cost.Manager, error) {
	if b == nil {
		return nil, nil
	}
	if b.ctx.Err() == nil {
		return b.mgr, nil
	}
	if ctx.Err() != nil {
		// ctx.Err(), so a --once run the signal stopped exits 130 or 143
		// (stoppedBySignal), as one whose cycle the signal ended does.
		return nil, fmt.Errorf("the budget store didn't answer a cost record within %v, and wasn't loaded again, as "+
			"the agent is stopping (%v): %w", costRecordBound, context.Cause(ctx), ctx.Err())
	}
	lctx, cancel := context.WithCancel(context.WithoutCancel(b.parent))
	unlink := context.AfterFunc(ctx, cancel)
	bound := time.AfterFunc(costRecordBound, cancel)
	mgr, err := b.load(lctx)
	bound.Stop()
	unlink()
	if err == nil && lctx.Err() != nil {
		err = context.Cause(lctx)
	}
	if err != nil {
		cancel() // the next cycle loads again
		return nil, fmt.Errorf("the budget store didn't answer a cost record within %v, and could not be loaded "+
			"again: %w", costRecordBound, err)
	}
	b.mgr, b.ctx, b.cancel = mgr, lctx, cancel
	return mgr, nil
}

// cycleManager is manager for a cycle of p, one of the agent's sources. One
// that can't be loaded again fails the cycle, as a gate that can't read the
// budget store again does (gateBudgetCaps), unless the agent runs with
// --ignore-budget, which skips the check, not the record (#2171): the cycle
// then runs with no manager, so its cost isn't recorded, which log says,
// with the command that records it.
func (b *agentBudget) cycleManager(ctx context.Context, p syncRunParams, log *slog.Logger) (*cost.Manager, error) {
	mgr, err := b.manager(ctx)
	switch {
	case err == nil:
		return mgr, nil
	case !p.ignoreBudget:
		return nil, fmt.Errorf("refusing: budgets can't be enforced because %w (repair the store, or pass "+
			"--ignore-budget to skip the budget check)", err)
	}
	log.Warn("cost tracking skipped", "err", fmt.Sprintf("%v, so this cycle's cost isn't recorded; `%s` records it",
		err, cost.ReconcileCommand(p.projectID, cost.UploadLocation(p.bucket, p.prefix))))
	return nil, nil
}
