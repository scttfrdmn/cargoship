package cmd

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// shortBound sets costRecordBound to d for t.
func shortBound(t *testing.T, d time.Duration) {
	t.Helper()
	prev := costRecordBound
	costRecordBound = d
	t.Cleanup(func() { costRecordBound = prev })
}

// testBudgetKey is the key of a value the agent's context has.
type testBudgetKey struct{}

// expiredBudget returns an agentBudget of a manager whose record's bound
// ended its context, as a store that never answered the record leaves it,
// and the manager.
func expiredBudget(t *testing.T, parent context.Context) (*agentBudget, *cost.Manager) {
	t.Helper()
	b := newAgentBudget(parent)
	t.Cleanup(b.stop)
	first := &cost.Manager{}
	b.mgr = first
	b.cancel() // as the bound does
	return b, first
}

// TestAgentBudget_ARecordsBoundEndsTheManagersStore pins #2956: a cycle's
// record bounds the context the agent's manager was loaded under by
// costRecordBound from when it starts, signal or none, so a store that
// never answers can't hold the agent. The manager can't reach its store
// once the bound ended that context, so the next cycle loads another, under
// a context of its own with the command's values, and not its
// cancellation, nor the signal's once loaded: a record after a signal is
// still made.
func TestAgentBudget_ARecordsBoundEndsTheManagersStore(t *testing.T) {
	shortBound(t, 50*time.Millisecond)
	parent, stopParent := context.WithCancel(context.WithValue(context.Background(), testBudgetKey{}, "agent"))
	defer stopParent()
	b := newAgentBudget(parent)
	defer b.stop()
	first, second := &cost.Manager{}, &cost.Manager{}
	b.mgr = first
	stopParent()
	require.NoError(t, b.ctx.Err(), "the command's cancellation doesn't end the store's context")

	end := b.record()
	select {
	case <-b.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("costRecordBound didn't end the store's context")
	}
	assert.True(t, end(), "the record says the bound ended it")
	require.ErrorContains(t, b.expired(), "the budget store didn't answer an earlier cost record of this cycle within 50ms")

	var loadedUnder context.Context
	b.load = func(ctx context.Context) (*cost.Manager, error) {
		loadedUnder = ctx
		return second, nil
	}
	signal, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	got, err := b.manager(signal)
	require.NoError(t, err)
	assert.Same(t, second, got, "the next cycle loads another manager")
	assert.Equal(t, "agent", loadedUnder.Value(testBudgetKey{}), "under a context with the command's values")
	sigterm()
	time.Sleep(2 * costRecordBound)
	assert.NoError(t, b.ctx.Err(), "neither the signal nor the load's bound ends the context once it has loaded")
	assert.NoError(t, b.expired())
	got, err = b.manager(context.Background())
	require.NoError(t, err)
	assert.Same(t, second, got, "and it is kept")
}

// TestAgentBudget_ARecordWithinItsBoundKeepsTheManager: a record that
// returns within costRecordBound stops the bound, and the manager stays the
// agent's, with what it holds in memory, its log's alert cooldowns among
// them: it isn't loaded again.
func TestAgentBudget_ARecordWithinItsBoundKeepsTheManager(t *testing.T) {
	shortBound(t, 50*time.Millisecond)
	b := newAgentBudget(context.Background())
	defer b.stop()
	first := &cost.Manager{}
	b.mgr = first
	b.load = func(context.Context) (*cost.Manager, error) {
		t.Error("a manager whose store's context is live was loaded again")
		return nil, errors.New("cargoship-test: not loaded")
	}
	end := b.record()
	assert.False(t, end(), "the record returned within its bound")
	time.Sleep(3 * costRecordBound)
	require.NoError(t, b.ctx.Err(), "the bound stopped as the record returned")
	got, err := b.manager(context.Background())
	require.NoError(t, err)
	assert.Same(t, first, got)
}

