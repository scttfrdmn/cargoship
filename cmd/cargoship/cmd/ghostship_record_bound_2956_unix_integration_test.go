//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
