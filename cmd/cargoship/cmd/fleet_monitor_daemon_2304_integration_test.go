//go:build integration

package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// alertBodies is a webhook that keeps the alerts it receives.
type alertBodies struct {
	mu     sync.Mutex
	bodies []string
}

func (a *alertBodies) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.bodies...)
}

// matching is the alerts that contain every one of subs.
func (a *alertBodies) matching(subs ...string) []string {
	var out []string
	for _, b := range a.all() {
		ok := true
		for _, s := range subs {
			ok = ok && strings.Contains(b, s)
		}
		if ok {
			out = append(out, b)
		}
	}
	return out
}

// monitorWebhook configures the webhook alert channel and returns what it
// receives.
func monitorWebhook(t *testing.T) *alertBodies {
	t.Helper()
	alertsStore(t)
	a := &alertBodies{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read an alert: %v", err) // the handler's goroutine: Errorf, not Fatal
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		a.mu.Lock()
		a.bodies = append(a.bodies, string(b))
		a.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	hook := srv.URL + "/hooks/cargoship-test"
	t.Setenv("CARGOSHIP_WEBHOOK_URL", hook)
	out, err := runAlerts(t, "configure", "webhook", "--webhook-url", hook)
	require.NoError(t, err, out)
	return a
}

// writersListDenyingEndpoint points the CLI at a proxy in front of the
// emulator that answers each ListObjectsV2 under prefix with AccessDenied.
func writersListDenyingEndpoint(t *testing.T, prefix string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == http.MethodGet && q.Get("list-type") == "2" && strings.HasPrefix(q.Get("prefix"), prefix) {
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
}

// runMonitorDaemon runs `fleet monitor URL` without --once, at a 100ms
// interval, until it has logged marker passes times, then after (when set)
// and passes more. It returns the log.
func runMonitorDaemon(t *testing.T, url, marker string, passes int, after func(), args ...string) string {
	t.Helper()
	allowShortIntervals(t) // --min-interval 100ms (#1663 review)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &syncedLog{}
	c := NewFleetCmd()
	c.SetArgs(append([]string{"monitor", url, "--interval", "100ms", "--min-interval", "100ms", "--region", testRegion}, args...))
	c.SetOut(log)
	c.SetErr(log)
	c.SilenceUsage, c.SilenceErrors = true, true
	done := make(chan error, 1)
	go func() { done <- c.ExecuteContext(ctx) }()
	wait := func(n int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for strings.Count(log.String(), marker) < n {
			select {
			case err := <-done:
				t.Fatalf("the monitor exited (%v) before %d passes:\n%s", err, n, log.String())
			case <-time.After(10 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatalf("the monitor logged %q fewer than %d times:\n%s", marker, n, log.String())
			}
		}
	}
	wait(passes)
	if after != nil {
		after()
		wait(2 * passes)
	}
	cancel()
	require.NoError(t, <-done, log.String())
	return log.String()
}

// TestFleetMonitorDaemon_AlertsWhenItCantCheckTheFleet pins #2304. Without
// --once, fleet monitor only logged a heartbeat it couldn't read (a monitor
// identity with no kms:Decrypt on the fleet key, #1212) and a listing of the
// writers that failed. runLoopEvery drops a pass's error, so neither was ever
// alerted on, and every writer could die unnoticed. A failed listing also
// returned before the budgets were checked.
func TestFleetMonitorDaemon_AlertsWhenItCantCheckTheFleet(t *testing.T) {
	stale := func(t *testing.T, e *uploadEmulator) {
		t.Helper()
		e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "w1", UpdatedAt: time.Now().Add(-3 * time.Hour),
			Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now().Add(-3 * time.Hour)}}})
	}

	t.Run("control: a readable stale heartbeat alerts", func(t *testing.T) {
		e := newUploadEmulator(t)
		hook := monitorWebhook(t)
		stale(t, e)
		log := runMonitorDaemon(t, "s3://"+e.bucket+"/nas", "fleet check complete", 4, nil, "--threshold", "1h")
		if got := hook.matching(`"stale_writer"`, `"project_id":"w1"`); len(got) != 1 {
			t.Errorf("%d stale-writer alerts for w1 in 4 passes, want 1:\n%v\n%s", len(got), hook.all(), log)
		}
	})

	t.Run("an unreadable heartbeat alerts, once", func(t *testing.T) {
		e := newUploadEmulator(t)
		hook := monitorWebhook(t)
		stale(t, e)
		heartbeatDenyingEndpoint(t, "nas/writers/w1/status.json")
		log := runMonitorDaemon(t, "s3://"+e.bucket+"/nas", "fleet check complete", 4, nil, "--threshold", "1h")
		got := hook.matching(`"stale_writer"`, `"project_id":"w1"`, "could not be read", "kms:Decrypt")
		if len(got) != 1 {
			t.Errorf("%d alerts for w1's unreadable heartbeat in 4 passes, want 1 (the cooldown holds back the rest):\n%v\n%s",
				len(got), hook.all(), log)
		}
		if !strings.Contains(log, "writers=1 stale=0 unhealthy=0 unreadable=1") {
			t.Errorf("the pass summary doesn't count the unreadable writer:\n%s", log)
		}
	})

	t.Run("a failed listing alerts, once, and the budgets are still checked", func(t *testing.T) {
		e := newUploadEmulator(t)
		hook := monitorWebhook(t)
		stale(t, e)
		writersListDenyingEndpoint(t, "nas/writers/")
		store := os.Getenv("CARGOSHIP_BUDGET_STORE")
		// After the first passes, the budget store stops loading, so a pass
		// that checks the budgets logs that it couldn't.
		corrupt := func() { require.NoError(t, os.WriteFile(store, []byte("{"), 0o600)) }
		log := runMonitorDaemon(t, "s3://"+e.bucket+"/nas", "failed to list writer statuses", 4, corrupt, "--threshold", "1h")
		got := hook.matching(`"stale_writer"`, "could not list the writers", "AccessDenied")
		if len(got) != 1 {
			t.Errorf("%d alerts for the failed listing in 8 passes, want 1 (the cooldown holds back the rest):\n%v\n%s",
				len(got), hook.all(), log)
		}
		if !strings.Contains(log, "budget monitoring failed") {
			t.Errorf("a pass whose listing failed didn't check the budgets:\n%s", log)
		}
	})
}

