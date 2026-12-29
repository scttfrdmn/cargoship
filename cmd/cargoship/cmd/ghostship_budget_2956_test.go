package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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

	var loadedUnder context.Context
	var loadedIgnoring bool
	b.load = func(ctx context.Context, warn io.Writer, ignoreBudget bool) (*cost.Manager, error) {
		loadedUnder, loadedIgnoring = ctx, ignoreBudget
		_, _ = io.WriteString(warn, "⚠️  cargoship-test: what a start says\n")
		return second, nil
	}
	signal, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	var said bytes.Buffer
	got, err := b.manager(signal, &said, true)
	require.NoError(t, err)
	assert.Same(t, second, got, "the next cycle loads another manager")
	assert.Equal(t, "agent", loadedUnder.Value(testBudgetKey{}), "under a context with the command's values")
	assert.True(t, loadedIgnoring, "as the agent loads it, under its --ignore-budget")
	assert.Equal(t, "⚠️  cargoship-test: what a start says\n", said.String(), "saying what a start says")
	sigterm()
	time.Sleep(2 * costRecordBound)
	assert.NoError(t, b.ctx.Err(), "neither the signal nor the load's bound ends the context once it has loaded")
	got, err = b.manager(context.Background(), io.Discard, true)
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
	b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) {
		t.Error("a manager whose store's context is live was loaded again")
		return nil, errors.New("cargoship-test: not loaded")
	}
	end := b.record()
	assert.False(t, end(), "the record returned within its bound")
	time.Sleep(3 * costRecordBound)
	require.NoError(t, b.ctx.Err(), "the bound stopped as the record returned")
	got, err := b.manager(context.Background(), io.Discard, false)
	require.NoError(t, err)
	assert.Same(t, first, got)
}

// TestAgentBudget_TheLoadAgainIsBounded: the store that didn't answer a
// record may not answer the load either, so the load is bounded by
// costRecordBound, and by the agent's signal, which ends it at once, as the
// cycle has stored nothing yet. A load that fails is the error, and the next
// cycle loads again; one after the signal isn't tried.
func TestAgentBudget_TheLoadAgainIsBounded(t *testing.T) {
	hung := func(loads *int) func(context.Context, io.Writer, bool) (*cost.Manager, error) {
		return func(ctx context.Context, warn io.Writer, _ bool) (*cost.Manager, error) {
			*loads++
			<-ctx.Done()
			_, _ = io.WriteString(warn, "⚠️  cargoship-test: a refusal of a load the bound ended\n")
			return nil, ctx.Err()
		}
	}
	t.Run("by costRecordBound", func(t *testing.T) {
		shortBound(t, 100*time.Millisecond)
		b, _ := expiredBudget(t, context.Background())
		var loads int
		b.load = hung(&loads)
		start := time.Now()
		var said bytes.Buffer
		_, err := b.manager(context.Background(), &said, false)
		assert.Less(t, time.Since(start), 5*time.Second)
		require.EqualError(t, err, "the budget store didn't answer within 100ms as it was loaded again, after a cost "+
			"record that didn't finish within that bound either", "it names what didn't answer")
		assert.Empty(t, said.String(), "not what the load said of the bound's end")
		_, err = b.manager(context.Background(), io.Discard, false)
		require.Error(t, err, "the next cycle loads again")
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
		_, err := b.manager(signal, io.Discard, false)
		assert.Less(t, time.Since(start), 5*time.Second, "the signal didn't end the load")
		require.ErrorContains(t, err, "wasn't loaded again, as the agent is stopping")
		assert.ErrorIs(t, err, context.Canceled, "a --once run the signal stopped exits 130 or 143")
		_, err = b.manager(signal, io.Discard, false)
		require.ErrorContains(t, err, "wasn't loaded again, as the agent is stopping")
		assert.ErrorIs(t, err, context.Canceled, "a --once run the signal stopped exits 130 or 143")
		assert.Equal(t, 1, loads, "no load after the signal")
	})
}

