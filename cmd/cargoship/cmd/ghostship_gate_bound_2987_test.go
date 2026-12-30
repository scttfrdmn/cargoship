package cmd

import (
	"context"
	"errors"
	"io"
	"strings"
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

// gatedBudget returns an agentBudget with a manager, as a gated agent's
// cycle has one, and the manager.
func gatedBudget(t *testing.T) (*agentBudget, *cost.Manager) {
	t.Helper()
	b := newAgentBudget(context.WithValue(context.Background(), testBudgetKey{}, "agent"))
	t.Cleanup(b.stop)
	mgr := &cost.Manager{}
	b.mgr = mgr
	return b, mgr
}

// requireEnded fails t unless b's store's context ends within a few
// seconds.
func requireEnded(t *testing.T, b *agentBudget, why string) {
	t.Helper()
	select {
	case <-b.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal(why)
	}
}

// TestAgentBudget_AGatesBoundEndsTheManagersStore pins #2987: a cycle's
// budget gate bounds the context the agent's manager was loaded under by
// cycleGateBound from when it starts, so a store that never answers the
// gate's read can't hold the agent. The manager can't reach its store once
// the bound ended that context, so the next cycle loads another.
func TestAgentBudget_AGatesBoundEndsTheManagersStore(t *testing.T) {
	shortGateBound(t, 50*time.Millisecond)
	b, _ := gatedBudget(t)
	end := b.gate(context.Background())
	requireEnded(t, b, "cycleGateBound didn't end the store's context")
	assert.True(t, end(), "the gate says its bound ended it")

	second := &cost.Manager{}
	b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) { return second, nil }
	got, err := b.manager(context.Background(), io.Discard, false)
	require.NoError(t, err)
	assert.Same(t, second, got, "the next cycle loads another manager")
}

// TestAgentBudget_TheSignalEndsAGateAtOnce: nothing is stored yet at the
// gate, so the agent's stop signal ends the gate's store at once, well
// within its bound, where it doesn't end a record's (#2956).
func TestAgentBudget_TheSignalEndsAGateAtOnce(t *testing.T) {
	shortGateBound(t, time.Hour)
	b, _ := gatedBudget(t)
	signal, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	end := b.gate(signal)
	require.NoError(t, b.ctx.Err(), "nothing ends the store's context before the signal")
	sigterm()
	requireEnded(t, b, "the signal didn't end the gate's store")
	assert.True(t, end(), "the gate says the signal ended it")
}

// TestAgentBudget_AGateWithinItsBoundKeepsTheManager: a gate that returns
// within its bound, before the signal, stops both: neither the bound nor a
// signal after it ends the store's context, which the cycle's record is
// made under, and the manager stays the agent's.
func TestAgentBudget_AGateWithinItsBoundKeepsTheManager(t *testing.T) {
	shortGateBound(t, 50*time.Millisecond)
	b, mgr := gatedBudget(t)
	b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) {
		t.Error("a manager whose store's context is live was loaded again")
		return nil, errors.New("cargoship-test: not loaded")
	}
	signal, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	end := b.gate(signal)
	assert.False(t, end(), "the gate returned within its bound")
	sigterm()
	time.Sleep(3 * cycleGateBound)
	require.NoError(t, b.ctx.Err(), "the bound and the signal stopped as the gate returned")
	got, err := b.manager(context.Background(), io.Discard, false)
	require.NoError(t, err)
	assert.Same(t, mgr, got)
}

// TestAgentBudget_AGatesBoundIsItsOwn: a test that shortens a record's
// bound, costRecordBound, doesn't bound its cycles' gates by it (#3050).
func TestAgentBudget_AGatesBoundIsItsOwn(t *testing.T) {
	shortBound(t, 10*time.Millisecond)
	shortGateBound(t, time.Hour)
	b, _ := gatedBudget(t)
	end := b.gate(context.Background())
	time.Sleep(10 * costRecordBound)
	assert.NoError(t, b.ctx.Err(), "costRecordBound ended a gate")
	assert.False(t, end())
}

