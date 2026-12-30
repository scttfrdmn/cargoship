//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3028: a ghostship cycle whose cost record ran out of its bound (#2956)
// against a budget store that had stopped answering, with no signal, still
// waited reservationCallBound (30 s) for its reservation's unrecorded mark,
// and as long again for its leave: the cycle didn't go through
// completedCost.outOfTime, which bounds an upload's final writes from its
// record's store deadline (#2989). A signal bounded them (boundBudgetHolds);
// nothing else did. They now share costEndBound from the record's end.

// recordBoundAtStall sets the bound of each cycle's cost record
// (agentBudget.record) to wide, which a record whose calls the store
// answers, however slowly the race detector makes them, doesn't reach, and
// returns stall, which ends the bound of the record in flight at once, as
// a test's store stalls it (#3050). A short bound alone ended a record a
// healthy store answered late, on a loaded runner, before it reached the
// stall the test was of. A bound stall ends was reached: the record gives
// up as one its bound ended does.
func recordBoundAtStall(t *testing.T, wide time.Duration) (stall func()) {
	t.Helper()
	shortRecordBound(t, wide)
	var mu sync.Mutex
	live := map[*sync.Once]func(){}
	prev := recordBoundAfter
	recordBoundAfter = func(d time.Duration, end func()) func() bool {
		once := new(sync.Once)
		mu.Lock()
		live[once] = end
		mu.Unlock()
		timer := time.AfterFunc(d, func() { once.Do(end) })
		return func() bool {
			mu.Lock()
			delete(live, once)
			mu.Unlock()
			return timer.Stop()
		}
	}
	t.Cleanup(func() { recordBoundAfter = prev })
	return func() {
		mu.Lock()
		defer mu.Unlock()
		for once, end := range live {
			once.Do(end)
		}
	}
}

// stoppedStore3028 puts an endpoint in front of the emulator that, from the
// first write to the s3:// budget store under storePrefix but to its
// reservations made once the cycle stored its data, its cost record's, holds
// every write to the store, its reservations' too, as a store that stopped
// answering does, until the run gives up on it, or release, and then answers
// it 503: none is stored. The reservation's stored mark, written before the
// record, is answered. stall is called as it holds the first. It returns
// when it held the first, zero for none.
func stoppedStore3028(t *testing.T, storePrefix string, stall func()) (first func() time.Time, release func()) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var (
		armed   atomic.Bool
		stopped atomic.Bool
		once    sync.Once
		mu      sync.Mutex
		at      time.Time
	)
	done := make(chan struct{})
	release = func() { once.Do(func() { close(done) }) }
	store := "/" + storePrefix + "/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			switch inStore := strings.Contains(r.URL.Path, store); {
			case !inStore:
				armed.Store(true) // the cycle stores its data: the store stops answering after it
			case stopped.Load() || armed.Load() && !strings.HasSuffix(r.URL.Path, "/"+"reservations.json"):
				stopped.Store(true) // the record's first write: the store stops answering
				mu.Lock()
				if at.IsZero() {
					at = time.Now()
					go stall() // the record's bound ends: the client's write goes, and the server sees it go
				}
				mu.Unlock()
				select {
				case <-r.Context().Done():
				case <-done:
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(release) // first: the held writes end, so Close returns
	useEndpoint(t, srv.URL)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return at
	}, release
}

func TestGhostshipRun_ACycleWhoseRecordRanOutOfItsBoundEndsWithinIt(t *testing.T) {
	e := newUploadEmulator(t)
	storePrefix := fmt.Sprintf("budgets-3028-%d", time.Now().UnixNano())
	t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://"+e.bucket+"/"+storePrefix)
	writer := fmt.Sprintf("w-3028-%d", time.Now().UnixNano()%100000)
	runBudgetCmd(t, "set", writer, "--cost", "1000") // the gate reserves what it lets through
	src := budgetSource(t)
	prefix := fmt.Sprintf("ghostship-3028-%d", time.Now().UnixNano())
	stall := recordBoundAtStall(t, time.Minute)
	shortEndBound(t, time.Second)

	first, release := stoppedStore3028(t, storePrefix, stall)
	out, took, err := boundedRun(t, 90*time.Second, release, func() (string, error) {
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
	ended := time.Now()
	release()
	require.False(t, first().IsZero(), "the store held none of the cycle's writes: %s", out)
	since := ended.Sub(first())
	t.Logf("the run took %v, %v since the store stopped answering:\n%s", took, since, out)
	require.NoError(t, err, "the cycle completed, and its record failed, which is a warning: %s", out)
	assert.Contains(t, out, "the budget store didn't answer within 1m0s, the bound of a cycle's cost record")
	assert.Less(t, since, costEndBound+stopSlack, "the cycle's reservation's writes weren't bounded from its record's end: %s", out)
	assert.Contains(t, out, "was cut short", "the cycle says its reservation's end was cut short")

	// The store holds the reservation as the gate wrote it: counted, never
	// released, as the cut errs high.
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	rs, err := mgr.GateReservations(writer, false)
	require.NoError(t, err)
	assert.Len(t, rs, 1, "the cycle's reservation stays counted: %s", out)
}