// TestFleetMonitor_AStopAfterACompletedListingStillAlerts pins item 3 of the
// #2304 review. The pass returned ctx.Err() whenever the monitor was stopping
// once the listing returned, so a SIGTERM that came after a listing that
// completed dropped the stale alerts for writers that were read. Only a pass
// whose listing or a heartbeat read failed returns early now: one of those
// failed for the stop. The rest is judged, and alerted on through a context
// the stop doesn't cancel.
//
// The stop comes, deterministically, during the listing's last request: the
// object listing of a writer with no heartbeat, which ListWriterStatuses keeps
// as that writer's detail rather than failing.
func TestFleetMonitor_AStopAfterACompletedListingStillAlerts(t *testing.T) {
	e := newUploadEmulator(t)
	hook := monitorWebhook(t)
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "a-stale", UpdatedAt: time.Now().Add(-3 * time.Hour),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now().Add(-3 * time.Hour)}}})
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String("nas/writers/z-silent/manifests/m.json"), Body: strings.NewReader("{}")})
	require.NoError(t, err)

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("list-type") == "2" && q.Get("prefix") == "nas/writers/z-silent/" {
			stop() // SIGTERM, as the listing's last request is answered
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)

	log := &syncedLog{}
	c := NewFleetCmd()
	c.SetArgs([]string{"monitor", "s3://" + e.bucket + "/nas", "--once", "--threshold", "1h", "--region", testRegion})
	c.SetOut(log)
	c.SetErr(log)
	c.SilenceUsage, c.SilenceErrors = true, true
	err = c.ExecuteContext(ctx)
	require.Error(t, err, log.String())
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the stop never came, so this tests nothing")
	if errors.Is(err, context.Canceled) {
		t.Fatalf("a stop after a completed listing dropped the pass: %v\n%s", err, log.String())
	}
	if !strings.Contains(err.Error(), "stale") {
		t.Errorf("the pass doesn't fail for the stale writer: %v\n%s", err, log.String())
	}
	if got := hook.matching(`"stale_writer"`, `"project_id":"a-stale"`); len(got) != 1 {
		t.Errorf("%d stale-writer alerts for a-stale, want 1: a stop after the listing dropped it:\n%v\n%s",
			len(got), hook.all(), log.String())
	}
}
