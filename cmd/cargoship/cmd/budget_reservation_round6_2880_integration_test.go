//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #2880 review, round 6 follow-up: a fresh run's failure cleanup removes its
// local resume state (#1244), and a run that left its reservation then said
// to resume it (`cargoship resume ID`), which fails with no state to load,
// and so did another host's gate. And a run whose only PUT went unanswered
// stored nothing as far as it knew (pipeline.Result.StoredData), so its
// reservation was released, though S3 may have stored that PUT, or may yet.

// requireInOrder checks that s holds each of parts, each after the one
// before it.
func requireInOrder(t *testing.T, s string, parts ...string) {
	t.Helper()
	at := 0
	for _, p := range parts {
		i := strings.Index(s[at:], p)
		require.GreaterOrEqual(t, i, 0, "%q, after %q, in:\n%s", p, s[:at], s)
		at += i + len(p)
	}
}

// waysOnWithNoState checks that what, a warning or a gate's refusal naming
// upload id stored under location, gives the ways on of an upload whose
// resume state its cleanup removed: see what S3 holds of it, delete that,
// then release it, and not a resume.
func waysOnWithNoState(t *testing.T, what, location, id string) {
	t.Helper()
	upload := shellarg.Quote(location + "/uploads/" + id)
	assert.NotContains(t, what, "cargoship resume", "no resume can finish it: its resume state is gone")
	requireInOrder(t, what, "removed its resume state", "`cargoship delete "+upload+" --dry-run`",
		"`cargoship delete "+upload+"`", "`cargoship budget release "+id+"`")
}

// otherHostsRefusal is what another host's gate says of the store's
// reservations, once it refuses an upload over project's budget, which it
// lowers to a millionth of a dollar first.
func otherHostsRefusal(t *testing.T, project string) string {
	t.Helper()
	runBudgetCmd(t, "set", project, "--cost", "0.000001")
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	_, err = enforceBudgetCaps(context.Background(), io.Discard, mgr, project, "STANDARD", testRegion,
		budgetLoad{sizeGB: 1, objects: 1})
	var be *cost.BudgetExceededError
	require.ErrorAs(t, err, &be)
	return err.Error()
}

func TestFreshRunsWhoseCleanupRemovedTheirState_AreNotToldToResume(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "resv", "--cost", "1000")
	// #2880 review, round 7: each write's answer lost, which S3 may have
	// stored; one S3 refused stored nothing, and releases.
	lp := newLosingProxy(t, false)
	useEndpoint(t, lp.url)
	prefix := fmt.Sprintf("resv-nostate-%d", time.Now().UnixNano())
	out, err := e.createUpload(t, randomSource(t, 12, 1<<20), "--prefix", prefix, "--project", "resv", "--chunk-size-mb", "5")
	require.Error(t, err, out)
	require.Positive(t, lp.storedCount(), "S3 stored a write whose answer was lost")
	held := heldUploads(t, storeOf(t))
	require.Len(t, held, 1, "a PUT never answered as stored leaves the reservation")
	id := held[0]
	require.False(t, resume.StateExists(id), "the failure cleanup removed the upload's resume state")

	location := cost.UploadLocation(e.bucket, prefix)
	t.Run("the run's warning", func(t *testing.T) { waysOnWithNoState(t, out, location, id) })
	t.Run("another host's gate", func(t *testing.T) { waysOnWithNoState(t, otherHostsRefusal(t, "resv"), location, id) })
}

// losingProxy is a proxy to the emulator that loses the answer to each PUT
// of an upload's data: it forwards the first PUT of a key, so S3 stores
// it, then closes the connection before the answer; each retry's it closes
// without forwarding, or, with refuseRetries, answers with S3's 403
// AccessDenied (#2880 review, round 7).
type losingProxy struct {
	url string

	mu     sync.Mutex
	puts   map[string]int
	stored map[string]bool
}

// storedCount is how many of the keys lp forwarded a PUT of S3 stored.
func (lp *losingProxy) storedCount() int {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	n := 0
	for _, ok := range lp.stored {
		if ok {
			n++
		}
	}
	return n
}

func newLosingProxy(t *testing.T, refuseRetries bool) *losingProxy {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	lp := &losingProxy{puts: map[string]int{}, stored: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/uploads/") {
			proxy.ServeHTTP(w, r)
			return
		}
		lp.mu.Lock()
		lp.puts[r.URL.Path]++
		first := lp.puts[r.URL.Path] == 1
		lp.mu.Unlock()
		if first {
			// No 100 Continue, which the recorder would take for the
			// answer's status.
			r.Header.Del("Expect")
			rec := httptest.NewRecorder()
			proxy.ServeHTTP(rec, r)
			lp.mu.Lock()
			lp.stored[r.URL.Path] = rec.Code == http.StatusOK
			lp.mu.Unlock()
		} else {
			_, _ = io.Copy(io.Discard, r.Body)
			if refuseRetries {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
					`<Message>cargoship-test 2880: refused on the retry</Message></Error>`))
				return
			}
		}
		closeConn(t, w)
	}))
	t.Cleanup(srv.Close)
	lp.url = srv.URL
	return lp
}

func TestARunWhoseOnlyPutWentUnanswered_LeavesItsReservation(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "resv", "--cost", "1000")
	lp := newLosingProxy(t, false)
	useEndpoint(t, lp.url)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "only.dat"), []byte("cargoship-test 2880: one PUT\n"), 0o600))
	prefix := fmt.Sprintf("resv-unanswered-%d", time.Now().UnixNano())

	out, err := gatedUpload(t, e, src, prefix, "--project", "resv")
	require.Error(t, err, out)
	lp.mu.Lock()
	puts := len(lp.puts)
	lp.mu.Unlock()
	require.Equal(t, 1, puts, "the run sent one object's PUT: %s", out)
	require.Equal(t, 1, lp.storedCount(), "and S3 stored it, though no answer reached the run")

	held := heldUploads(t, storeOf(t))
	require.Len(t, held, 1, "a run whose only PUT went unanswered may hold data in S3, so it leaves its reservation: %s", out)
	assert.Contains(t, out, "so its budget reservation stays")
	waysOnWithNoState(t, out, cost.UploadLocation(e.bucket, prefix), held[0])
}
