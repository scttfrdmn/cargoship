package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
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

// slowLoad is longer than the 100 ms bounds a test shortens costRecordBound
// and cycleGateBound to for a stall, as a load of a local store took on a
// loaded race-detector runner in CI (#3196). A test that expects a load to
// succeed once its stall is over makes that load this slow, so the bound
// it restores for that phase is pinned to outlast such a load.
const slowLoad = 150 * time.Millisecond

// loadedAgain is what a cycle's error, or its log line, says of when a load
// again that failed is tried next under --ignore-budget (reloadError).
const loadedAgain = "; it is loaded again at the agent's first cycle that starts at or after "

// nextCycle is what a gated agent's cycle's error says of when a load again
// that failed is tried next, after n in a row (reloadError).
func nextCycle(n int) string {
	return fmt.Sprintf("; the agent's next cycle loads the budget store again (%d failed in a row)", n)
}

// unrecorded is the end of the log line of a cycle that runs unrecorded, of
// writer w, after n loads again failed in a row (agentBudget.reload).
func unrecorded(n int) string {
	return fmt.Sprintf("(%d failed in a row; the wait doubles at each, from 1m0s to 1h0m0s), so this cycle's cost "+
		"isn't recorded; %s", n, cost.AdoptText("w", "s3://b/writers/w", "", "")) // #3013: its dry run first
}

// testClock is the clocks a test moves, for an agentBudget's
// (agentBudget.now): t on the wall clock, and mono on the monotonic one.
type testClock struct {
	t    time.Time
	mono time.Duration
}

// now is the clocks' reading.
func (c *testClock) now() clockReading { return clockReading{wall: c.t, mono: c.mono} }

// cycle moves both clocks on by d, and begins b's next cycle then.
func (c *testClock) cycle(b *agentBudget, d time.Duration) {
	c.moveTo(c.t.Add(d))
	b.beginCycle()
}

// moveTo moves both clocks on, to at on the wall clock.
func (c *testClock) moveTo(at time.Time) {
	c.mono += at.Sub(c.t)
	c.t = at
}

// step moves the wall clock alone by d: as NTP steps it, or as a host's
// sleep, which stops the monotonic clock, moves it on.
func (c *testClock) step(d time.Duration) { c.t = c.t.Add(d) }

