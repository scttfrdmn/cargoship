//go:build integration

package cmd

import (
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

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #2992: `create upload` recorded each directory's cost through the budget
// gate's manager, loaded under the command's context, which nothing times
// out, so a budget store that took the record's save and never answered
// held the run after its upload until the user killed it, and it printed
// nothing. #2754 review, round 3, bounded sync's, resume's and migrate's.

// createRecordStall is an endpoint in front of the emulator that holds the
// writes to an s3:// budget store a `create upload`'s cost record makes
// (stalledCreateRecord).
type createRecordStall struct {
	held    atomic.Int64 // the writes it held
	mu      sync.Mutex
	first   time.Time // when it held the first; zero before
	release func()    // lets the held writes go, unanswered
}

// sinceFirst is how long ago s held its first write.
func (s *createRecordStall) sinceFirst(t *testing.T) time.Duration {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.False(t, s.first.IsZero(), "the store held no write")
	return time.Since(s.first)
}

// stalledCreateRecord puts an endpoint in front of the emulator that holds
// each write to the s3:// budget store under storePrefix but to its
// reservations, as a cost record makes them, until the run gives up on it,
// or release, and then answers it 503: none is stored. Unless armed, it
// holds none before the run writes anything else, as it stores its data;
// a run that stores nothing, as one that finds its upload completed, is
// held from its first. With all, once it holds one, it holds every write to
// the store after it, the reservations' too, as a store that stopped
// answering does.
func stalledCreateRecord(t *testing.T, storePrefix string, armed, all bool) *createRecordStall {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var (
		arm     atomic.Bool
		stopped atomic.Bool
		once    sync.Once
	)
	arm.Store(armed)
	s := &createRecordStall{}
	done := make(chan struct{})
	s.release = func() { once.Do(func() { close(done) }) }
	store := "/" + storePrefix + "/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			switch inStore := strings.Contains(r.URL.Path, store); {
			case !inStore:
				arm.Store(true) // the run stores its data: the store's next writes are its record's
			case all && stopped.Load() || arm.Load() && !strings.HasSuffix(r.URL.Path, "/reservations.json"):
				stopped.Store(true)
				s.held.Add(1)
				s.mu.Lock()
				if s.first.IsZero() {
					s.first = time.Now()
				}
				s.mu.Unlock()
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
	t.Cleanup(s.release) // first: the held writes end, so Close returns
	useEndpoint(t, srv.URL)
	return s
}

// TestCreateUpload_ACostRecordIsBounded pins #2992. A one-directory `create
// upload --project p` under a volume quota, its budget store an s3:// one
// that stops answering its cost record's writes, ends within
// costRecordBound of the record's first write, and costEndBound after it:
// the record fails, loudly, and the gate's reservation is left, never
// released, erring high, with `budget reconcile --adopt` as the way to
// record the upload. The run keeps its own exit code: its data is stored.
func TestCreateUpload_ACostRecordIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name string
		all  bool // every write to the store held, from the record's first
	}{
		{"the record's writes held", false},
		{"every write held, from the record's first", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			storePrefix := useS3BudgetStore(t, e)
			runBudgetCmd(t, "set", "p", "--volume", "1") // the gate reserves what it lets through
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("create-record-2992-%d", time.Now().UnixNano())
			shortRecordBound(t, 3*time.Second)
			shortEndBound(t, time.Second)
			stall := stalledCreateRecord(t, storePrefix, false, tc.all)
			out, took, err := boundedRun(t, 20*time.Second, stall.release, func() (string, error) {
				return e.createUpload(t, src, "--prefix", prefix, "--project", "p")
			})
			since := stall.sinceFirst(t)
			t.Logf("the run took %v, %v since the store held the record's first write; it held %d writes:\n%s",
				took, since, stall.held.Load(), out)
			assert.Less(t, since, costRecordBound+costEndBound+stopSlack, "the record wasn't bounded: %s", out)
			require.NoError(t, err, "the run's own exit code: its data is stored: %s", out)
			assert.Contains(t, out, "cost tracking failed", "the run says its cost wasn't recorded")
			assert.Contains(t, out, "is complete, but no record counts it, so its budget reservation stays",
				"and what still counts the upload")
			assert.Contains(t, out, "cargoship budget reconcile", "with the command that records it")
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1, out)
			assert.Empty(t, ledgerEntriesOf(t, ms[0].UploadID), "no record counts the upload: %s", out)
			rs := e.reservationsIn(t, storePrefix)
			require.Len(t, rs, 1, "the gate's reservation is left, never released: %s", out)
			assert.Equal(t, "p", rs[0].Project)
			if tc.all {
				// The store took none of the reservation's last writes.
				assert.Contains(t, out, "was cut short", "the run says its end was cut short")
				assert.Contains(t, out, cost.ReleaseCommand(rs[0].ID), "the way to remove the reservation, by its own id")
				return
			}
			assert.NotContains(t, out, "was cut short", "the store answered the reservation's writes")
			assert.False(t, rs[0].Completed.IsZero(), "marked a completed upload's, which no record counts: %+v", rs[0])
			assert.Equal(t, cost.UploadLocation(e.bucket, prefix), rs[0].Location,
				"with where it is stored, which `budget reconcile --adopt` records")
			assert.False(t, rs[0].Left.IsZero(), "left as the run ended: %+v", rs[0])
		})
	}
}

