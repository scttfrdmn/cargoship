//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// The #3090 review: #2987's and #2992's bounds bounded more than the budget
// store's calls, which is all they are of.

// pricingAt points the Price List at an endpoint that answers each lookup
// at once with an error, so each price is the dated built-in table's, until
// arm is called: from then on, it calls at, when not nil, as the first
// lookup reaches it, and, with hold, holds each lookup until the client
// gives up on it, as a Price List that took the request and never answered
// does. It returns how many lookups it had once armed, and the pricing
// warnings given since.
func pricingAt(t *testing.T, hold bool, at func()) (arm func(), lookups *atomic.Int64, warned func() string) {
	t.Helper()
	var (
		armed atomic.Bool
		first sync.Once
		mu    sync.Mutex
		buf   bytes.Buffer
	)
	lookups = new(atomic.Int64)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if armed.Load() {
			lookups.Add(1)
			if at != nil {
				first.Do(at)
			}
			if hold {
				select {
				case <-r.Context().Done():
				case <-done:
				}
				return
			}
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"__type":"InvalidParameterException","message":"no live price here"}`))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(done) }) // first: the held lookups end, so Close returns
	t.Setenv("AWS_ENDPOINT_URL_PRICING", srv.URL)
	var restore func()
	t.Cleanup(func() {
		if restore != nil {
			restore()
		}
	})
	arm = func() {
		mu.Lock()
		defer mu.Unlock()
		restore = pricingfallback.SetWarningOutput(&syncedBuffer{mu: &mu, w: &buf})
		armed.Store(true)
	}
	return arm, lookups, func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }
}

// syncedBuffer writes to w under mu.
type syncedBuffer struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

// Write writes p to w under mu.
func (l *syncedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// TestCreateUpload_TheCommandsEndCutsAFoundRecordsLivePricesShort pins the
// #3090 review, 2. #2992 bounded the record `create upload --resume` makes
// of an upload it finds completed, which nothing recorded (#1934), and ran
// all of it under the bound's context, cut off from the command's, its live
// prices too: a Price List that never answered held the record its own
// timeout after the command's context ended, and the record's prices never
// saw the end of it, as #2710 had every record's see the run's signal. The
// bound is of the budget store's calls only now: the command's end cuts the
// live prices short, and the record is still made, from the built-in
// table, which it says. No signal handler is set up yet at that point of
// `create upload`, so the test ends the command's context, which a caller
// that runs the command with one ends.
func TestCreateUpload_TheCommandsEndCutsAFoundRecordsLivePricesShort(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	src := writeSourceTree(t, lostCostFiles)
	prefix := fmt.Sprintf("found-pricing-3090-%d", time.Now().UnixNano())
	ctx, end := context.WithCancel(context.Background())
	defer end()
	arm, lookups, warned := pricingAt(t, true, end)
	id := e.loseUploadsManifestResponse(t, src, prefix, func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
		return e.createUpload(t, src, "--prefix", prefix, "--project", "p")
	})

	arm()
	start := time.Now()
	out, err := e.createUploadContext(ctx, t, src, "--prefix", prefix, "--project", "p", "--resume", "--upload-id", id)
	took := time.Since(start)
	t.Logf("the run took %v; the Price List had %d lookups; its error: %v\n%s", took, lookups.Load(), err, out)
	require.Positive(t, lookups.Load(), "the record asked the Price List for no live price: %s", out)
	assert.Less(t, took, costPricingBound/2, "the command's end didn't cut the record's live prices short")
	assert.Contains(t, out, "already completed", "the resume found the upload stored")
	assert.Contains(t, warned(), "priced from CargoShip's built-in table", "the record says its prices are the table's")
	assert.Len(t, ledgerEntriesOf(t, id), 1, "the record is made, once: %s", out)
}

// TestGhostshipRun_ASlowPriceListDoesntRefuseAHealthyGate pins the #3090
// review, 3. #2987's bound of a cycle's budget gate covered the whole of
// the gate, its live prices and its reservation's calls with its read of
// the store, so a Price List slower than the bound had a gate whose store
// answered at once refused, as one whose store didn't answer. It bounds
// the read of the store only now: the prices keep their own bound, and the
// dated table after it. Here the bound ends as the gate's first lookup
// reaches the Price List (#3050), which answers it with an error: the cycle
// is let through, priced from the table, stores its upload, and records it.
func TestGhostshipRun_ASlowPriceListDoesntRefuseAHealthyGate(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	writer := fmt.Sprintf("w-3090-%d", time.Now().UnixNano()%100000)
	runBudgetCmd(t, "set", writer, "--cost", "1000") // the gate prices what it lets through
	src := budgetSource(t)
	prefix := fmt.Sprintf("ghostship-3090-%d", time.Now().UnixNano())
	stall := recordBoundAtStall(t, time.Minute)
	arm, lookups, warned := pricingAt(t, false, stall)
	arm()

	var buf bytes.Buffer
	c := NewGhostshipCmd()
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SilenceUsage = true
	c.SetArgs([]string{"run", src, "s3://" + e.bucket + "/" + prefix, "--writer-id", writer, "--once", "--region", testRegion})
	err := c.Execute()
	out := buf.String()
	t.Logf("the Price List had %d lookups; the run's error: %v\n%s", lookups.Load(), err, out)
	require.Positive(t, lookups.Load(), "the gate asked the Price List for no live price: %s", out)
	require.NoError(t, err, "a gate whose store answered lets the cycle through: %s", out)
	assert.NotContains(t, out, "could not be re-read", "the store answered")
	assert.Contains(t, warned(), "priced from CargoShip's built-in table", "the gate says its prices are the table's")
	ids := syncUploadIDs(t, e, pipeline.WriterPrefix(prefix, writer))
	require.Len(t, ids, 1, "the cycle's upload is stored: %s", out)
	assert.Len(t, ledgerEntriesOf(t, ids[0]), 1, "and recorded: %s", out)
}