// useTestClock gives b a testClock, at a whole second.
func useTestClock(b *agentBudget) *testClock {
	c := &testClock{t: time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)}
	b.now = c.now
	return c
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
		clock := useTestClock(b)
		b.beginCycle()
		_, err := b.manager(context.Background(), &said, false)
		assert.Less(t, time.Since(start), 5*time.Second)
		require.ErrorContains(t, err, "the budget store didn't answer within 100ms as it was loaded again, after a "+
			"cost record that didn't finish within that bound either"+nextCycle(1), "it names what didn't answer")
		assert.Empty(t, said.String(), "not what the load said of the bound's end")
		clock.cycle(b, time.Second) // gated: no wait (#2986 review, round 6, 2)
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
		b.beginCycle()
		mgr, err := b.cycleManager(context.Background(), p, slog.New(slog.DiscardHandler))
		assert.Nil(t, mgr)
		require.ErrorContains(t, err, "loading the budget store again, after a cost record that didn't finish within "+
			"1s: cargoship-test: unreadable"+nextCycle(1))
	})
	t.Run("--ignore-budget", func(t *testing.T) {
		b, _ := expiredBudget(t, context.Background())
		b.load = failed
		var log bytes.Buffer
		ignored := p
		ignored.ignoreBudget = true
		b.beginCycle()
		mgr, err := b.cycleManager(context.Background(), ignored, slog.New(slog.NewTextHandler(&log, nil)))
		require.NoError(t, err)
		assert.Nil(t, mgr)
		assert.Contains(t, log.String(), "cost tracking skipped: loading the budget store again, after a cost record "+
			"that didn't finish within 1s: cargoship-test: unreadable"+loadedAgain)
		assert.Contains(t, log.String(), unrecorded(1))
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
			b.beginCycle()
			mgr, err := b.cycleManager(ctx, p, slog.New(slog.NewTextHandler(&log, nil)))
			require.NoError(t, err)
			assert.Nil(t, mgr)
			assert.Contains(t, log.String(), "cost tracking skipped: no cost manager was loaded again, after a cost "+
				"record that didn't finish within 1s, so this cycle's cost isn't recorded, and the next cycle loads "+
				"the budget store again; "+cost.AdoptText("w", "s3://b/writers/w", "", ""),
				"the cycle it doesn't record says so, with the commands that record it, its dry run first (#3013)")
			for range 2 {
				b.beginCycle() // at once: no store isn't a failure, so it sets no wait (#2986 review, round 5, 1)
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
	clock := useTestClock(b)
	for i := 1; i <= 2; i++ {
		var log bytes.Buffer
		clock.cycle(b, reloadBackoffCap) // past the wait: each cycle loads again
		mgr, err := b.cycleManager(ctx, p, slog.New(slog.NewTextHandler(&log, nil)))
		require.NoError(t, err, "cycle %d", i)
		assert.Nil(t, mgr, "cycle %d", i)
		assert.Equal(t, i, loads, "cycle %d loads again", i)
		assert.Contains(t, log.String(), "cost tracking skipped: loading the budget store again, after a cost record "+
			"that didn't finish within 2m0s: failed to load AWS config", "cycle %d says why", i)
		assert.Contains(t, log.String(), unrecorded(i), "cycle %d names the command that records it", i)
	}
}

// TestAgentBudget_UnderIgnoreBudgetAStopDuringAReloadIsTheCyclesError pins
// the #2986 review, round 4, 1. Under --ignore-budget, a load again the
// agent's signal ended was a warning, and the cycle ran with no manager,
// under the context the signal ended, so a --once run exited as whatever
// that cycle happened to return. It is the cycle's error, as without the
// flag: the cycle doesn't start, and the error wraps context.Canceled, so
// a --once run exits 130 or 143 (stoppedBySignal). One made as an earlier
// load's backoff ends is too.
func TestAgentBudget_UnderIgnoreBudgetAStopDuringAReloadIsTheCyclesError(t *testing.T) {
	shortBound(t, time.Minute)
	b, _ := expiredBudget(t, context.Background())
	b.load = func(ctx context.Context, _ io.Writer, _ bool) (*cost.Manager, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w", ignoreBudget: true}
	signal, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	time.AfterFunc(50*time.Millisecond, sigterm)
	var log bytes.Buffer
	mgr, err := b.cycleManager(signal, p, slog.New(slog.NewTextHandler(&log, nil)))
	assert.Nil(t, mgr)
	require.ErrorContains(t, err, "wasn't loaded again, as the agent is stopping", "the cycle doesn't start")
	assert.ErrorIs(t, err, context.Canceled, "a --once run the signal stopped exits 130 or 143")
	assert.NotContains(t, log.String(), "cost tracking skipped", "not a cycle that runs unrecorded")
}

// reportedRetry is the time said, a cycle's error or log line, gives for
// the next load again (reloadError).
func reportedRetry(t *testing.T, said string) time.Time {
	t.Helper()
	at := regexp.MustCompile(`at or after (\S+) \(`).FindStringSubmatch(said)
	require.Len(t, at, 2, said)
	when, err := time.Parse(time.RFC3339, at[1])
	require.NoError(t, err, said)
	return when
}

// TestAgentBudget_AFailedReloadIsTriedOncePerCycleAndBackedOff pins the
// #2986 review, rounds 4 to 6, under --ignore-budget. Each source of each
// of the agent's cycles loaded the budget store again while it failed: one
// that didn't answer delayed each cycle by its bound for each source, and
// one that failed at once was read by each, at each cycle. A load that
// fails covers the rest of its cycle's sources, and the next is made at the
// first cycle that starts at or after the time it gives: the failed one's
// cycle start, plus a minute after the first failure in a row, doubled at
// each after it, to an hour. The wait is wall time (round 5, 2 and 3):
// counted in cycles, it ran on past the hour when cycles ran longer than
// the interval, and the time it gave passed with no load. Each source that
// runs meanwhile runs unrecorded, and says why, when, and the command that
// records it. A store that doesn't answer waits as one that fails at once
// does. A gated agent doesn't wait (round 6, 2:
// TestAgentBudget_AGatedAgentLoadsAgainEachCycle).
func TestAgentBudget_AFailedReloadIsTriedOncePerCycleAndBackedOff(t *testing.T) {
	const bound = 100 * time.Millisecond
	const sources = 3
	// When the cycles start, from the first: 25 minutes apart, longer than
	// the first waits and shorter than the last, then, as the agent adopts
	// another scan_interval, 7 minutes apart.
	var starts []time.Duration
	for c := range 12 {
		starts = append(starts, time.Duration(c)*25*time.Minute)
	}
	for c := 1; c <= 20; c++ {
		starts = append(starts, starts[11]+time.Duration(c)*7*time.Minute)
	}
	for _, tc := range []struct {
		name string
		load func(ctx context.Context, _ io.Writer, _ bool) (*cost.Manager, error)
	}{
		{"a store that doesn't answer", func(ctx context.Context, _ io.Writer, _ bool) (*cost.Manager, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		{"a store that fails at once", func(context.Context, io.Writer, bool) (*cost.Manager, error) {
			return nil, errors.New("cargoship-test: refused")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortBound(t, bound)
			b, _ := expiredBudget(t, context.Background())
			clock := useTestClock(b)
			first := clock.t
			var loads int
			b.load = func(ctx context.Context, warn io.Writer, ignore bool) (*cost.Manager, error) {
				loads++
				return tc.load(ctx, warn, ignore)
			}
			p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w", ignoreBudget: true}
			began := time.Now()
			var (
				failed  int
				retry   time.Time // as the last failed load gave it: zero, at first
				lastAt  time.Time // when the last load was made
				nLoaded int
			)
			for c, at := range starts {
				clock.moveTo(first.Add(at))
				b.beginCycle()
				due := !clock.t.Before(retry)
				before := loads
				if due {
					failed++
					wait := reloadBackoffBase << (failed - 1)
					if failed > 7 || wait > reloadBackoffCap {
						wait = reloadBackoffCap
					}
					if !lastAt.IsZero() {
						assert.LessOrEqual(t, clock.t.Sub(lastAt), reloadBackoffCap+25*time.Minute,
							"cycle %d: never later than the cap and a cycle", c)
					}
					lastAt, retry = clock.t, clock.t.Add(wait)
					nLoaded++
				}
				for s := 1; s <= sources; s++ {
					var log bytes.Buffer
					mgr, err := b.cycleManager(context.Background(), p, slog.New(slog.NewTextHandler(&log, nil)))
					require.Nil(t, mgr)
					require.NoError(t, err, "cycle %d, source %d runs", c, s)
					said := log.String()
					assert.Contains(t, said, fmt.Sprintf("(%d failed in a row;", failed), "cycle %d, source %d", c, s)
					assert.Equal(t, retry, reportedRetry(t, said), "cycle %d, source %d gives the time of the next load",
						c, s)
					assert.Contains(t, said, unrecorded(failed), "cycle %d, source %d", c, s)
				}
				want := 0
				if due {
					want = 1
				}
				assert.Equal(t, want, loads-before, "cycle %d, at +%v: the first cycle at or after the time given loads, "+
					"once", c, at)
			}
			assert.Greater(t, len(starts), nLoaded, "some cycles waited")
			// A store that didn't answer delays the cycles by its bound once in
			// each load. Once for each source would take at least sources times
			// that, as a bound never ends early, so that is the limit: it fails
			// that whatever the runner's speed, and gives the right behaviour
			// sources times its waits. A limit of five bounds over the waits
			// left too little for a busy runner (#3196).
			took := time.Since(began)
			t.Logf("the %d loads took %v, with a %v bound", nLoaded, took, bound)
			assert.Less(t, took, time.Duration(nLoaded*sources)*bound,
				"a store that didn't answer delayed the cycles by its bound once in each load, not once for each source")
		})
	}
}

// TestAgentBudget_AGatedAgentLoadsAgainEachCycle pins the #2986 review,
// round 6, 2. A gated agent waited to load its budget store again after a
// load that failed, as one under --ignore-budget does, so each source of
// each cycle was refused, with no load, for as long as an hour after the
// store recovered, where a restarted agent runs at once. A gated cycle is
// refused while the store is down, so the wait saved nothing: each cycle
// loads again, once for its sources. One that fails refuses each of them,
// with why, and the first cycle after the store recovers loads it, and
// runs gated. A store that doesn't answer delays each cycle by its bound
// once, not once for each source.
func TestAgentBudget_AGatedAgentLoadsAgainEachCycle(t *testing.T) {
	const bound = 100 * time.Millisecond
	const sources, failing = 3, 5 // under the round-5 code, the store recovers inside a wait
	for _, tc := range []struct {
		name, why string
		fail      func(ctx context.Context) (*cost.Manager, error)
	}{
		{"a store that fails at once", "loading the budget store again, after a cost record that didn't finish " +
			"within 100ms: cargoship-test: refused", func(context.Context) (*cost.Manager, error) {
			return nil, errors.New("cargoship-test: refused")
		}},
		{"a store that doesn't answer", "the budget store didn't answer within 100ms as it was loaded again",
			func(ctx context.Context) (*cost.Manager, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := costRecordBound // an agent's own, for once the store recovers
			shortBound(t, bound)
			b, _ := expiredBudget(t, context.Background())
			clock := useTestClock(b)
			later := &cost.Manager{}
			down := true
			var loads int
			b.load = func(ctx context.Context, _ io.Writer, _ bool) (*cost.Manager, error) {
				loads++
				if down {
					return tc.fail(ctx)
				}
				time.Sleep(slowLoad) // as a loaded runner's load once the store recovers (#3196)
				return later, nil
			}
			p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w"}
			began := time.Now()
			for c := 1; c <= failing; c++ {
				clock.cycle(b, 30*time.Second) // shorter than any wait under --ignore-budget
				before := loads
				for s := 1; s <= sources; s++ {
					mgr, err := b.cycleManager(context.Background(), p, slog.New(slog.DiscardHandler))
					assert.Nil(t, mgr)
					require.Error(t, err, "cycle %d, source %d is refused", c, s)
					assert.ErrorContains(t, err, tc.why, "cycle %d, source %d says why", c, s)
					assert.ErrorContains(t, err, nextCycle(c), "cycle %d, source %d", c, s)
				}
				assert.Equal(t, 1, loads-before, "cycle %d loads again, once for its %d sources", c, sources)
			}
			// A store that didn't answer delays each cycle by its bound once.
			// Once for each source would take at least sources times that, as
			// a bound never ends early, so that is the limit: it fails that
			// whatever the runner's speed, and gives the right behaviour sources
			// times its waits. 800 ms for five 100 ms waits failed on a busy
			// macOS runner at 861 ms (#3196).
			took := time.Since(began)
			t.Logf("the %d failing cycles took %v, with a %v bound", failing, took, bound)
			assert.Less(t, took, time.Duration(failing*sources)*bound,
				"a store that didn't answer delayed each cycle by its bound once, not once for each source")

			// The store recovers and answers as a healthy one does, so its load
			// gets an agent's bound back: under the 100 ms one, a loaded race
			// runner's load can take longer and be given up on (#3196).
			shortBound(t, record)
			down = false
			clock.cycle(b, 30*time.Second)
			for s := 1; s <= sources; s++ {
				mgr, err := b.cycleManager(context.Background(), p, slog.New(slog.DiscardHandler))
				require.NoError(t, err, "the first cycle after the store recovers runs: source %d", s)
				assert.Same(t, later, mgr, "gated: source %d", s)
			}
			assert.Equal(t, failing+1, loads, "it loads the store once, and keeps its manager")
		})
	}
}

// TestAgentBudget_TheWaitEndsOnEitherClock pins the #2986 review, rounds 6
// and 7, under --ignore-budget. The wait for a load again ends at the time
// the error names on either the wall clock or the monotonic one, whichever
// comes first. Round 5 compared wall clocks alone, so a clock that stepped
// back, as NTP steps a box that booted a day fast, held each cycle,
// unrecorded, for that day. Round 6 compared monotonic readings alone, so
// a host that slept, which stops the monotonic clock, or a wall clock that
// stepped forward, let the time named pass with no load. A cycle that
// starts before the failed load's on the wall clock ends the wait.
func TestAgentBudget_TheWaitEndsOnEitherClock(t *testing.T) {
	shortBound(t, time.Second)
	p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w", ignoreBudget: true}
	cycle := func(t *testing.T, b *agentBudget) string {
		t.Helper()
		var log bytes.Buffer
		mgr, err := b.cycleManager(context.Background(), p, slog.New(slog.NewTextHandler(&log, nil)))
		require.NoError(t, err)
		assert.Nil(t, mgr)
		return log.String()
	}
	failing := func(t *testing.T) (*agentBudget, *testClock, *int) {
		t.Helper()
		b, _ := expiredBudget(t, context.Background())
		clock := useTestClock(b)
		loads := new(int)
		b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) {
			*loads++
			return nil, errors.New("cargoship-test: refused")
		}
		clock.cycle(b, 0)
		said := cycle(t, b) // fails: the next a minute on
		require.Equal(t, 1, *loads)
		require.Equal(t, clock.t.Add(reloadBackoffBase), reportedRetry(t, said))
		return b, clock, loads
	}
	t.Run("the wall clock steps back a day", func(t *testing.T) {
		b, clock, loads := failing(t)
		clock.step(-24 * time.Hour) // NTP steps the clock back a day
		clock.cycle(b, 30*time.Second)
		said := cycle(t, b)
		assert.Equal(t, 2, *loads, "the first cycle after the step loads again, not one a day on")
		assert.Contains(t, said, "(2 failed in a row;", said)
		assert.Equal(t, clock.t.Add(2*reloadBackoffBase), reportedRetry(t, said), "the wait from the cycle that loaded")
		clock.cycle(b, reloadBackoffBase)
		cycle(t, b)
		assert.Equal(t, 2, *loads, "which it waits")
		clock.cycle(b, reloadBackoffBase)
		cycle(t, b)
		assert.Equal(t, 3, *loads, "and ends")
	})
	t.Run("the wall clock steps back less than the wait", func(t *testing.T) {
		b, clock, loads := failing(t)
		clock.cycle(b, 40*time.Second)
		clock.step(-30 * time.Second)
		cycle(t, b)
		assert.Equal(t, 1, *loads, "+40s on the monotonic clock, +10s on the wall: it waits")
		clock.cycle(b, 20*time.Second)
		cycle(t, b)
		assert.Equal(t, 2, *loads, "+1m on the monotonic clock, though +30s on the wall: the wait ends")
	})
	t.Run("the host sleeps past the time named", func(t *testing.T) {
		b, clock, loads := failing(t)
		clock.cycle(b, 20*time.Second)
		cycle(t, b)
		assert.Equal(t, 1, *loads, "+20s: it waits")
		clock.step(8 * time.Hour) // the host sleeps, which stops the monotonic clock, or the wall clock steps on
		clock.cycle(b, 10*time.Second)
		cycle(t, b)
		assert.Equal(t, 2, *loads, "+8h30s on the wall clock, though +30s on the monotonic one: the time named "+
			"passed, and the wait ends")
	})
	t.Run("time.Now's readings", func(t *testing.T) {
		now := newAgentBudget(context.Background()).now
		first := now()
		time.Sleep(10 * time.Millisecond)
		second := now()
		assert.NotContains(t, second.wall.String(), "m=", "the wall reading is compared as the wall clock's")
		assert.GreaterOrEqual(t, second.mono-first.mono, 10*time.Millisecond, "the monotonic one rises")
		assert.Less(t, first.mono, time.Second, "from when the agent began")
	})
}

// TestAgentBudget_ALoadAfterTheBackoffEndsIt: a store that recovers is
// loaded at the first cycle at or after the time its wait gave, whose
// manager is kept, and the next bound's load again that fails starts the
// wait over, at a minute.
func TestAgentBudget_ALoadAfterTheBackoffEndsIt(t *testing.T) {
	shortBound(t, time.Second)
	b, _ := expiredBudget(t, context.Background())
	clock := useTestClock(b)
	down := true
	later := &cost.Manager{}
	var loads int
	b.load = func(context.Context, io.Writer, bool) (*cost.Manager, error) {
		loads++
		if down {
			return nil, errors.New("cargoship-test: refused")
		}
		return later, nil
	}
	p := syncRunParams{bucket: "b", prefix: "writers/w", projectID: "w", ignoreBudget: true}
	cycle := func(after time.Duration) *cost.Manager {
		t.Helper()
		clock.cycle(b, after)
		mgr, err := b.cycleManager(context.Background(), p, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		return mgr
	}
	assert.Nil(t, cycle(0))              // fails: the next at +1m
	assert.Nil(t, cycle(30*time.Second)) // waits
	assert.Nil(t, cycle(30*time.Second)) // +1m: fails, the next at +3m
	down = false
	assert.Nil(t, cycle(90*time.Second), "+2m30s: waits") // the store recovered meanwhile
	assert.Equal(t, 2, loads)
	assert.Same(t, later, cycle(30*time.Second), "+3m: the wait ends, and the store is loaded")
	assert.Same(t, later, cycle(30*time.Second), "the manager is kept")
	assert.Equal(t, 3, loads)

	b.cancel() // another record's bound
	down = true
	assert.Nil(t, cycle(30*time.Second)) // fails, the first in a row: the next a minute on
	down = false
	assert.Nil(t, cycle(30*time.Second), "waits")
	assert.Same(t, later, cycle(30*time.Second), "the wait started over, at a minute")
	assert.Equal(t, 5, loads)
}
