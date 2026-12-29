//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stalledStoreSaves puts an endpoint in front of the emulator that holds
// each write to the s3:// budget store under storePrefix made once the run
// has ended, as its cost record makes, until release, and swaps the
// commands' signal handler for one that receives sig as the first such
// write reaches the endpoint. The handler arms the endpoint as the run's
// end looks for a signal, the first time its caught is called, as
// stalledPricing's does. It returns how many writes the endpoint held.
//
// It doesn't hold the budget gate's reservations' writes
// (accrual/v1/reservations.json), which the record doesn't make: since
// #2947 a volume quota's gate reserves, as a cost budget's has since
// v0.56.0 (#2880), and each of those writes is bounded on its own, by the
// reservation call bound (30 s), not by costRecordBound.
func stalledStoreSaves(t *testing.T, storePrefix string, sig os.Signal) (held *atomic.Int64, release func()) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var (
		mu    sync.Mutex
		ch    chan os.Signal
		armed atomic.Bool
		sent  atomic.Bool
		once  sync.Once
	)
	held = new(atomic.Int64)
	done := make(chan struct{})
	release = func() { once.Do(func() { close(done) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if armed.Load() && r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/"+storePrefix+"/") &&
			!strings.HasSuffix(r.URL.Path, "/accrual/v1/reservations.json") {
			held.Add(1)
			if sent.CompareAndSwap(false, true) {
				mu.Lock()
				ch <- sig
				mu.Unlock()
			}
			select {
			case <-r.Context().Done():
				return
			case <-done:
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(release) // first: the held writes end, so Close returns
	useEndpoint(t, srv.URL)
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		c := make(chan os.Signal, 1)
		mu.Lock()
		ch = c
		mu.Unlock()
		ctx, caught, stop := cancelOnSignals(parent, c, func() {})
		var armOnce sync.Once
		return ctx, func() os.Signal {
			armOnce.Do(func() { armed.Store(true) })
			return caught()
		}, stop
	}
	return held, release
}

// boundedRun runs run, and fails t if it hasn't returned within limit: it
// then releases what holds it, so it returns before the test ends. It
// returns what run printed, how long it took, and its error.
func boundedRun(t *testing.T, limit time.Duration, release func(), run func() (string, error)) (string, time.Duration, error) {
	t.Helper()
	type ran struct {
		out string
		err error
	}
	done := make(chan ran, 1)
	start := time.Now()
	go func() {
		out, err := run()
		done <- ran{out, err}
	}()
	select {
	case r := <-done:
		return r.out, time.Since(start), r.err
	case <-time.After(limit):
		release()
		r := <-done
		t.Fatalf("the run was held %v, past costRecordBound %v: the record's save to the store wasn't bounded:\n%s",
			limit, costRecordBound, r.out)
		return r.out, time.Since(start), r.err
	}
}

// useS3BudgetStore points the budget store at a fresh s3:// store in e's
// bucket, and returns its prefix.
func useS3BudgetStore(t *testing.T, e *uploadEmulator) string {
	t.Helper()
	storePrefix := fmt.Sprintf("budgets-2754-%d", time.Now().UnixNano())
	t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://"+e.bucket+"/"+storePrefix)
	return storePrefix
}

// shortRecordBound shortens costRecordBound to d for t.
func shortRecordBound(t *testing.T, d time.Duration) {
	t.Helper()
	prev := costRecordBound
	costRecordBound = d
	t.Cleanup(func() { costRecordBound = prev })
}

// TestWriters_ABudgetGatesStoreSavesAreBounded pins the #2754 review, round
// 3, 1. Without --ignore-budget, sync, `cargoship resume` and migrate record
// their cost through the budget gate's manager, whose s3:// store keeps the
// context it was loaded with, the command's, which nothing bounds: a store
// that took the record's save and never answered held the run, past the
// signal its handler held, until a supervisor's SIGKILL lost the record.
// The gate's manager is loaded under a context the held signal can't
// cancel, which the record bounds by costRecordBound: the save fails, which
// the run warns of, and the run ends with its own exit code.
func TestWriters_ABudgetGatesStoreSavesAreBounded(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, e *uploadEmulator) (func() (string, error), string)
	}{
		{"sync", func(t *testing.T, e *uploadEmulator) (func() (string, error), string) {
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("gate-store-sync-2754-%d", time.Now().UnixNano())
			return func() (string, error) { return syncOut(t, e, src, prefix, "--project", "p") }, ""
		}},
		{"resume", func(t *testing.T, e *uploadEmulator) (func() (string, error), string) {
			src := interruptedSource(t)
			prefix := fmt.Sprintf("gate-store-resume-2754-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261222-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "p")
			return func() (string, error) { return runResumeCmd(t, id) }, id
		}},
		{"migrate", func(t *testing.T, e *uploadEmulator) (func() (string, error), string) {
			key := fmt.Sprintf("legacy/gate-store-2754-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, migrateSource("proj"))
			prefix := fmt.Sprintf("gate-store-migrate-2754-%d", time.Now().UnixNano())
			return func() (string, error) { return e.runMigrate(t, key, prefix, "--project", "p") }, ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			storePrefix := useS3BudgetStore(t, e)
			runBudgetCmd(t, "set", "p", "--volume", "1") // the gate has a budget to enforce
			run, _ := tc.run(t, e)
			shortRecordBound(t, 3*time.Second)
			held, release := stalledStoreSaves(t, storePrefix, syscall.SIGINT)
			out, took, err := boundedRun(t, 45*time.Second, release, run)
			t.Logf("the run took %v; the store held %d writes", took, held.Load())
			require.Positive(t, held.Load(), "the record wrote nothing to the store: %s", out)
			assert.Less(t, took, 30*time.Second, "the record's save wasn't bounded")
			require.NoError(t, err, "the run's own exit code: %s", out)
			assert.Contains(t, out, "cost tracking failed", "the run warns that its cost wasn't saved")
			assert.Contains(t, out, "but its cost isn't recorded, as the warning above says. The run stopped there")
		})
	}
}

// lateRecordSaid is what the warning of a signal caught once an upload
// completed says its cost record came to, by what it came to.
var lateRecordSaid = map[string]string{
	"recorded":  "the upload is complete, and its cost is recorded.",
	"untracked": "the upload is complete, and no budget tracks its cost: it names no project, and there is no budget store.",
	"failed":    "the upload is complete, but its cost isn't recorded, as the warning above says.",
}

// TestUpload_ALateSignalSaysWhatTheRecordCameTo pins the #2754 review,
// round 3, 2. A signal caught once an upload completed stopped the run after
// its cost record, and the warning said its cost is recorded, whatever the
// record came to: an upload with no --project, and no budget store, isn't
// recorded, and a record that failed, which its own warning says, recorded
// nothing. The warning says what the record came to now. The run keeps its
// own exit code.
func TestUpload_ALateSignalSaysWhatTheRecordCameTo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
		args  []string
	}{
		{"recorded", useBudgetStore, []string{"--project", "p"}},
		// --ignore-budget: no gate loads a store before the run.
		{"untracked", useBudgetStore, []string{"--ignore-budget"}},
		{"failed", func(t *testing.T) {
			t.Helper()
			path := filepath.Join(t.TempDir(), "budgets.json")
			require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
			t.Setenv("CARGOSHIP_BUDGET_STORE", path)
		}, []string{"--project", "p", "--ignore-budget"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			tc.setup(t)
			killed, _ := signalAfterRun(t, syscall.SIGTERM)
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("late-record-said-2754-%d", time.Now().UnixNano())
			out, err := e.upload(t, src, prefix, tc.args...)
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1, out)
			require.False(t, killed(), out)
			require.NoError(t, err, "the run's own exit code: %s", out)
			assert.Contains(t, out, "⚠️  SIGTERM arrived after upload "+ms[0].UploadID+" completed; "+
				lateRecordSaid[tc.name]+" The run stopped there")
			for name, said := range lateRecordSaid {
				if name != tc.name {
					assert.NotContains(t, out, said)
				}
			}
			if tc.name == "failed" {
				assert.Contains(t, out, "⚠️  cost tracking skipped:", "the warning above")
			}
		})
	}
}

