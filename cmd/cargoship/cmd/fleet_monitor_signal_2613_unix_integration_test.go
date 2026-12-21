//go:build integration && unix

package cmd

import (
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetMonitorOnce_StopsOnASignal pins #2613: `fleet monitor --once`
// catches SIGINT and SIGTERM, and a signal during its listing of the writers
// returned the cancellation, which exits 1, the code of an unhealthy fleet,
// so cron couldn't tell an interrupted check from a failed one. It exits 130
// or 143 now, as `ghostship run --once` does (#2392).
func TestFleetMonitorOnce_StopsOnASignal(t *testing.T) {
	e := newUploadEmulator(t)
	monitorWebhook(t)
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "w1", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})

	// Hold the first listing until the signal has come.
	held := make(chan struct{}, 1)
	gate := make(chan struct{})
	var first sync.Once
	endpoint := requestProxy(t, func(r *http.Request) bool { return r.URL.Query().Get("list-type") == "2" },
		func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
			first.Do(func() {
				held <- struct{}{}
				select {
				case <-gate:
				case <-r.Context().Done():
				}
			})
			forward.ServeHTTP(w, r)
		})
	t.Setenv("AWS_ENDPOINT_URL", endpoint)

	var release sync.Once
	out, err := interruptRunWhenHeld(t, held, func() { release.Do(func() { close(gate) }) }, func() (string, error) {
		log := &syncedLog{}
		c := NewFleetCmd()
		c.SetArgs([]string{"monitor", "s3://" + e.bucket + "/nas", "--once", "--threshold", "1h", "--region", testRegion})
		c.SetOut(log)
		c.SetErr(log)
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		return log.String(), err
	})
	require.Error(t, err, out)
	assert.Equal(t, ExitInterrupted, ExitCode(err), "a check SIGINT stopped exits 130, not an unhealthy fleet's 1: %v\n%s", err, out)
	var stopped *InterruptedError
	assert.True(t, errors.As(err, &stopped), "%v", err)
	assert.ErrorContains(t, err, "fleet monitor --once interrupted by SIGINT before its check completed; run it again")
	assert.NotContains(t, err.Error(), "upload", "a fleet check is no upload")
}
