//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// monitorStep is one stretch of a fleet monitor daemon's run: before it
// (when set), then until marker is logged passes more times.
type monitorStep struct {
	before func()
	marker string
	passes int
}

// runMonitorDaemonSteps is runMonitorDaemon through steps, in order.
func runMonitorDaemonSteps(t *testing.T, url string, steps []monitorStep, args ...string) string {
	t.Helper()
	allowShortIntervals(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &syncedLog{}
	c := NewFleetCmd()
	c.SetArgs(append([]string{"monitor", url, "--interval", "100ms", "--min-interval", "100ms", "--region", testRegion}, args...))
	c.SetOut(log)
	c.SetErr(log)
	c.SilenceUsage, c.SilenceErrors = true, true
	done := make(chan error, 1)
	for i, s := range steps {
		if s.before != nil {
			s.before()
		}
		from := strings.Count(log.String(), s.marker)
		if i == 0 {
			go func() { done <- c.ExecuteContext(ctx) }()
		}
		deadline := time.Now().Add(30 * time.Second)
		for strings.Count(log.String(), s.marker) < from+s.passes {
			select {
			case err := <-done:
				t.Fatalf("the monitor exited (%v) in step %d:\n%s", err, i, log.String())
			case <-time.After(10 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatalf("step %d: the monitor logged %q fewer than %d more times:\n%s", i, s.marker, s.passes, log.String())
			}
		}
	}
	cancel()
	require.NoError(t, <-done, log.String())
	return log.String()
}

// TestFleetMonitorDaemon_AlertsAgainAfterARecovery pins the #2352 review's
// item 4. The failed-budget-check and failed-listing alerts had time-only
// cooldowns, so a failure, a recovery, then a new failure within the
// cooldown period (24h by default) sent nothing for the new one. A pass
// where the condition is clean ends its cooldown, so the new failure alerts
// at once.
func TestFleetMonitorDaemon_AlertsAgainAfterARecovery(t *testing.T) {
	healthy := func(t *testing.T, e *uploadEmulator) {
		t.Helper()
		e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "w1", UpdatedAt: time.Now(),
			Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	}

	t.Run("a failed budget check", func(t *testing.T) {
		e := newUploadEmulator(t)
		hook := monitorWebhook(t)
		healthy(t, e)
		// The store holds the alert config (monitorWebhook's), so the
		// recovery puts it back as it was.
		store := os.Getenv("CARGOSHIP_BUDGET_STORE")
		good, err := os.ReadFile(store)
		require.NoError(t, err)
		corrupt := func() { require.NoError(t, os.WriteFile(store, []byte("{"), 0o600)) }
		fix := func() { require.NoError(t, os.WriteFile(store, good, 0o600)) }
		// The monitor starts with a store it can load, which it needs.
		log := runMonitorDaemonSteps(t, "s3://"+e.bucket+"/nas", []monitorStep{
			{nil, "fleet check complete", 2},
			{corrupt, "budget monitoring failed", 3},
			{fix, "fleet check complete", 3},
			{corrupt, "budget monitoring failed", 3},
		}, "--threshold", "1h")
		got := hook.matching(`"stale_writer"`, "could not check the budgets")
		if len(got) != 2 {
			t.Errorf("%d alerts for two failed budget checks with a recovery between them, want 2:\n%v\n%s",
				len(got), hook.all(), log)
		}
	})

	t.Run("a failed listing", func(t *testing.T) {
		e := newUploadEmulator(t)
		hook := monitorWebhook(t)
		healthy(t, e)
		var deny atomic.Bool
		target, err := url.Parse(substrateURL)
		require.NoError(t, err)
		proxy := httputil.NewSingleHostReverseProxy(target)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if deny.Load() && r.Method == http.MethodGet && q.Get("list-type") == "2" && strings.HasPrefix(q.Get("prefix"), "nas/writers/") {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
					`<Message>User is not authorized to perform: s3:ListBucket</Message></Error>`))
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		t.Setenv("AWS_ENDPOINT_URL", srv.URL)

		log := runMonitorDaemonSteps(t, "s3://"+e.bucket+"/nas", []monitorStep{
			{func() { deny.Store(true) }, "failed to list writer statuses", 3},
			{func() { deny.Store(false) }, "fleet check complete", 3},
			{func() { deny.Store(true) }, "failed to list writer statuses", 3},
		}, "--threshold", "1h")
		got := hook.matching(`"stale_writer"`, "could not list the writers")
		if len(got) != 2 {
			t.Errorf("%d alerts for two failed listings with a recovery between them, want 2:\n%v\n%s",
				len(got), hook.all(), log)
		}
	})
}
