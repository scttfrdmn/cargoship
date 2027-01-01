//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// stalledCycleRecord puts an endpoint in front of the emulator that holds
// each write to the s3:// budget store under storePrefix, but to its
// reservations, made once the agent has written anything else, as a
// cycle's cost record makes them, until the run gives up on it, or
// release, and then answers it 503: none is stored. reached, when not nil,
// is called as the first such write reaches the endpoint. It returns how
// many writes the endpoint held.
func stalledCycleRecord(t *testing.T, storePrefix string, reached func()) (held *atomic.Int64, release func()) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var (
		armed atomic.Bool
		once  sync.Once
		first sync.Once
	)
	held = new(atomic.Int64)
	done := make(chan struct{})
	release = func() { once.Do(func() { close(done) }) }
	store := "/" + storePrefix + "/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			switch inStore := strings.Contains(r.URL.Path, store); {
			case !inStore:
				armed.Store(true) // the cycle stores its data: the store's next writes are its record's
			case armed.Load() && !strings.HasSuffix(r.URL.Path, "/"+"reservations.json"):
				held.Add(1)
				if reached != nil {
					first.Do(reached)
				}
				select {
				case <-r.Context().Done():
				case <-done:
				}
				// Never stored: a write the run gave up on, which the
				// server may not see it gave up on, isn't sent on late.
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(release) // first: the held writes end, so Close returns
	useEndpoint(t, srv.URL)
	return held, release
}

// TestGhostshipRun_ACyclesCostRecordIsBounded pins #2956. A `ghostship run`
// agent loaded its cost manager under the command's context, which nothing
// times out, and which the signal that stops the agent doesn't cancel. Its
// s3:// budget store saves under that context, so a store that took a
// cycle's record's save and never answered held the agent, past a SIGTERM
// too, until a supervisor's SIGKILL; and the record's alerts were sent
// under the context the signal cancels. sync, upload and resume were
// bounded in #2754; the agent wasn't. Each cycle's record is now bounded by
// costRecordBound from when it starts, the store with it, signal or none:
// the record then fails, which the agent logs, and the cycle leaves its
// budget reservation, counted, with the commands that record it and
// release it, never releasing it, since the upload is stored.
func TestGhostshipRun_ACyclesCostRecordIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal bool
	}{
		{"a SIGTERM during the record", true},
		{"no signal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			storePrefix := fmt.Sprintf("budgets-2956-%d", time.Now().UnixNano())
			t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://"+e.bucket+"/"+storePrefix)
			writer := fmt.Sprintf("w-2956-%d", time.Now().UnixNano()%100000)
			runBudgetCmd(t, "set", writer, "--cost", "1000") // the gate reserves what it lets through
			src := budgetSource(t)
			prefix := fmt.Sprintf("ghostship-2956-%d", time.Now().UnixNano())
			shortRecordBound(t, 3*time.Second)

			var reached func()
			// Without keep, a signal nothing else handles ends the test binary.
			keep := make(chan os.Signal, 1)
			if tc.signal {
				signal.Notify(keep, syscall.SIGTERM)
				t.Cleanup(func() { signal.Stop(keep) })
				reached = func() { _ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM) }
			}
			held, release := stalledCycleRecord(t, storePrefix, reached)
			out, took, err := boundedRun(t, 40*time.Second, release, func() (string, error) {
				var buf bytes.Buffer
				c := NewGhostshipCmd()
				c.SetOut(&buf)
				c.SetErr(&buf)
				c.SilenceUsage = true
				c.SetArgs([]string{"run", src, "s3://" + e.bucket + "/" + prefix,
					"--writer-id", writer, "--once", "--region", testRegion})
				err := c.Execute()
				return buf.String(), err
			})
			release()
			t.Logf("the run took %v; the store held %d writes:\n%s", took, held.Load(), out)
			require.Positive(t, held.Load(), "the cycle's record wrote nothing to the store: %s", out)
			if tc.signal {
				select {
				case <-keep:
				case <-time.After(5 * time.Second):
					t.Fatal("the SIGTERM never reached the process")
				}
			}
			assert.Less(t, took, 25*time.Second, "the record's save wasn't bounded")
			require.NoError(t, err, "the cycle completed, and its record failed, which is a warning: %s", out)
			assert.Contains(t, out, "cost tracking failed", "the agent logs that the cycle's cost wasn't saved")
			assert.Contains(t, out, "the budget store didn't answer within 3s, the bound of a cycle's cost record",
				"and why")
			assert.Contains(t, out, "is complete, but no record counts it, so its budget reservation stays",
				"the log says what still counts the cycle")
			assert.Contains(t, out, "cargoship budget release", "and how to release it")

			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			rs, err := mgr.GateReservations(writer, false)
			require.NoError(t, err)
			require.Len(t, rs, 1, "the cycle's reservation is left, never released: %s", out)
			assert.False(t, rs[0].Left.IsZero(), "left by the cycle, which no record counts: %+v", rs[0])
			require.NotEmpty(t, rs[0].UploadID, "of the cycle's upload: %+v", rs[0])
			assert.False(t, ledgerHasUpload(mgr, rs[0].UploadID), "no record counts the upload: the reservation does")
		})
	}
}