// TestAgentBudget_TheLoadAgainIsBounded: the store that didn't answer a
// record may not answer the load either, so the load is bounded by
// costRecordBound, and by the agent's signal, which ends it at once, as the
// cycle has stored nothing yet. A load that fails is the error, and the next
// cycle loads again; one after the signal isn't tried.
func TestAgentBudget_TheLoadAgainIsBounded(t *testing.T) {
	hung := func(loads *int) func(ctx context.Context) (*cost.Manager, error) {
		return func(ctx context.Context) (*cost.Manager, error) {
			*loads++
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	t.Run("by costRecordBound", func(t *testing.T) {
		shortBound(t, 100*time.Millisecond)
		b, _ := expiredBudget(t, context.Background())
		var loads int
		b.load = hung(&loads)
		start := time.Now()
		_, err := b.manager(context.Background())
		assert.Less(t, time.Since(start), 5*time.Second)
		require.ErrorContains(t, err, "the budget store didn't answer a cost record within 100ms, and could not be loaded again")
		assert.Error(t, b.expired(), "the next cycle loads again")
		_, err = b.manager(context.Background())
		require.Error(t, err)
		assert.Equal(t, 2, loads)
	})
	t.Run("by the signal", func(t *testing.T) {
		shortBound(t, time.Minute)
		b, _ := expiredBudget(t, context.Background())
		var loads int
		b.load = hung(&loads)
		signal, sigterm := context.WithCancel(context.Background())
		defer sigterm()
		time.AfterFunc(50*time.Millisecond, sigterm)
		start := time.Now()
		_, err := b.manager(signal)
		assert.Less(t, time.Since(start), 5*time.Second, "the signal didn't end the load")
		require.ErrorContains(t, err, "could not be loaded again")
		assert.ErrorIs(t, err, context.Canceled, "a --once run the signal stopped exits 130 or 143")
		_, err = b.manager(signal)
		require.ErrorContains(t, err, "wasn't loaded again, as the agent is stopping")
		assert.ErrorIs(t, err, context.Canceled, "a --once run the signal stopped exits 130 or 143")
		assert.Equal(t, 1, loads, "no load after the signal")
	})
}

// TestAgentBudget_CycleManager: a manager that can't be loaded again fails
// the cycle, as a gate that can't read the store again does, unless the
// agent runs with --ignore-budget, which skips the check, not the record
// (#2171): the cycle runs with none, which the log says, with the command
// that records the cycle.
func TestAgentBudget_CycleManager(t *testing.T) {
	shortBound(t, time.Second)
	p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w"}
	failed := func(context.Context) (*cost.Manager, error) { return nil, errors.New("cargoship-test: unreadable") }
	t.Run("gated", func(t *testing.T) {
		b, _ := expiredBudget(t, context.Background())
		b.load = failed
		mgr, err := b.cycleManager(context.Background(), p, slog.New(slog.DiscardHandler))
		assert.Nil(t, mgr)
		require.ErrorContains(t, err, "refusing: budgets can't be enforced because the budget store didn't answer a cost "+
			"record within 1s, and could not be loaded again: cargoship-test: unreadable (repair the store, or pass "+
			"--ignore-budget to skip the budget check)")
	})
	t.Run("--ignore-budget", func(t *testing.T) {
		b, _ := expiredBudget(t, context.Background())
		b.load = failed
		var log bytes.Buffer
		ignored := p
		ignored.ignoreBudget = true
		mgr, err := b.cycleManager(context.Background(), ignored, slog.New(slog.NewTextHandler(&log, nil)))
		require.NoError(t, err)
		assert.Nil(t, mgr)
		assert.Contains(t, log.String(), "cost tracking skipped")
		assert.Contains(t, log.String(), "could not be loaded again: cargoship-test: unreadable, so this cycle's cost "+
			"isn't recorded; `cargoship budget reconcile w --location s3://b/writers/w --adopt --apply` records it")
	})
}

// TestAgentBudget_None: a cycle run with no agent's, as a test's, and an
// agent with no manager, bound nothing.
func TestAgentBudget_None(t *testing.T) {
	var none *agentBudget
	assert.False(t, none.record()())
	assert.NoError(t, none.expired())
	mgr, err := none.manager(context.Background())
	assert.NoError(t, err)
	assert.Nil(t, mgr)

	shortBound(t, 10*time.Millisecond)
	b := newAgentBudget(context.Background())
	defer b.stop()
	b.record()
	time.Sleep(5 * costRecordBound)
	assert.NoError(t, b.ctx.Err(), "no manager, so nothing to bound")
}
