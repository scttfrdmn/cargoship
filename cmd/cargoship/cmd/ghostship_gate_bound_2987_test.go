package cmd

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// shortGateBound sets cycleGateBound to d for t.
func shortGateBound(t *testing.T, d time.Duration) {
	t.Helper()
	prev := cycleGateBound
	cycleGateBound = d
	t.Cleanup(func() { cycleGateBound = prev })
}

// localGatedBudget returns an agentBudget whose manager is of a local
// budget store at path, as a gated agent's cycle has one, and the manager.
func localGatedBudget(t *testing.T, path string) (*agentBudget, *cost.Manager) {
	t.Helper()
	b := newAgentBudget(context.WithValue(context.Background(), testBudgetKey{}, "agent"))
	t.Cleanup(b.stop)
	mgr := gateManager(t, path)
	b.mgr = mgr
	return b, mgr
}

// TestReloadGate pins the budget gate's read of its store again (#2987):
// a ghostship cycle's is the read its context carries (withGateRead), and
// every other command's is the manager's Reload.
func TestReloadGate(t *testing.T) {
	mgr := gateManager(t, filepath.Join(t.TempDir(), "budgets.json"))
	require.NoError(t, reloadGate(context.Background(), mgr), "a command's gate reads the store itself")

	errRead := errors.New("cargoship-test: the cycle's read")
	var readOf *cost.Manager
	ctx := withGateRead(context.Background(), func(m *cost.Manager) error {
		readOf = m
		return errRead
	})
	assert.ErrorIs(t, reloadGate(ctx, mgr), errRead, "a cycle's gate reads it as its context says")
	assert.Same(t, mgr, readOf, "the gate's manager")
}

// TestAgentBudget_GateContext: a cycle's gate reads the store through the
// agent's budget (readStore); a cycle with no agent's reads it itself.
func TestAgentBudget_GateContext(t *testing.T) {
	var none *agentBudget
	ctx := context.Background()
	assert.Equal(t, ctx, none.gateContext(ctx), "no agent's: the gate reads the store itself")
	assert.NoError(t, none.readStore(ctx, gateManager(t, filepath.Join(t.TempDir(), "budgets.json"))))

	b, mgr := localGatedBudget(t, filepath.Join(t.TempDir(), "budgets.json"))
	require.NoError(t, reloadGate(b.gateContext(ctx), mgr))
	assert.NoError(t, b.ctx.Err(), "a read within its bound leaves the store's context")
}

// TestAgentBudget_AGatesReadWithinItsBoundKeepsTheManager: a read that
// returns within its bound, before the signal, stops the bound: neither it
// nor a signal after it ends the store's context, which the cycle's record
// is made under, and the manager stays the agent's.
func TestAgentBudget_AGatesReadWithinItsBoundKeepsTheManager(t *testing.T) {
	shortGateBound(t, 50*time.Millisecond)
	b, mgr := localGatedBudget(t, filepath.Join(t.TempDir(), "budgets.json"))
	signal, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	require.NoError(t, b.readStore(signal, mgr))
	sigterm()
	time.Sleep(3 * cycleGateBound)
	require.NoError(t, b.ctx.Err(), "the bound stopped as the read returned, and the signal came after it")
	got, err := b.manager(context.Background(), nil, false)
	require.NoError(t, err)
	assert.Same(t, mgr, got)
}