// TestUpload_TheRecordsBudgetAlertOutlivesItsLivePrices pins the #2754
// review, round 3, 3. The record's budget alerts were sent under the
// context its live prices are asked under, which ends at costPricingBound
// and with the signal the run's handler holds: a Price List that stalled
// until the bound, or a signal that cut the prices short, failed the
// webhook's POST, and a budget the upload crossed wasn't notified. The
// alerts are sent under the record's store context now, which neither
// ends.
func TestUpload_TheRecordsBudgetAlertOutlivesItsLivePrices(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  os.Signal
	}{{"bounded", nil}, {"signalled", syscall.SIGTERM}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			alertsStore(t)
			hook, alerts := webhookServer(t)
			t.Setenv("CARGOSHIP_WEBHOOK_URL", hook)
			out, err := runAlerts(t, "configure", "webhook", "--webhook-url", hook)
			require.NoError(t, err, out)
			// The upload's 51 bytes are past 50% of the quota.
			project := "alert-" + tc.name
			runBudgetCmd(t, "set", project, "--volume", "0.00000008", "--volume-alert", "0.5")
			prev := costPricingBound
			costPricingBound = 3 * time.Second
			t.Cleanup(func() { costPricingBound = prev })
			warned, held := stalledPricing(t, tc.sig)
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("record-alert-2754-%d", time.Now().UnixNano())
			out, err = e.upload(t, src, prefix, "--project", project)
			require.NoError(t, err, out)
			require.Positive(t, held.Load(), "the record asked the Price List for no live price: %s", out)
			assert.Contains(t, warned(), "priced from CargoShip's built-in table")
			assert.Positive(t, alerts.Load(), "the volume alert the record calls for wasn't sent:\n%s", out)
		})
	}
}