// TestAgentBudget_CycleManager: a manager that can't be loaded again fails
// the cycle, as the agent refuses to start, unless the agent runs with
// --ignore-budget, which skips the check, not the record (#2171): the cycle
// runs with none, which the log says, with the command that records the
// cycle.
func TestAgentBudget_CycleManager(t *testing.T) {
	shortBound(t, time.Second)
	p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w"}
	failed := func(context.Context, io.Writer, bool) (*cost.Manager, error) {
		return nil, errors.New("cargoship-test: unreadable")
	}
	t.Run("gated", func(t *testing.T) {
		b, _ := expiredBudget(t, context.Background())
		b.load = failed
		mgr, err := b.cycleManager(context.Background(), p, slog.New(slog.DiscardHandler))
		assert.Nil(t, mgr)
		require.EqualError(t, err, "loading the budget store again, after a cost record that didn't finish within 1s: "+
			"cargoship-test: unreadable")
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
		assert.Contains(t, log.String(), "loading the budget store again, after a cost record that didn't finish within "+
			"1s: cargoship-test: unreadable, so this cycle's cost isn't recorded, and the next cycle loads the budget "+
			"store again; `cargoship budget reconcile w --location s3://b/writers/w --adopt --apply` records it")
	})
}

// TestAgentBudget_None: a cycle run with no agent's, as a test's, and an
// agent with no manager, bound nothing.
func TestAgentBudget_None(t *testing.T) {
	var none *agentBudget
	assert.False(t, none.record()())
	kept := &cost.Manager{}
	mgr, err := none.reload(context.Background(), syncRunParams{costMgr: kept}, io.Discard)
	assert.NoError(t, err)
	assert.Same(t, kept, mgr, "its caller's")

	shortBound(t, 10*time.Millisecond)
	b := newAgentBudget(context.Background())
	defer b.stop()
	b.record()
	time.Sleep(5 * costRecordBound)
	assert.NoError(t, b.ctx.Err(), "no manager, so nothing to bound")
}

// TestAgentBudget_AReloadLoadsAsTheAgentStarts pins the #2986 review, round
// 2, 2. A cycle loaded the manager again, once a record's bound ended the
// context it was loaded under, by loadCostManager, not as the agent loads
// it as it starts (agentBudget.start). With no budget store, and a manager that can't be
// built, the agent starts, its check skipped with a warning; the reload
// refused every gated cycle, and warned under --ignore-budget where a
// start says nothing. A reload loads as a start does, so the agent does as
// a restarted one would.
func TestAgentBudget_AReloadLoadsAsTheAgentStarts(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		t.Run(map[bool]string{false: "gated", true: "--ignore-budget"}[ignore], func(t *testing.T) {
			t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json")) // none
			unbuildableAWSConfig(t)                                                        // nor a manager
			ctx := context.Background()

			var started bytes.Buffer
			start := newAgentBudget(ctx)
			defer start.stop()
			require.NoError(t, start.start(&started, ignore), "the agent starts: %s", started.String())
			require.Nil(t, start.mgr)

			b, _ := expiredBudget(t, ctx)
			var log bytes.Buffer
			p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w", ignoreBudget: ignore}
			mgr, err := b.cycleManager(ctx, p, slog.New(slog.NewTextHandler(&log, nil)))
			require.NoError(t, err, "a reload refuses no cycle a restarted agent would run: %s", log.String())
			assert.Nil(t, mgr, "no manager, as the start has none")
			if ignore {
				assert.NotContains(t, log.String(), "could not be loaded", "a start says nothing with no store")
				return
			}
			assert.Contains(t, started.String(), "budget check skipped: there is no budget store")
			assert.Contains(t, log.String(), "budget check skipped: there is no budget store", "said as a start says it")
		})
	}
}

// unbuildableAWSConfig makes t's AWS config one no client can be built
// with, so no load of the budget store reaches S3: its profile isn't in it.
func unbuildableAWSConfig(t *testing.T) {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "aws-config")
	require.NoError(t, os.WriteFile(cfg, []byte("[profile cargoship-test-other]\nregion = us-west-2\n"), 0o600))
	t.Setenv("AWS_CONFIG_FILE", cfg)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", cfg)
	t.Setenv("AWS_PROFILE", "cargoship-test-2956-missing")
}

