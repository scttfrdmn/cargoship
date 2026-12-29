//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// storeProxy is an endpoint in front of the emulator that hands each
// request to the s3:// budget store under storePrefix to handle, with the
// body it read, and forwards every other. It returns once its endpoint is
// the commands'.
func storeProxy(t *testing.T, storePrefix string, handle func(r *http.Request, body []byte)) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/"+storePrefix+"/") {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			handle(r, body)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
}

// signalOnStored swaps the commands' signal handler for one that receives
// sig as the first write of the budget gate's reservations that marks one
// stored reaches the s3:// store under storePrefix: as a run's upload has
// completed, before its cost record starts. That write is held for hold,
// so the record starts past the signal. The first save of project p's
// record after it is held until record past the signal, then let through.
// It returns when the signal was sent, zero before.
func signalOnStored(t *testing.T, storePrefix string, sig os.Signal, hold, record time.Duration) func() time.Time {
	t.Helper()
	var (
		mu    sync.Mutex
		ch    chan os.Signal
		sent  time.Time
		saved bool
	)
	storeProxy(t, storePrefix, func(r *http.Request, body []byte) {
		if r.Method != http.MethodPut {
			return
		}
		mu.Lock()
		at := sent
		switch {
		case at.IsZero() && strings.HasSuffix(r.URL.Path, "/accrual/v1/reservations.json"):
			var doc struct {
				Reservations []storedReservation `json:"reservations"`
			}
			if json.Unmarshal(body, &doc) != nil {
				break
			}
			for _, res := range doc.Reservations {
				if !res.Stored.IsZero() && ch != nil {
					sent = time.Now()
					ch <- sig
					mu.Unlock()
					time.Sleep(hold)
					return
				}
			}
		case !at.IsZero() && !saved && strings.HasSuffix(r.URL.Path, "/projects/p.json"):
			saved = true
			mu.Unlock()
			time.Sleep(time.Until(at.Add(record)))
			return
		}
		mu.Unlock()
	})
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		c := make(chan os.Signal, 1)
		mu.Lock()
		ch = c
		mu.Unlock()
		return cancelOnSignals(parent, c, func() {})
	}
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return sent
	}
}

// TestCreateUpload_ARecordsEndBoundsTheDirectoriesASignalKeptFromStarting
// pins the #2989 review, round 4. A create upload of two directories holds
// a reservation for each, in one group. A SIGTERM arrives as the first
// directory's upload completes, before its record starts, and the record
// lands past the signal's costRecordBound. Its own hold's release had
// costEndBound from the record's end (round 3), but the second directory's
// hold, which the signal kept from starting, ends as the run returns, and
// had no record of its own: its release was cut untried, and the store kept
// its reservation, counted, until it lapsed. A record's end bounds every
// hold of its group.
func TestCreateUpload_ARecordsEndBoundsTheDirectoriesASignalKeptFromStarting(t *testing.T) {
	e := newUploadEmulator(t)
	storePrefix := useS3BudgetStore(t, e)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	first, second := writeSourceTree(t, lostCostFiles), writeSourceTree(t, lostCostFiles)
	shortRecordBound(t, 3*time.Second)
	shortEndBound(t, 2*time.Second)
	sent := signalOnStored(t, storePrefix, syscall.SIGTERM, 1500*time.Millisecond, costRecordBound+800*time.Millisecond)
	prefix := fmt.Sprintf("create-end-2989-%d", time.Now().UnixNano())
	out, took, err := boundedRun(t, 20*time.Second, func() {}, func() (string, error) {
		return e.createUpload(t, first, second, "--prefix", prefix, "--project", "p")
	})
	require.False(t, sent().IsZero(), "the signal was sent: %s", out)
	t.Logf("the run took %v, %v since the signal", took, time.Since(sent()))
	require.Error(t, err, "the signal stopped the run before the second directory: %s", out)
	assert.ErrorContains(t, err, "Not started (upload without --resume): "+second)
	assert.Contains(t, out, "SIGTERM arrived after upload", "the signal came as the first directory's upload completed")
	assert.NotContains(t, out, "cost tracking", "the first directory's record landed: %s", out)
	assert.NotContains(t, out, "was cut short", "the store answered every write of the reservations")
	assert.Empty(t, e.reservationsIn(t, storePrefix), "both directories' reservations released: %s", out)
}

// TestRecordResumeCost_BooksItsSweepBeforeItMarksTheHold pins the #2989
// review, round 4, for a resume's record. It booked what the resume's
// sweep deleted after it marked the run's hold recorded, which is the
// record's end (cost.BudgetHold.EndBy): the deletion took from the bound
// that end gave the hold's release. It is booked within the record now,
// so the hold's mark, the reservations' write, is the record's last.
func TestRecordResumeCost_BooksItsSweepBeforeItMarksTheHold(t *testing.T) {
	e := newUploadEmulator(t)
	storePrefix := useS3BudgetStore(t, e)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	var (
		mu   sync.Mutex
		puts []string
	)
	storeProxy(t, storePrefix, func(r *http.Request, _ []byte) {
		if r.Method == http.MethodPut {
			mu.Lock()
			puts = append(puts, r.URL.Path)
			mu.Unlock()
		}
	})
	ctx := context.Background()
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	var warn bytes.Buffer
	holds, err := enforceBudgetCapsEach(ctx, &warn, mgr, "p", cargoconfig.StorageClassGlacierIR, testRegion,
		budgetLoad{sizeGB: 1e-6, objects: 2})
	require.NoError(t, err, warn.String())
	require.Len(t, holds, 1)
	hold := holds[0]
	t.Cleanup(func() { _ = hold.Release() })
	require.NoError(t, hold.Name("up-r"))
	require.NoError(t, hold.Stored())
	mu.Lock()
	before := len(puts)
	mu.Unlock()

	recorded := recordResumeCost(ctx, &warn, nil, completedCost{projectID: "p", storageClass: "GLACIER_IR",
		region: testRegion, uploadID: "up-r", bytes: 300, stored: 200, objects: 2, location: "s3://" + e.bucket + "/p",
		hold: hold, completed: true},
		&pipeline.Result{ReplacedDeleted: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassGlacierIr: {Bytes: 4096, Stored: 200, Objects: 1}}})
	require.Equal(t, costRecorded, recorded, warn.String())
	assert.Contains(t, warn.String(), "of the objects the resume removed", "the sweep's deletion is booked")
	mu.Lock()
	record := append([]string(nil), puts[before:]...)
	mu.Unlock()
	require.NotEmpty(t, record)
	t.Logf("the record's writes: %q", record)
	assert.True(t, strings.HasSuffix(record[len(record)-1], "/accrual/v1/reservations.json"),
		"the hold's mark is the record's last write, after the sweep's deletion: %q", record)
	assert.Equal(t, 1, countSuffix(record, "/accrual/v1/reservations.json"), "the one mark: %q", record)
}

// countSuffix is how many of paths end with suffix.
func countSuffix(paths []string, suffix string) int {
	n := 0
	for _, p := range paths {
		if strings.HasSuffix(p, suffix) {
			n++
		}
	}
	return n
}