// uploadJSON runs `cargoship upload SRC s3://bucket/prefix --json ARGS...`
// in-process, and returns its stdout, the JSON, and stderr apart, and its
// error.
func uploadJSON(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--ignore-budget",
		"--json"}, args...))
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage = true
	err = c.Execute()
	return out.String(), errOut.String(), err
}

// TestUpload_ASignalBeforeARequestedStepExitsOne pins the #2754 review,
// round 3, 4. A signal caught once the upload completed stops the run when
// its cost is recorded, before --dvc-auto's and --generate-dvc-files's
// steps, and the run exited 0, with the plain success JSON: a script took
// the run for whole, where #2213 exits 1 for such a step that fails. It
// exits 1 now, with the upload stored, and --json's result names the steps
// in skipped_steps. With no step it asked for skipped, it exits 0, as
// before.
func TestUpload_ASignalBeforeARequestedStepExitsOne(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(dvcDir string) []string
		want []string
	}{
		{"--generate-dvc-files", func(dvcDir string) []string {
			return []string{"--generate-dvc-files", "--dvc-output-dir", dvcDir}
		}, []string{"--generate-dvc-files"}},
		{"none asked for", func(string) []string { return nil }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			killed, _ := signalAfterRun(t, syscall.SIGTERM)
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("signal-steps-2754-%d", time.Now().UnixNano())
			stdout, stderr, err := uploadJSON(t, e, src, prefix, append([]string{"--project", "p"},
				tc.args(t.TempDir())...)...)
			require.False(t, killed(), stderr)
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1, stderr)
			var res struct {
				UploadID     string   `json:"upload_id"`
				SkippedSteps []string `json:"skipped_steps"`
				Error        string   `json:"error"`
				ExitCode     int      `json:"exit_code"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &res), "stdout is one JSON result: %s", stdout)
			assert.Equal(t, ms[0].UploadID, res.UploadID, "the result names the stored upload")
			assert.Equal(t, tc.want, res.SkippedSteps)
			if tc.want == nil {
				require.NoError(t, err, "the run's own exit code: %s", stderr)
				assert.Zero(t, res.ExitCode)
				return
			}
			require.Error(t, err, "a step it asked for was skipped, and it exited 0: %s", stderr)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Equal(t, ExitError, res.ExitCode)
			assert.Contains(t, res.Error, "upload "+ms[0].UploadID+" is stored")
			assert.Contains(t, res.Error, "--generate-dvc-files")
			assert.NotContains(t, err.Error(), "--resume", "an upload that is complete has nothing to resume")
		})
	}
}