// TestAgentBudget_AReloadThatReturnsNoManagerIsntKept pins the #2986
// review, round 3. A load again that returned no manager, as of no budget
// store, or, under --ignore-budget, of one that couldn't be loaded, was
// kept under a live context, so no later cycle loaded again, nor recorded,
// nor said so. It isn't kept: its cycle runs unrecorded, which the log
// says, with the command that records it, and the next cycle loads again.
func TestAgentBudget_AReloadThatReturnsNoManagerIsntKept(t *testing.T) {
	shortBound(t, time.Second)
	for _, ignore := range []bool{false, true} {
		t.Run(map[bool]string{false: "gated", true: "--ignore-budget"}[ignore], func(t *testing.T) {
			ctx := context.Background()
			b, _ := expiredBudget(t, ctx)
			later := &cost.Manager{}
			var loads int
			b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) {
				if loads++; loads == 1 {
					return nil, nil
				}
				return later, nil
			}
			p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w", ignoreBudget: ignore}
			var log bytes.Buffer
			mgr, err := b.cycleManager(ctx, p, slog.New(slog.NewTextHandler(&log, nil)))
			require.NoError(t, err)
			assert.Nil(t, mgr)
			assert.Contains(t, log.String(), "so this cycle's cost isn't recorded, and the next cycle loads the budget "+
				"store again; `cargoship budget reconcile w --location s3://b/writers/w --adopt --apply` records it",
				"the cycle it doesn't record says so, with the command that records it")
			for range 2 {
				mgr, err = b.cycleManager(ctx, p, slog.New(slog.DiscardHandler))
				require.NoError(t, err)
				assert.Same(t, later, mgr, "the next cycle loads again, and a manager it loads is kept")
			}
			assert.Equal(t, 2, loads)
		})
	}
}

// TestAgentBudget_UnderIgnoreBudgetAStoreThatCantLoadIsLoadedEachCycle pins
// the #2986 review, round 3, through the agent's own loads. Under
// --ignore-budget a budget store that exists and can't be loaded refuses
// nothing. As the agent starts, it runs with no manager, and records no
// cycle's cost, which it says, as v0.55.0 did. After a record's bound, each
// cycle loads again, and one that can't runs unrecorded, which its log says,
// with why and the command that records it.
func TestAgentBudget_UnderIgnoreBudgetAStoreThatCantLoadIsLoadedEachCycle(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://cargoship-test-2956-bucket/budgets") // an s3:// store exists
	unbuildableAWSConfig(t)
	ctx := context.Background()

	start := newAgentBudget(ctx)
	defer start.stop()
	var started bytes.Buffer
	require.NoError(t, start.start(&started, true), "--ignore-budget refuses no store")
	assert.Nil(t, start.mgr)
	assert.Contains(t, started.String(), "cost tracking skipped: the budget store could not be loaded, so no "+
		"cycle's cost is recorded: failed to load AWS config", "as v0.55.0 said")

	b, _ := expiredBudget(t, ctx)
	var loads int
	load := b.load
	b.load = func(ctx context.Context, warn io.Writer, ignore bool) (*cost.Manager, error) {
		loads++
		return load(ctx, warn, ignore)
	}
	p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w", ignoreBudget: true}
	for i := 1; i <= 2; i++ {
		var log bytes.Buffer
		mgr, err := b.cycleManager(ctx, p, slog.New(slog.NewTextHandler(&log, nil)))
		require.NoError(t, err, "cycle %d", i)
		assert.Nil(t, mgr, "cycle %d", i)
		assert.Equal(t, i, loads, "cycle %d loads again", i)
		assert.Contains(t, log.String(), "cost tracking skipped: loading the budget store again, after a cost record "+
			"that didn't finish within 2m0s: failed to load AWS config", "cycle %d says why", i)
		assert.Contains(t, log.String(), "so this cycle's cost isn't recorded, and the next cycle loads the budget "+
			"store again; `cargoship budget reconcile w --location s3://b/writers/w --adopt --apply` records it",
			"cycle %d names the command that records it", i)
	}
}