// TestAgentBudget_NoGateBoundWithoutAManager: a cycle with no agent's
// budget, as a test's is, or with no manager, has nothing to bound.
func TestAgentBudget_NoGateBoundWithoutAManager(t *testing.T) {
	shortGateBound(t, 10*time.Millisecond)
	var none *agentBudget
	assert.False(t, none.gate(context.Background())(), "a nil agentBudget")
	b := newAgentBudget(context.Background())
	defer b.stop()
	end := b.gate(context.Background())
	time.Sleep(10 * cycleGateBound)
	assert.NoError(t, b.ctx.Err(), "no manager, no bound")
	assert.False(t, end())
}

// TestAgentBudget_AnEndedGateRefusesTheCycle pins what a cycle whose gate
// the bound or the signal ended returns (gateEnded): a refusal, whatever
// the gate found, as its manager can't reach the store to record the
// cycle, which says why; and, after the signal, an error that wraps
// context.Canceled, so a --once run exits as the signal stopped it.
func TestAgentBudget_AnEndedGateRefusesTheCycle(t *testing.T) {
	shortGateBound(t, 3*time.Second)
	b, _ := gatedBudget(t)
	gateErr := errors.New("refusing: budgets can't be enforced because the budget store could not be re-read: " +
		"cargoship-test (repair the store, or pass --ignore-budget to skip the budget check)")
	stopped, sigterm := context.WithCancel(context.Background())
	sigterm()
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		err      error
		said     []string
		stopping bool
	}{
		{"the bound ended a gate that failed", context.Background(), gateErr,
			[]string{gateErr.Error(), "(the budget store didn't answer the gate within 3s, the bound of a cycle's budget gate; " +
				"the agent's next cycle loads the budget store again)"}, false},
		{"the signal ended a gate that failed", stopped, gateErr,
			[]string{gateErr.Error(), "; the agent is stopping (context canceled), which cut the budget gate short"}, true},
		{"the bound ended a gate that let the cycle through", context.Background(), nil,
			[]string{"refusing: the budget gate let this cycle through, but took longer than 3s, the bound of a cycle's budget gate",
				"the cycle stores nothing, and the agent's next cycle loads the budget store again"}, false},
		{"the signal ended a gate that let the cycle through", stopped, nil,
			[]string{"the budget gate let this cycle through as the agent was stopping (context canceled), so the cycle stores nothing"},
			true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var note strings.Builder
			err := b.gateEnded(tc.ctx, &note, nil, tc.err)
			require.Error(t, err)
			for _, s := range tc.said {
				assert.Contains(t, err.Error(), s)
			}
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err, "the gate's own error is the cycle's")
			}
			assert.Equal(t, tc.stopping, errors.Is(err, context.Canceled), "a stopped agent's: %v", err)
			assert.Empty(t, note.String(), "no reservation to release")
		})
	}
}

// TestAgentBudget_AnEndedGateReleasesItsReservation: a gate that let the
// cycle through as its bound, or the signal, ended its store reserved what
// it let through, which the refused cycle doesn't store: the reservation
// goes, so no other gate counts it.
func TestAgentBudget_AnEndedGateReleasesItsReservation(t *testing.T) {
	for _, stopping := range []bool{false, true} {
		t.Run(map[bool]string{false: "the bound", true: "the signal"}[stopping], func(t *testing.T) {
			b, _ := gatedBudget(t)
			store, load := sharedCeiling(t)
			hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD",
				"us-east-1", load)
			require.NoError(t, err)
			require.NotNil(t, hold)
			nameBudgetHold(io.Discard, hold, "upload-2987")
			require.Equal(t, []string{"upload-2987"}, heldUploads(t, store), "the gate reserved it")
			ctx, sigterm := context.WithCancel(context.Background())
			if stopping {
				sigterm()
			}
			defer sigterm()
			var note strings.Builder
			require.Error(t, b.gateEnded(ctx, &note, hold, nil))
			assert.Empty(t, heldUploads(t, store), "the refused cycle's reservation goes")
			assert.Empty(t, note.String(), "it stored nothing, so nothing says its reservation stays")
		})
	}
}
