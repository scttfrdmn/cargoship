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

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// storeStall is an endpoint in front of the emulator that holds writes to
// an s3:// budget store (stalledStoreSaves).
type storeStall struct {
	held    atomic.Int64 // the writes it held
	mu      sync.Mutex
	first   time.Time // when it held the first; zero before
	release func()    // lets the held writes through
}

// sinceFirst is how long ago s held its first write.
func (s *storeStall) sinceFirst(t *testing.T) time.Duration {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.False(t, s.first.IsZero(), "the store held no write")
	return time.Since(s.first)
}

// stalledStoreSaves puts an endpoint in front of the emulator that holds
// each write to the s3:// budget store under storePrefix made once the run
// has ended, until release: every one, as its cost record and its budget
// gate's reservation make them, or, with only, those whose path ends so.
// Unless sig is nil, it swaps the commands' signal handler for one that
// receives sig as the first such write reaches the endpoint. The handler
// arms the endpoint as the run's end looks for a signal, the first time its
// caught is called, as stalledPricing's does. A held write whose client gives
// up on it never reaches the store.
func stalledStoreSaves(t *testing.T, storePrefix, only string, sig os.Signal) *storeStall {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var (
		ch    chan os.Signal
		armed atomic.Bool
		sent  atomic.Bool
		once  sync.Once
	)
	s := &storeStall{}
	done := make(chan struct{})
	s.release = func() { once.Do(func() { close(done) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if armed.Load() && r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/"+storePrefix+"/") &&
			strings.HasSuffix(r.URL.Path, only) {
			s.held.Add(1)
			if sent.CompareAndSwap(false, true) {
				s.mu.Lock()
				s.first = time.Now()
				if sig != nil {
					ch <- sig
				}
				s.mu.Unlock()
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
	t.Cleanup(s.release) // first: the held writes end, so Close returns
	useEndpoint(t, srv.URL)
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		c := make(chan os.Signal, 1)
		s.mu.Lock()
		ch = c
		s.mu.Unlock()
		ctx, caught, stop := cancelOnSignals(parent, c, func() {})
		var armOnce sync.Once
		return ctx, func() os.Signal {
			armOnce.Do(func() { armed.Store(true) })
			return caught()
		}, stop
	}
	return s
}

// reservationsKey is where the s3:// budget store under storePrefix keeps
// the budget gate's reservations.
func reservationsKey(storePrefix string) string { return storePrefix + "/accrual/v1/reservations.json" }

// storedReservation is what a test reads of one of the budget gate's
// reservations.
type storedReservation struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	UploadID  string    `json:"upload_id"`
	Left      time.Time `json:"left"`
	Stored    time.Time `json:"stored"`
	Completed time.Time `json:"completed"`
	Location  string    `json:"location"`
}

// reservationsIn is the budget gate's reservations the s3:// budget store
// under storePrefix holds, read from the emulator itself.
func (e *uploadEmulator) reservationsIn(t *testing.T, storePrefix string) []storedReservation {
	t.Helper()
	var doc struct {
		Reservations []storedReservation `json:"reservations"`
	}
	require.NoError(t, json.Unmarshal(e.object(t, reservationsKey(storePrefix)), &doc))
	return doc.Reservations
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
		t.Fatalf("the run was held %v, past costRecordBound %v: its saves to the store weren't bounded:\n%s",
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

// shortEndBound shortens costEndBound to d for t.
func shortEndBound(t *testing.T, d time.Duration) {
	t.Helper()
	prev := costEndBound
	costEndBound = d
	t.Cleanup(func() { costEndBound = prev })
}

// stopSlack is what a bounded run's end may take past its bound: the
// output, and the command's return.
const stopSlack = 5 * time.Second

// gatedWriters are the writers whose cost the budget gate's manager records
// (TestWriters_ABudgetGatesStoreSavesAreBounded): each returns the run to
// make, of a project p.
var gatedWriters = []struct {
	name string
	run  func(t *testing.T, e *uploadEmulator) func() (string, error)
}{
	{"sync", func(t *testing.T, e *uploadEmulator) func() (string, error) {
		src := writeSourceTree(t, lostCostFiles)
		prefix := fmt.Sprintf("gate-store-sync-2754-%d", time.Now().UnixNano())
		return func() (string, error) { return syncOut(t, e, src, prefix, "--project", "p") }
	}},
	{"resume", func(t *testing.T, e *uploadEmulator) func() (string, error) {
		src := interruptedSource(t)
		prefix := fmt.Sprintf("gate-store-resume-2754-%d", time.Now().UnixNano())
		id := fmt.Sprintf("20261222-%016x", time.Now().UnixNano())
		e.interruptedPipelineUpload(t, src, prefix, id, "p")
		return func() (string, error) { return runResumeCmd(t, id) }
	}},
	{"migrate", func(t *testing.T, e *uploadEmulator) func() (string, error) {
		key := fmt.Sprintf("legacy/gate-store-2754-%d.tar.gz", time.Now().UnixNano())
		putLegacyArchive(t, e, key, migrateSource("proj"))
		prefix := fmt.Sprintf("gate-store-migrate-2754-%d", time.Now().UnixNano())
		return func() (string, error) { return e.runMigrate(t, key, prefix, "--project", "p") }
	}},
}

// gateBudgets are the budgets a gate reserves for, each with the signal a
// test stops its run with: a volume quota's, since #2947, and a cost
// budget's, since #2944.
var gateBudgets = []struct {
	name string
	args []string
	sig  os.Signal
}{
	{"volume", []string{"--volume", "1"}, syscall.SIGINT},
	{"cost", []string{"--cost", "1000"}, syscall.SIGTERM},
}

// requireLeftReservation requires that the s3:// budget store under
// storePrefix still holds the one reservation of project p the run's gate
// made, which out names the way to remove: `budget release` with its own id.
func requireLeftReservation(t *testing.T, e *uploadEmulator, storePrefix, out string) {
	t.Helper()
	rs := e.reservationsIn(t, storePrefix)
	require.Len(t, rs, 1, "the gate's reservation was released, or never made: %s", out)
	assert.Equal(t, "p", rs[0].Project)
	assert.Contains(t, out, "was cut short", "the run says its end was cut short")
	assert.Contains(t, out, cost.ReleaseCommand(rs[0].ID), "the way to remove the reservation, by its own id")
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
//
// #2991: and the budget gate's reservation, which a cost budget's gate has
// made since #2944 and a volume quota's since #2947, is marked unrecorded
// and left as the run ends, each write bounded by reservationCallBound
// (30 s) on its own: the store that held the record held the run another
// minute. After the signal, those writes end within costRecordBound of it,
// and after a record that ran out of its bound, within costEndBound of the
// record's end (#2989 review, round 3), which they share. The reservation
// is left as the store last held it, never released, and the run says how
// to remove it.
func TestWriters_ABudgetGatesStoreSavesAreBounded(t *testing.T) {
	for _, tc := range gatedWriters {
		for _, b := range gateBudgets {
			t.Run(tc.name+"/"+b.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				storePrefix := useS3BudgetStore(t, e)
				runBudgetCmd(t, append([]string{"set", "p"}, b.args...)...) // the gate has a budget to enforce
				run := tc.run(t, e)
				shortRecordBound(t, 3*time.Second)
				shortEndBound(t, time.Second)
				stall := stalledStoreSaves(t, storePrefix, "", b.sig)
				out, took, err := boundedRun(t, 20*time.Second, stall.release, run)
				since := stall.sinceFirst(t)
				t.Logf("the run took %v, %v since the signal; the store held %d writes", took, since, stall.held.Load())
				assert.Less(t, since, costRecordBound+costEndBound+stopSlack, "the run's end wasn't bounded from the signal: %s",
					out)
				require.NoError(t, err, "the run's own exit code: %s", out)
				assert.Contains(t, out, "cost tracking failed", "the run warns that its cost wasn't saved")
				assert.Contains(t, out, "but its cost isn't recorded, as the warning above says. The run stopped there")
				requireLeftReservation(t, e, storePrefix, out)
			})
		}
	}
}

// endWriters are an upload, whose record loads its own manager, and a
// sync, whose record is the gate's manager's: each returns the run to make,
// of a project p.
var endWriters = []struct {
	name string
	run  func(t *testing.T, e *uploadEmulator) func() (string, error)
}{
	{"upload", func(t *testing.T, e *uploadEmulator) func() (string, error) {
		src := writeSourceTree(t, lostCostFiles)
		prefix := fmt.Sprintf("gate-end-upload-2991-%d", time.Now().UnixNano())
		return func() (string, error) { return gatedUpload(t, e, src, prefix, "--project", "p") }
	}},
	gatedWriters[0], // sync
}

// TestWriters_AGatesFinalWritesShareTheStopBound pins #2991's two bounds
// apart, for an upload and a sync. With the record saved, and only the
// reservation's writes held, a signal bounds them: the record's mark on the
// reservation and its release end within costRecordBound of the signal,
// where each waited reservationCallBound. With no signal, a record that ran
// out of its bound ends them within costEndBound of its end (#2989 review,
// round 3).
func TestWriters_AGatesFinalWritesShareTheStopBound(t *testing.T) {
	for _, w := range endWriters {
		for _, tc := range []struct {
			name, only string
			sig        os.Signal
			said       string
		}{
			{"a signal, the reservations' writes held", "/accrual/v1/reservations.json", syscall.SIGTERM,
				"the upload is complete, and its cost is recorded. The run stopped there"},
			{"no signal, the record out of its bound", "", nil, "cost tracking failed"},
		} {
			t.Run(w.name+"/"+tc.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				storePrefix := useS3BudgetStore(t, e)
				runBudgetCmd(t, "set", "p", "--volume", "1")
				run := w.run(t, e)
				shortRecordBound(t, 3*time.Second)
				shortEndBound(t, time.Second)
				stall := stalledStoreSaves(t, storePrefix, tc.only, tc.sig)
				out, took, err := boundedRun(t, 20*time.Second, stall.release, run)
				since := stall.sinceFirst(t)
				t.Logf("the run took %v, %v since the store held its first write; the store held %d writes", took, since,
					stall.held.Load())
				assert.Less(t, since, costRecordBound+costEndBound+stopSlack, "the run's end wasn't bounded: %s", out)
				require.NoError(t, err, "the run's own exit code: %s", out)
				assert.Contains(t, out, tc.said)
				requireLeftReservation(t, e, storePrefix, out)
			})
		}
	}
}

// TestWriters_ARecordOutOfItsBoundStillMarksItsReservation pins the #2989
// review, round 3, 2. A record that ran out of its bound made its hold due
// at once (#2991), so the reservation's unrecorded mark, the completed
// upload's location, was cut untried, and so was its leave: the store held
// the reservation as a running upload's, which a later gate's refusal
// points to a resume, not to `budget reconcile --adopt`. With only the
// record's save held, the mark and the leave are tried within costEndBound
// of the record's end, and the store takes them.
func TestWriters_ARecordOutOfItsBoundStillMarksItsReservation(t *testing.T) {
	for _, w := range endWriters {
		t.Run(w.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			storePrefix := useS3BudgetStore(t, e)
			runBudgetCmd(t, "set", "p", "--volume", "1")
			run := w.run(t, e)
			shortRecordBound(t, 3*time.Second)
			shortEndBound(t, 2*time.Second)
			stall := stalledStoreSaves(t, storePrefix, "/projects/p.json", nil)
			out, took, err := boundedRun(t, 20*time.Second, stall.release, run)
			since := stall.sinceFirst(t)
			t.Logf("the run took %v, %v since the store held the record's save", took, since)
			assert.Less(t, since, costRecordBound+costEndBound+stopSlack, "the run's end wasn't bounded: %s", out)
			require.NoError(t, err, "the run's own exit code: %s", out)
			assert.Contains(t, out, "cost tracking failed", "the record ran out of its bound")
			assert.NotContains(t, out, "was cut short", "the store answered the reservation's writes")
			rs := e.reservationsIn(t, storePrefix)
			require.Len(t, rs, 1, "the gate's reservation: %s", out)
			r := rs[0]
			assert.Equal(t, "p", r.Project)
			assert.False(t, r.Completed.IsZero(), "marked a completed upload's, which no record counts: %s", out)
			assert.NotEmpty(t, r.Location, "with where it is stored, which `budget reconcile --adopt` records")
			assert.False(t, r.Left.IsZero(), "left as the run ended")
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
