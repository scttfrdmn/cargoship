package cost

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3044 review, round 5. A gate whose write landed, its answer lost, read
// its own reservation back on its next attempt, holding what it took in of
// a reservation a run of the upload still held, live, and took it in as one
// whose run had stopped writing it, as the gate's own: its run's record, or
// a listing, then released what that run went on storing. And the record a
// hold's run made was dated, in this process's order of what holds take in,
// by the latest record this process made of the upload, so another run's,
// later, settled what a renewal took in after the hold's own record.

// forEachLandingStore runs test as forEachSettleStore does, with land,
// which makes the store's next write of the reservations land and answer
// as a conflict, as S3 answers the SDK's retry of a PUT that landed, its
// answer lost: a local store through racedStore, an S3 store through a
// proxy that answers that PUT's 200 with a 412. land returns whether that
// write was made.
func forEachLandingStore(t *testing.T, test func(t *testing.T, s settleStore, land func() (made func() bool))) {
	t.Helper()
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("S3 store %v", s3Store), func(t *testing.T) {
			s := settleStore{clock: &pinnedClock{at: time.Now().UTC()}, s3: s3Store}
			var land func() func() bool
			if s3Store {
				var armed atomic.Bool
				s.BudgetStore = clockedS3StoreThen(t, s.clock, func(r *http.Response) error {
					if r.Request.Method != http.MethodPut || !strings.HasSuffix(r.Request.URL.Path, "/"+reservationsName) ||
						r.StatusCode != http.StatusOK || !armed.CompareAndSwap(true, false) {
						return nil
					}
					lostAnswer(r)
					return nil
				})
				land = func() func() bool {
					armed.Store(true)
					return func() bool { return !armed.Load() }
				}
			} else {
				base, _ := localTestStore(t)
				r := &raced{landed: true}
				s.BudgetStore = racedStore{localStore: base, r: r}
				land = func() func() bool {
					r.mu.Lock()
					r.armed = true
					r.mu.Unlock()
					return func() bool {
						r.mu.Lock()
						defer r.mu.Unlock()
						return !r.armed
					}
				}
			}
			test(t, s, land)
		})
	}
}

// lostAnswer makes r, the answer to a PUT S3 stored, the 412 S3 gives the
// SDK's retry of it once the first answer was lost.
func lostAnswer(r *http.Response) {
	const body = `<?xml version="1.0" encoding="UTF-8"?>` +
		`<Error><Code>PreconditionFailed</Code><Message>At least one of the pre-conditions you specified did not hold</Message></Error>`
	_ = r.Body.Close()
	r.StatusCode, r.Status = http.StatusPreconditionFailed, "412 Precondition Failed"
	r.Header.Del("ETag")
	r.Header.Set("Content-Type", "application/xml")
	r.Header.Set("Content-Length", fmt.Sprint(len(body)))
	r.ContentLength = int64(len(body))
	r.Body = io.NopCloser(strings.NewReader(body))
}

// TestBudgetHold_ARetriedGateKeepsWhatItsLandedWriteTookInLive is the
// review's first case: a process gates upload up-1 again while its first
// hold of it holds its reservation, live; the second gate's first write,
// which takes the first's in, lands, its answer lost, and its next attempt
// reads it back. What that write took in is still the first's, live, so a
// record the second's run makes a minute later, or a listing, doesn't
// count what the first's run stores after it, and none releases the
// second's reservation.
func TestBudgetHold_ARetriedGateKeepsWhatItsLandedWriteTookInLive(t *testing.T) {
	for _, tc := range []struct {
		name   string
		settle func(h *BudgetHold, rec UploadRecord) bool
	}{
		{"its record", func(h *BudgetHold, rec UploadRecord) bool { return h.Recorded(rec) }},
		{"its record of a listing", func(h *BudgetHold, rec UploadRecord) bool { h.RecordedListed(rec); return false }},
		{"a listing that found none of it", func(h *BudgetHold, _ UploadRecord) bool { h.Cleared(); return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachLandingStore(t, func(t *testing.T, s settleStore, land func() func() bool) {
				s.quota(t, 200)
				m := s.manager(t)
				first, err := m.ReserveWindowBudgets("p", "up-1", volumeLoad(60))
				require.NoError(t, err)
				require.NoError(t, first.Stored())
				made := land()
				second, err := m.ReserveWindowBudgets("p", "up-1", volumeLoad(60))
				require.NoError(t, err)
				require.True(t, made(), "the gate's first write landed, its answer lost")
				held := s.held(t)
				require.Contains(t, held, second.ID(), "its landed write, read back")
				require.NotContains(t, held, first.ID(), "the second gate took the first's in, live")

				s.clock.add(time.Minute)
				recordUploadAt(t, m, "p", "up-1", 60, "s3://b/p")
				assert.False(t, tc.settle(second, m.UploadRecord("p", "up-1", "s3://b/p")))
				left, err := second.End()
				require.NoError(t, err)
				assert.True(t, left, "left, holding what the first's run may store until its reservation expires")
				first.abandon()
			})
		})
	}
}

// TestBudgetHold_ItsRecordIsItsOwnRunsNotTheUploadsLatest is the review's
// third case: holds X and Y of upload up-1 in one process, by two Managers
// (two runs). X's run records the upload; X's renewal then takes in Z, a
// reservation of the upload a third run left; then Y's run records it, by
// the Manager X's record was made by. X's record was made before X took Z
// in, so it doesn't count what Z holds, and Y's record, by the store's
// clock no later, doesn't either: X isn't released.
func TestBudgetHold_ItsRecordIsItsOwnRunsNotTheUploadsLatest(t *testing.T) {
	forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
		s.quota(t, 500)
		x, err := s.gate(t, "up-1", 60)
		require.NoError(t, err)
		require.NoError(t, x.Stored())
		y, err := s.gate(t, "up-1", 60)
		require.NoError(t, err)
		require.NoError(t, y.Stored())
		defer y.abandon()

		recorder := s.manager(t)
		x.Recording()
		recordUploadAt(t, recorder, "p", "up-1", 60, "s3://b/p") // X's run's record

		z, err := s.gate(t, "up-1", 60)
		require.NoError(t, err)
		require.NoError(t, z.Stored())
		zLeft, err := z.End()
		require.NoError(t, err)
		require.True(t, zLeft, "Z's run stopped with data stored: left")
		require.NoError(t, x.renew(), "X's renewal takes Z's in")
		require.NotContains(t, s.held(t), z.ID())

		y.Recording()
		recordUploadAt(t, recorder, "p", "up-1", 60, "s3://b/p") // Y's run's record
		assert.False(t, x.Recorded(recorder.UploadRecord("p", "up-1", "s3://b/p")),
			"X's record was made before X took Z in")
		left, err := x.End()
		require.NoError(t, err)
		assert.True(t, left, "left, holding what Z's run stored")
		assert.Contains(t, s.held(t), x.ID())
	})
}
