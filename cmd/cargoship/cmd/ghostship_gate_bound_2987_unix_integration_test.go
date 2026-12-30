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

// stalledLocalGateRead makes the local budget store's document at path a
// FIFO, which serves body to the agent's first read of it, as it starts,
// and holds the next, as a cycle's gate reads it again, in its open, as a
// hung NFS mount does, whatever a context says: a local store's reads take
// none (#3090 review, 1). onHold, when not nil, is called as the read is
// held. Once release is called, the read held gets nothing, and the store
// is a file of body again. It returns how many reads it held.
//
// The first read is served from a FIFO of its own: once it has opened it,
// another is put in its place, which the next read opens. One FIFO for
// both had a writer's second open succeed while the first read still had
// it open, on Linux, so the start's load was held, not the gate's.
func stalledLocalGateRead(t *testing.T, path string, body []byte, onHold func()) (held *atomic.Int64, release func()) {
	t.Helper()
	require.NoError(t, os.Remove(path))
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	next := path + ".next"
	require.NoError(t, syscall.Mkfifo(next, 0o600))
	held = new(atomic.Int64)
	done := make(chan struct{})
	served := make(chan struct{})
	go func() {
		defer close(served)
		w, err := os.OpenFile(path, os.O_WRONLY, 0) // blocks until the start's load opens it
		if err != nil {
			return
		}
		select {
		case <-done: // release's own reader: the start read nothing
			_ = w.Close()
			return
		default:
		}
		// The next read opens the FIFO put in its place.
		if err := os.Rename(next, path); err != nil {
			_ = w.Close()
			return
		}
		_, _ = w.Write(body)
		_ = w.Close()
		w, err = os.OpenFile(path, os.O_WRONLY, 0) // blocks until the gate's read opens it
		if err != nil {
			return
		}
		select {
		case <-done: // release's own reader
		default:
			held.Add(1)
			if onHold != nil {
				onHold()
			}
			<-done
		}
		_ = w.Close() // the read held gets nothing: EOF
	}()
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(done)
			// A reader of its own, so a write's open waiting for one returns.
			r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err == nil {
				defer func() { _ = r.Close() }()
			}
			select {
			case <-served:
			case <-time.After(5 * time.Second):
				t.Error("the FIFO's writer never ended")
			}
			_ = os.Remove(next)
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.WriteFile(path, body, 0o600))
		})
	}
	t.Cleanup(release)
	return held, release
}

// TestGhostshipRun_ACyclesGateReadIsBounded pins #2987. A cycle's budget
// gate reads the budget store again under a bound of its own
// (agentBudget.readStore), which the agent's stop signal ends at once:
// nothing is stored yet. A store that holds the read refuses the cycle, as
// a gate that can't read the store does, and a SIGTERM, one, stops the
// agent there: a --once run exits 143. No reservation is made, and nothing
// is stored. The #3090 review, 1: a local store's read takes no context, so
// ending the context of the agent's store left a hung NFS mount holding the
// agent past the signal; the gate gives up on the read now, which is safe
// for a read. Under --ignore-budget no gate reads the store: the cycle
// stores its data, and the store's first read of the cycle is its record's,
// which outlives the signal within its own bound (#2986), so the cycle runs
// unrecorded, with a warning, and the agent ends within that bound. That
// case passed before the fix too; it pins the issue's rule for
// --ignore-budget, of an s3:// store, whose record's calls the bound ends.
func TestGhostshipRun_ACyclesGateReadIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		local  bool // a local store, whose read takes no context
		signal bool
		ignore bool // --ignore-budget
		said   string
	}{
		{"one SIGTERM", false, true, false, "the agent is stopping"},
		{"no signal, the gate's bound", false, false, false, "the bound of a cycle's budget gate"},
		{"--ignore-budget, one SIGTERM", false, true, true, "the bound of a cycle's cost record"},
		{"a local store, one SIGTERM", true, true, false, "the agent is stopping"},
		{"a local store, no signal, the gate's bound", true, false, false, "the bound of a cycle's budget gate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			storePrefix := fmt.Sprintf("budgets-2987-%d", time.Now().UnixNano())
			storePath := filepath.Join(t.TempDir(), "budgets.json")
			if tc.local {
				t.Setenv("CARGOSHIP_BUDGET_STORE", storePath)
			} else {
				t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://"+e.bucket+"/"+storePrefix)
			}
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
			var (
				held    *atomic.Int64
				release func()
			)
			if tc.local {
				body, err := os.ReadFile(storePath)
				require.NoError(t, err)
				held, release = stalledLocalGateRead(t, storePath, body, onHold)
			} else {
				held, release = stalledGateRead(t, storePrefix, onHold)
			}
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
