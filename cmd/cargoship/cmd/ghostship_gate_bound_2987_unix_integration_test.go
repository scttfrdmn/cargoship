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

// #2987: a `ghostship run` cycle's budget gate read the budget store again
// (cost.Manager.Reload) with no bound, under the context the agent's
// manager was loaded under, which the agent's stop signal doesn't cancel:
// a store that took the read and never answered held the agent past one
// SIGTERM, which a service manager that waits for its stop timeout then
// kills it after. #2986 bounded each cycle's record, and the load again
// after a bound ended one; not the gate's own read.

// stalledGateRead puts an endpoint in front of the emulator that answers
// the agent's first load of the s3:// budget store under storePrefix, as it
// starts, and holds each request of the store from the next load on, as a
// cycle's gate reads it again, until the agent gives up on it: none is
// answered. Once release is called, each is answered as the emulator
// answers it. onHold, when not nil, is called as the first is held. It
// returns how many requests it held.
func stalledGateRead(t *testing.T, storePrefix string, onHold func()) (held *atomic.Int64, release func()) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var (
		loads    atomic.Int64
		released atomic.Bool
		once     sync.Once
		first    sync.Once
	)
	held = new(atomic.Int64)
	done := make(chan struct{})
	release = func() {
		once.Do(func() {
			released.Store(true)
			close(done)
		})
	}
	store := "/" + storePrefix + "/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, store) && !released.Load() {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/accrual/v1/meta.json") {
				loads.Add(1) // read once in each load, beside the ledger's shards
			}
			if loads.Load() > 1 {
				_, _ = io.Copy(io.Discard, r.Body) // read, so the server sees the client go
				held.Add(1)
				if onHold != nil {
					first.Do(onHold)
				}
				select {
				case <-r.Context().Done():
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				case <-done:
				}
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(release) // first: the held requests end, so Close returns
	useEndpoint(t, srv.URL)
	return held, release
}

// TestGhostshipRun_ACyclesGateReadIsBounded pins #2987. A cycle's budget
// gate reads the budget store again under a bound of its own, as a cycle's
// record calls it (agentBudget.gate), which the agent's stop signal ends at
// once: nothing is stored yet. A store that holds the read refuses the
// cycle, as a gate that can't read the store does, and a SIGTERM, one,
// stops the agent there: a --once run exits 143. No reservation is made,
// and nothing is stored. Under --ignore-budget no gate reads the store: the
// cycle stores its data, and the store's first read of the cycle is its
// record's, which outlives the signal within its own bound (#2986), so the
// cycle runs unrecorded, with a warning, and the agent ends within that
// bound. That case passed before the fix too; it pins the issue's rule for
// --ignore-budget.
func TestGhostshipRun_ACyclesGateReadIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal bool
		ignore bool // --ignore-budget
		said   string
	}{
		{"one SIGTERM", true, false, "the agent is stopping"},
		{"no signal, the gate's bound", false, false, "the bound of a cycle's budget gate"},
		{"--ignore-budget, one SIGTERM", true, true, "the bound of a cycle's cost record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			storePrefix := fmt.Sprintf("budgets-2987-%d", time.Now().UnixNano())
			t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://"+e.bucket+"/"+storePrefix)
			writer := fmt.Sprintf("w-2987-%d", time.Now().UnixNano()%100000)
			runBudgetCmd(t, "set", writer, "--cost", "1000") // the gate reserves what it lets through
			src := budgetSource(t)
			prefix := fmt.Sprintf("ghostship-2987-%d", time.Now().UnixNano())

			// The gate's bound is wide, so only what the test is of ends it:
			// the signal, or, with none, the bound, which ends as the read is
			// held (#3050).
			stall := recordBoundAtStall(t, time.Minute)
			onHold := stall
			keep := make(chan os.Signal, 1) // without it, a signal nothing else handles ends the test binary
			if tc.signal {
				signal.Notify(keep, syscall.SIGTERM)
				t.Cleanup(func() { signal.Stop(keep) })
				onHold = func() {
					_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
					if tc.ignore {
						stall() // the record's bound, which the signal doesn't end
					}
				}
			}
			args := []string{"run", src, "s3://" + e.bucket + "/" + prefix, "--writer-id", writer, "--once", "--region", testRegion}
			if tc.ignore {
				args = append(args, "--ignore-budget")
			}
			held, release := stalledGateRead(t, storePrefix, onHold)
			out, took, err := boundedRun(t, 30*time.Second, release, func() (string, error) {
				var buf bytes.Buffer
				c := NewGhostshipCmd()
				c.SetOut(&buf)
				c.SetErr(&buf)
				c.SilenceUsage = true
				c.SetArgs(args)
				err := c.Execute()
				return buf.String(), err
			})
			release()
			t.Logf("the run took %v; the store held %d requests; its error: %v\n%s", took, held.Load(), err, out)
			require.Positive(t, held.Load(), "the cycle read nothing of the store: %s", out)
			if tc.signal {
				select {
				case <-keep:
				case <-time.After(5 * time.Second):
					t.Fatal("the SIGTERM never reached the process")
				}
			}
			assert.Less(t, took, 15*time.Second, "the gate's read wasn't ended")
			uploads := func() []string {
				var stored []string
				for _, k := range e.keys(t, pipeline.WriterPrefix(prefix, writer)) {
					if strings.Contains(k, "/uploads/") {
						stored = append(stored, k)
					}
				}
				return stored
			}
			if tc.ignore {
				require.NoError(t, err, "the cycle completed, and its record failed, which is a warning: %s", out)
				assert.Contains(t, out, "cost tracking failed", "the agent logs that the cycle's cost wasn't saved")
				assert.Contains(t, out, tc.said, "and why")
				assert.Len(t, syncUploadIDs(t, e, pipeline.WriterPrefix(prefix, writer)), 1, "the cycle's upload is stored")
				return
			}
			require.Error(t, err, "the cycle is refused: %s", out)
			assert.ErrorContains(t, err, "the budget store could not be re-read", "as a gate that can't read the store is")
			assert.ErrorContains(t, err, tc.said, "and why")
			if tc.signal {
				assert.Equal(t, ExitTerminated, ExitCode(err), "the signal stopped the agent: %v", err)
			} else {
				assert.Equal(t, ExitError, ExitCode(err), "a refused cycle: %v", err)
			}

			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			rs, err := mgr.GateReservations(writer, false)
			require.NoError(t, err)
			assert.Empty(t, rs, "the gate reserved nothing: %s", out)
			assert.Empty(t, uploads(), "the cycle stored nothing: %s", out)
		})
	}
}