// stalledCyclePricing puts an endpoint in front of the emulator that notes
// the agent's first write, as its cycle stores its data, and serves the
// Price List: it refuses each lookup made before then, and holds each one
// after, as a cycle's cost record makes them, until the run
// gives up on it, sending the process a SIGTERM as the first reaches it. It
// returns how many lookups it held.
func stalledCyclePricing(t *testing.T) (held *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var armed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			armed.Store(true)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	held = new(atomic.Int64)
	var sent sync.Once
	done := make(chan struct{})
	pricing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !armed.Load() {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"InvalidParameterException","message":"not before the cycle stores its data"}`))
			return
		}
		held.Add(1)
		sent.Do(func() { _ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM) })
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	t.Cleanup(pricing.Close)
	t.Cleanup(func() { close(done) }) // first: the held lookups end, so Close returns
	t.Setenv("AWS_ENDPOINT_URL_PRICING", pricing.URL)
	return held
}

// TestGhostshipRun_ACyclesBudgetAlertOutlivesTheSignal pins #2956's
// alerts. A cycle's record sent its budget alerts under the cycle's
// context, which the agent's SIGTERM cancels: a signal that cut its live
// prices short failed the webhook's POST too, so a budget the cycle crossed
// wasn't notified. They are sent under the record's store context now
// (costRecordContexts), which the signal doesn't end, as #2754 made them
// for upload and sync.
func TestGhostshipRun_ACyclesBudgetAlertOutlivesTheSignal(t *testing.T) {
	e := newUploadEmulator(t)
	alertsStore(t)
	hook, alerts := webhookServer(t)
	t.Setenv("CARGOSHIP_WEBHOOK_URL", hook)
	out, err := runAlerts(t, "configure", "webhook", "--webhook-url", hook)
	require.NoError(t, err, out)
	writer := fmt.Sprintf("w-2956-alert-%d", time.Now().UnixNano()%100000)
	// The cycle's 51 bytes are past 50% of the quota.
	runBudgetCmd(t, "set", writer, "--volume", "0.00000008", "--volume-alert", "0.5")
	prev := costPricingBound
	costPricingBound = 20 * time.Second
	t.Cleanup(func() { costPricingBound = prev })
	keep := make(chan os.Signal, 1) // without it, a signal nothing else handles ends the test binary
	signal.Notify(keep, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(keep) })
	held := stalledCyclePricing(t)
	src := writeSourceTree(t, lostCostFiles)
	prefix := fmt.Sprintf("ghostship-alert-2956-%d", time.Now().UnixNano())

	var buf bytes.Buffer
	c := NewGhostshipCmd()
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SilenceUsage = true
	// --ignore-budget: no gate prices the cycle first, and has its failed
	// lookups cached for the record (PricingManager.fallBack); the record is
	// still made (#2171).
	c.SetArgs([]string{"run", src, "s3://" + e.bucket + "/" + prefix, "--writer-id", writer, "--once", "--region",
		testRegion, "--ignore-budget"})
	start := time.Now()
	err = c.Execute()
	took := time.Since(start)
	out = buf.String()
	t.Logf("the run took %v; the Price List held %d lookups:\n%s", took, held.Load(), out)
	require.Positive(t, held.Load(), "the cycle's record asked the Price List for no live price: %s", out)
	select {
	case <-keep:
	case <-time.After(5 * time.Second):
		t.Fatal("the SIGTERM never reached the process")
	}
	require.NoError(t, err, out)
	assert.Less(t, took, costPricingBound, "the signal didn't cut the record's live prices short")
	assert.NotContains(t, out, "cost tracking failed", "the record is made: %s", out)
	assert.Positive(t, alerts.Load(), "the volume alert the cycle's record calls for wasn't sent:\n%s", out)
}

// stallingStore is an endpoint in front of the emulator, for each client
// loaded after it (useEndpoint), that stalls the s3:// budget store under a
// prefix as a `ghostship run` agent uses it: once the agent has written
// anything else, as a cycle stores its data, it holds each write to the
// store, as the cycle's cost record makes it, until the record's bound ends
// it. From then until recover, it holds each request of the store, as the
// agent's loads again make them, each until the load's bound or the signal
// ends it, and none is stored. It notes the agent's heartbeats meanwhile.
type stallingStore struct {
	phase   atomic.Int32           // 0: as the emulator; 1: holds the record's writes; 2: holds all; 3: recovered
	reloads atomic.Int64           // the loads again it held in phase 2
	onLoad  func()                 // called as the first is counted, when not nil (#3050)
	stall   atomic.Pointer[func()] // called as it holds the record's first write, when set (endsRecordBound)
	slow    atomic.Int64           // how long it takes to answer the first call of the store in phase 1 (answersSlowly)
	mu      sync.Mutex
	beats   []time.Time // the heartbeats written in phase 2
	done    chan struct{}
}

// newStallingStore starts a stallingStore of the budget store under
// storePrefix.
func newStallingStore(t *testing.T, storePrefix string, onLoad func()) *stallingStore {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	st := &stallingStore{onLoad: onLoad, done: make(chan struct{})}
	var first sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inStore := strings.Contains(r.URL.Path+"?"+r.URL.RawQuery, storePrefix)
		phase := st.phase.Load()
		switch {
		case !inStore && r.Method == http.MethodPut:
			if phase == 0 {
				st.phase.CompareAndSwap(0, 1)
			}
			if phase == 2 && strings.HasSuffix(r.URL.Path, "/status.json") {
				st.mu.Lock()
				st.beats = append(st.beats, time.Now())
				st.mu.Unlock()
			}
		case inStore && phase == 1 && r.Method == http.MethodPut:
			// Read, so the server sees the client go (r.Context).
			_, _ = io.Copy(io.Discard, r.Body)
			if stall := st.stall.Swap(nil); stall != nil {
				// #3050: the loads again the bound's end leads to are
				// held from now, not from when this server sees the
				// request go, which can come after the agent's next load
				// has reached it.
				st.phase.CompareAndSwap(1, 2)
				go (*stall)() // the record's bound ends as the stall begins
			}
			select {
			case <-r.Context().Done(): // the record's bound
				st.phase.CompareAndSwap(1, 2)
			case <-st.done:
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case inStore && phase == 1:
			if d := time.Duration(st.slow.Swap(0)); d > 0 {
				select {
				case <-time.After(d): // then answered
				case <-r.Context().Done():
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
		case inStore && phase == 2:
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.HasSuffix(r.URL.Path, "/accrual/v1/meta.json") {
				st.reloads.Add(1) // read once in each load, beside the ledger's shards
				// #3050: called from the read that counts the load, not
				// the load's first: a load reads meta.json and the shards
				// at once, and a signal sent from a shard's read cancelled
				// the load before meta.json's reached this server, which
				// then counted none.
				if st.onLoad != nil {
					first.Do(st.onLoad)
				}
			}
			select {
			case <-r.Context().Done():
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			case <-st.done:
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(st.recover) // first: the held requests end, so Close returns
	useEndpoint(t, srv.URL)
	return st
}

// endsRecordBound has st end the bound of the cycle's record in flight
// with stall (recordBoundAtStall) as it holds the record's first write
// (#3050), so the record's calls the store answers, before it, have a
// bound wide enough for them.
func (st *stallingStore) endsRecordBound(stall func()) { st.stall.Store(&stall) }

// answersSlowly has st take d to answer the first call of the store the
// record makes that it answers (#3050), as a healthy store slowed by the
// race detector on a loaded runner does.
func (st *stallingStore) answersSlowly(d time.Duration) { st.slow.Store(int64(d)) }

// recover ends the stall: the store answers again.
func (st *stallingStore) recover() {
	if st.phase.Swap(3) != 3 {
		close(st.done)
	}
}

// heartbeats returns the times of the heartbeats written in phase 2.
func (st *stallingStore) heartbeats() []time.Time {
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.Clone(st.beats)
}

// agentSources writes n source trees and a config of them for writer,
// which backs them up to bucket, and returns the config's path and the
// trees.
func agentSources(t *testing.T, bucket, writer string, n int) (cfg string, srcs []string) {
	t.Helper()
	body := "id: box-2986\nwriter_id: " + writer + "\nversion: 1\ns3_config:\n  bucket: " + bucket + "\nwatch_paths:\n"
	for i := range n {
		src := writeSourceTree(t, map[string]string{"a.txt": fmt.Sprintf("cargoship-test source %d\n", i+1)})
		srcs = append(srcs, src)
		body += "  - path: " + src + "\n"
	}
	cfg = filepath.Join(t.TempDir(), "box.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(floored(body)), 0o600))
	return cfg, srcs
}

// TestGhostshipRun_ASignalDuringAReloadStartsNoCycle pins the #2986 review,
// round 4, 1. Under --ignore-budget, a SIGTERM during a source's load again
// of the budget store, after the first source's record outran its bound,
// was a "cost tracking skipped" warning, and the source's cycle ran under
// the context the signal ended, so a --once run exited as whatever that
// cycle happened to return. The source's cycle doesn't start: its error
// says the agent is stopping, and the run exits 143.
func TestGhostshipRun_ASignalDuringAReloadStartsNoCycle(t *testing.T) {
	e := newUploadEmulator(t)
	storePrefix := fmt.Sprintf("budgets-2986-signal-%d", time.Now().UnixNano())
	t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://"+e.bucket+"/"+storePrefix)
	writer := fmt.Sprintf("w-2986-signal-%d", time.Now().UnixNano()%100000)
	runBudgetCmd(t, "set", writer, "--volume", "1")
	// #3050: a 2 s bound alone also ended the record's calls the store
	// answered, slowed by the race detector on a loaded runner, before it
	// reached the stall: the bound ends as the stall begins.
	stall := recordBoundAtStall(t, time.Minute)
	keep := make(chan os.Signal, 1) // without it, a signal nothing else handles ends the test binary
	signal.Notify(keep, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(keep) })
	st := newStallingStore(t, storePrefix, func() { _ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM) })
	st.endsRecordBound(stall)
	st.answersSlowly(2500 * time.Millisecond) // past the 2 s the test's bound was
	cfg, _ := agentSources(t, e.bucket, writer, 2)

	out, took, err := boundedRun(t, 60*time.Second, st.recover, func() (string, error) {
		return runGhostship(t, "run", "--config", cfg, "--once", "--ignore-budget", "--region", testRegion,
			"--manifest-cache-dir", t.TempDir())
	})
	t.Logf("the run took %v; the store held %d loads:\n%s", took, st.reloads.Load(), out)
	require.Positive(t, st.reloads.Load(), "the second source loaded the store again: %s", out)
	select {
	case <-keep:
	case <-time.After(5 * time.Second):
		t.Fatal("the SIGTERM never reached the process")
	}
	require.Error(t, err, out)
	assert.Equal(t, ExitTerminated, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "wasn't loaded again, as the agent is stopping", "the second source's cycle didn't start")
	assert.NotContains(t, out, "cost tracking skipped", "not a cycle that ran unrecorded")
	assert.Len(t, syncUploadIDs(t, e, pipeline.WriterPrefix("", writer)), 1, "the first source's alone")
}

// TestGhostshipRun_AFailedReloadIsTriedOncePerCycleAndBackedOff pins the
// #2986 review, round 4, 2, with three sources under --ignore-budget, once
// the first one's record outran its bound. Each source of each cycle loaded
// the budget store again while it didn't answer, so each cycle took the
// bound once for each source. A load that fails covers the rest of its
// cycle, and the next waits a cycle, then two, then four: the agent keeps
// its interval, delayed by one bound in a cycle that loads. Once the store
// answers, the next load returns a manager, and the cycles record again.
func TestGhostshipRun_AFailedReloadIsTriedOncePerCycleAndBackedOff(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("CARGOSHIP_TEST_SHORT_INTERVALS", "1")
	storePrefix := fmt.Sprintf("budgets-2986-backoff-%d", time.Now().UnixNano())
	t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://"+e.bucket+"/"+storePrefix)
	writer := fmt.Sprintf("w-2986-backoff-%d", time.Now().UnixNano()%100000)
	runBudgetCmd(t, "set", writer, "--volume", "1")
	const bound = 2 * time.Second
	shortRecordBound(t, bound)
	prev := reloadBackoffBase
	reloadBackoffBase = 300 * time.Millisecond // the interval's: the waits are 1, 2, 4 ... cycles
	t.Cleanup(func() { reloadBackoffBase = prev })
	st := newStallingStore(t, storePrefix, nil)
	cfg, srcs := agentSources(t, e.bucket, writer, 3)

	ctx, cancel := context.WithCancel(context.Background())
	log := &lockedBuffer{}
	c := NewGhostshipCmd()
	c.SetOut(log)
	c.SetErr(log)
	c.SetArgs([]string{"run", "--config", cfg, "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir(), "--interval", "300ms", "--min-interval", "100ms"})
	done := make(chan error, 1)
	go func() { done <- c.ExecuteContext(ctx) }()
	var stopped sync.Once
	stop := func() {
		stopped.Do(func() {
			st.recover()
			cancel()
			select {
			case err := <-done:
				assert.NoError(t, err, log.String())
			case <-time.After(60 * time.Second):
				t.Errorf("the agent did not stop:\n%s", log.String())
			}
		})
	}
	t.Cleanup(stop)

	require.Eventually(t, func() bool { return st.phase.Load() == 2 }, 60*time.Second, 20*time.Millisecond,
		"the first source's record must outrun its bound:\n%s", log.String())
	hung := time.Now()
	for len(st.heartbeats()) < 7 && time.Since(hung) < 30*time.Second {
		time.Sleep(50 * time.Millisecond)
	}
	beats, loads := st.heartbeats(), st.reloads.Load()
	t.Logf("in %v the agent ran %d cycles and loaded the store %d times", time.Since(hung), len(beats), loads)
	require.GreaterOrEqual(t, len(beats), 4, "the agent kept its cycles:\n%s", log.String())
	assert.LessOrEqual(t, loads, int64(len(beats)+1), "one load at most in a cycle, not one for each source")
	assert.LessOrEqual(t, 2*loads, int64(len(beats)+3), "and fewer as they fail: they back off")
	// A cycle that loads waits the bound once, besides its interval and its
	// work. Once for each source would take at least len(srcs) bounds, as a
	// bound never ends early, so that is the limit: it fails that whatever
	// the runner's speed. Two bounds left a loading cycle (about 2.3 s here)
	// less than twice its work (#3196).
	for i := 1; i < len(beats); i++ {
		assert.Less(t, beats[i].Sub(beats[i-1]), time.Duration(len(srcs))*bound,
			"cycle %d took the bound once, not once for each source", i)
	}
	assert.Contains(t, log.String(), "it is loaded again at the agent's first cycle that starts at or after ",
		"each cycle meanwhile says when the store is loaded again")

	st.recover()
	// The file changes at each poll: one change the agent uploads while it
	// still waits to load the store is, rightly, not recorded, and a cycle
	// with no change records nothing.
	// It runs on the goroutine Eventually starts, so it asserts, and never
	// requires.
	changes, file := 0, filepath.Join(srcs[0], "a.txt")
	recorded := func() bool {
		changes++
		body := fmt.Sprintf("cargoship-test source 1, change %d after the store answers\n", changes)
		mtime := time.Now().Add(-time.Hour)
		if !assert.NoError(t, os.WriteFile(file, []byte(body), 0o600)) ||
			!assert.NoError(t, os.Chtimes(file, mtime, mtime)) {
			return false
		}
		mgr, err := loadCostManager(context.Background())
		if err != nil {
			return false
		}
		for _, en := range mgr.AccrualLedger().Entries {
			if en.Project == writer {
				return true
			}
		}
		return false
	}
	if !assert.Eventually(t, recorded, 60*time.Second, 250*time.Millisecond) {
		t.Fatalf("the store answers, and a cycle records again:\n%s", log.String()) // the log as it gave up
	}
	stop()
}