// TestResumes_ARecordOfAnUploadFoundCompletedIsBounded pins #2992 for the
// record a resume makes of an upload it finds completed, which nothing
// recorded (#1934): the run that stored it lost the response to its final
// manifest's write. `create upload --resume` recorded it through the
// gate's manager, and `upload --resume` through one it loaded, each under
// the command's context, so a store that never answered its save held the
// run as the others did. It fails within costRecordBound now, loudly, and
// the run says there is nothing to upload.
func TestResumes_ARecordOfAnUploadFoundCompletedIsBounded(t *testing.T) {
	uploadFirst := func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
		return e.upload(t, src, prefix, "--project", "p")
	}
	uploadResume := func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
		return e.upload(t, src, prefix, "--project", "p", "--resume")
	}
	for _, tc := range []struct {
		name   string
		first  func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error)
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
		// marked marks the upload's local state completed first, as a run
		// that found the upload stored, and couldn't record it, leaves it.
		marked bool
	}{
		{name: "create upload --resume",
			first: func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
				return e.createUpload(t, src, "--prefix", prefix, "--project", "p")
			},
			resume: func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
				return e.createUpload(t, src, "--prefix", prefix, "--project", "p", "--resume", "--upload-id", id)
			}},
		{name: "upload --resume", first: uploadFirst, resume: uploadResume},
		{name: "upload --resume of a state marked completed", first: uploadFirst, resume: uploadResume, marked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			storePrefix := useS3BudgetStore(t, e)
			runBudgetCmd(t, "set", "p", "--volume", "1")
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("found-record-2992-%d", time.Now().UnixNano())
			id := e.loseUploadsManifestResponse(t, src, prefix, tc.first)
			if tc.marked {
				require.NoError(t, resume.MarkCompleted(id))
			}
			shortRecordBound(t, 3*time.Second)
			stall := stalledCreateRecord(t, storePrefix, true, false)
			out, took, err := boundedRun(t, 20*time.Second, stall.release, func() (string, error) {
				return tc.resume(t, e, src, prefix, id)
			})
			since := stall.sinceFirst(t)
			t.Logf("the run took %v, %v since the store held the record's first write; it held %d writes:\n%s",
				took, since, stall.held.Load(), out)
			assert.Less(t, since, costRecordBound+stopSlack, "the record wasn't bounded: %s", out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "already completed", "the resume found the upload stored")
			assert.Contains(t, out, "cost tracking failed", "the run says its record failed")
			assert.Empty(t, ledgerEntriesOf(t, id), "no record counts the upload: %s", out)
		})
	}
}

// TestCreateUpload_EachDirectorysRecordHasItsOwnBound pins how #2992 bounds
// a `create upload` of several directories: each directory's record loads a
// manager of its own, bounded by costRecordBound, as an upload's does, and
// not the budget gate's, which every directory's record was made by. A
// bound of the gate's manager from the first record on would have ended its
// store for the record of every later directory that ran past it. Here the
// second directory's upload starts past the bound of the first's record,
// and both are recorded, and their reservations released.
func TestCreateUpload_EachDirectorysRecordHasItsOwnBound(t *testing.T) {
	e := newUploadEmulator(t)
	storePrefix := useS3BudgetStore(t, e)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	first := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test first directory\n"})
	second := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test second directory\n"})
	prefix := fmt.Sprintf("create-dirs-2992-%d", time.Now().UnixNano())
	shortRecordBound(t, 2*time.Second)

	// The second directory's first data write waits past the bound of the
	// first directory's record, which the store's first write but to its
	// reservations, once the first directory's data is stored, starts.
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var stored, recorded, delayed atomic.Bool
	store := "/" + storePrefix + "/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			switch inStore := strings.Contains(r.URL.Path, store); {
			case !inStore && recorded.Load() && delayed.CompareAndSwap(false, true):
				time.Sleep(costRecordBound + time.Second)
			case !inStore:
				stored.Store(true)
			case stored.Load() && !strings.HasSuffix(r.URL.Path, "/reservations.json"):
				recorded.Store(true)
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)

	out, err := e.createUpload(t, first, second, "--prefix", prefix, "--project", "p")
	require.NoError(t, err, out)
	require.True(t, delayed.Load(), "the second directory's upload wasn't delayed: %s", out)
	assert.NotContains(t, out, "cost tracking failed", "each record is made: %s", out)
	assert.NotContains(t, out, "budget check", "and each reservation's writes: %s", out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2, out)
	for _, m := range ms {
		assert.NotEmpty(t, ledgerEntriesOf(t, m.UploadID), "upload %s is recorded: %s", m.UploadID, out)
	}
	assert.Empty(t, e.reservationsIn(t, storePrefix), "each directory's reservation is released: %s", out)
}
