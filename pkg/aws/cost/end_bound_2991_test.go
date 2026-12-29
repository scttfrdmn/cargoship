package cost

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2991: a hold's final writes, after a stop signal or a cost record that
// ran out of its bound, each waited reservationCallBound (30 s) for a store
// that never answered: the unrecorded mark, then the leave, held a stopped
// run a minute past the record's own bound. EndBy bounds them together, and
// a write it cuts short errs high: the reservation stays as the store last
// held it, never released.

// endSlack is how long past a hold's EndBy deadline its End may take: far
// less than reservationCallBound.
const endSlack = 5 * time.Second

// hungStore is a local store whose reservation writes, while hang is set,
// and reads, while hangReads is, never answer, as a stalled S3 request's:
// each returns, with nothing done, only as its context ends, or goes on
// once unhang is closed.
type hungStore struct {
	localStore
	hang, hangReads *atomic.Bool
	hung            *atomic.Int64 // the calls it held
	unhang          chan struct{}
}

func newHungStore(base localStore) hungStore {
	return hungStore{localStore: base, hang: &atomic.Bool{}, hangReads: &atomic.Bool{}, hung: &atomic.Int64{},
		unhang: make(chan struct{})}
}

func (s hungStore) reservationStore() reservationStore {
	return hungCalls{reservationStore: s.localStore.reservationStore(), s: s}
}

type hungCalls struct {
	reservationStore
	s hungStore
}

// wait holds a call while on is set, until ctx ends or unhang is closed.
func (c hungCalls) wait(ctx context.Context, on *atomic.Bool, what string) error {
	if !on.Load() {
		return nil
	}
	c.s.hung.Add(1)
	select {
	case <-ctx.Done():
		return fmt.Errorf("%s the reservations: %w", what, ctx.Err())
	case <-c.s.unhang:
		return nil
	}
}

func (c hungCalls) loadReservations(ctx context.Context) (reservationRead, error) {
	if err := c.wait(ctx, c.s.hangReads, "get"); err != nil {
		return reservationRead{}, err
	}
	return c.reservationStore.loadReservations(ctx)
}

func (c hungCalls) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	if err := c.wait(ctx, c.s.hang, "put"); err != nil {
		return err
	}
	return c.reservationStore.saveReservations(ctx, d, tok)
}

// hungHold is a hold of base's project p through a hungStore of base, named
// for upload up-1, and storing when storing is set.
func hungHold(t *testing.T, base localStore, storing bool) (*BudgetHold, hungStore, *bytes.Buffer) {
	t.Helper()
	s := newHungStore(base)
	log := &bytes.Buffer{}
	h, err := testManager(t, s, log).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	require.NoError(t, h.Name("up-1"))
	if storing {
		require.NoError(t, h.Stored())
	}
	return h, s, log
}

// requireCutShort requires that err is a write of h's reservation that h's
// EndBy deadline cut short, which says so, when other gates count the
// reservation until, and that `budget release` with its own id removes it.
func requireCutShort(t *testing.T, h *BudgetHold, err error) {
	t.Helper()
	require.ErrorIs(t, err, errEndBound)
	assert.Contains(t, err.Error(), "was cut short")
	assert.Contains(t, err.Error(), h.CountedUntil().UTC().Format(time.RFC3339), "when it lapses")
	assert.Contains(t, err.Error(), ReleaseCommand(h.ID()), "by its own id: by its upload's, a held one is kept")
}

// requireHeldAsItWas requires that base holds h's reservation, and only it,
// as its run's, never left nor released, and returns it.
func requireHeldAsItWas(t *testing.T, base localStore, h *BudgetHold) budgetReservation {
	t.Helper()
	rs := storedReservations(t, base)
	require.Len(t, rs, 1, "the cut write released the reservation")
	assert.Equal(t, h.ID(), rs[0].ID)
	assert.True(t, rs[0].Left.IsZero(), "the store holds it as its run's, as it last wrote it")
	return rs[0]
}

func TestBudgetHold_EndByCutsItsEndsWriteShortAtTheDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		storing bool
	}{{"a leave", true}, {"a release", false}} {
		t.Run(tc.name, func(t *testing.T) {
			base := reservedLifetimeBudget(t, 10)
			h, s, _ := hungHold(t, base, tc.storing)
			s.hang.Store(true)
			start := time.Now()
			h.EndBy(start.Add(200 * time.Millisecond))
			left, err := h.End()
			took := time.Since(start)
			assert.Less(t, took, endSlack, "End waited for the store past its deadline")
			assert.GreaterOrEqual(t, took, 150*time.Millisecond, "the write was cut before its deadline")
			assert.Equal(t, tc.storing, left, "End leaves or releases by what the hold knows, never by the cut")
			requireCutShort(t, h, err)
			assert.Positive(t, s.hung.Load())
			s.hang.Store(false)
			requireHeldAsItWas(t, base, h)
		})
	}
}

func TestBudgetHold_AnUnrecordedMarkBegunPastTheDeadlineIsCutAtOnce(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, s, _ := hungHold(t, base, true)
	s.hang.Store(true)
	h.EndBy(time.Now().Add(-time.Second)) // a record that ran out of its bound
	start := time.Now()
	err := h.Unrecorded("s3://bucket/prefix")
	requireCutShort(t, h, err)
	assert.Contains(t, err.Error(), "mark this upload's budget reservation as a completed upload's that no record counts")
	assert.True(t, h.Completed(), "the hold is marked all the same")
	left, err := h.End()
	took := time.Since(start)
	assert.Less(t, took, endSlack, "the mark and the leave waited for the store")
	assert.True(t, left)
	requireCutShort(t, h, err)
	s.hang.Store(false)
	r := requireHeldAsItWas(t, base, h)
	assert.False(t, r.Stored.IsZero(), "kept for its stored data, as the store last held it")
}

func TestBudgetHold_ARecordsMarkIsCutAtTheDeadlineAndItsReleaseToo(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, s, log := hungHold(t, base, true)
	s.hang.Store(true)
	start := time.Now()
	h.EndBy(start.Add(200 * time.Millisecond))
	h.Recorded()
	left, err := h.End()
	took := time.Since(start)
	assert.Less(t, took, endSlack, "the mark and the release waited for the store")
	assert.False(t, left, "a record counts it: released, as End decides")
	requireCutShort(t, h, err)
	assert.Contains(t, log.String(), "couldn't be marked as one a record counts")
	s.hang.Store(false)
	r := requireHeldAsItWas(t, base, h)
	assert.False(t, r.Keep.IsZero(), "still kept for its data, as the store last held it: counted high")
}

func TestBudgetHold_AnEndCutsTheRenewalItWaitsFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   time.Duration // from the End's start
	}{{"a deadline to come", 200 * time.Millisecond}, {"a deadline passed", -time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			base := reservedLifetimeBudget(t, 10)
			h, s, _ := hungHold(t, base, true)
			s.hang.Store(true)
			renewed := make(chan error, 1)
			go func() { renewed <- h.renew() }() // as the group's ticker renews it
			require.Eventually(t, func() bool { return s.hung.Load() == 1 }, endSlack, time.Millisecond,
				"the renewal is in flight")
			start := time.Now()
			h.EndBy(start.Add(tc.in))
			if tc.in < 0 {
				// Its timer has fired, with nothing waiting: End's wait cuts the renewal.
				time.Sleep(50 * time.Millisecond)
			}
			left, err := h.End()
			took := time.Since(start)
			assert.Less(t, took, endSlack, "End waited out the renewal in flight, past its deadline")
			assert.True(t, left)
			requireCutShort(t, h, err)
			require.ErrorIs(t, <-renewed, errEndBound, "the renewal was cut short for the End that waited for it")
			s.hang.Store(false)
			requireHeldAsItWas(t, base, h)
		})
	}
}

func TestBudgetHold_EndByKeepsTheEarliestDeadline(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, s, _ := hungHold(t, base, true)
	s.hang.Store(true)
	start := time.Now()
	h.EndBy(start.Add(200 * time.Millisecond))
	h.EndBy(start.Add(time.Hour))
	_, err := h.End()
	assert.Less(t, time.Since(start), endSlack, "a later deadline replaced the earlier one")
	requireCutShort(t, h, err)
}

func TestBudgetHold_EndByDoesntCutAStoredMark(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	s := newHungStore(base)
	holds, err := testManager(t, s, &bytes.Buffer{}).ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{smallLoad}},
		HoldRequest{Loads: [][]NewUpload{smallLoad}})
	require.NoError(t, err)
	marking, ending := holds[0], holds[1]
	require.NoError(t, marking.Name("up-1"))
	s.hang.Store(true)
	past := time.Now().Add(-time.Second)
	marking.EndBy(past)
	ending.EndBy(past) // a hold of the group whose End waits for the mark
	marked := make(chan error, 1)
	go func() { marked <- marking.Stored() }()
	require.Eventually(t, func() bool { return s.hung.Load() == 1 }, endSlack, time.Millisecond, "the mark is in flight")
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = ending.End()
	}()
	select {
	case err := <-marked:
		t.Fatalf("the Stored mark was cut short, which would leave the reservation as one that stored nothing: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	s.hang.Store(false)
	close(s.unhang)
	require.NoError(t, <-marked)
	<-ended
	var stored budgetReservation
	for _, r := range storedReservations(t, base) {
		if r.ID == marking.ID() {
			stored = r
		}
	}
	assert.False(t, stored.Stored.IsZero(), "the mark is written")
	require.NoError(t, marking.Release())
}

func TestBudgetHold_EndByWithAStoreThatAnswersEndsAsBefore(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, _, _ := hungHold(t, base, false)
	h.EndBy(time.Now().Add(time.Minute))
	left, err := h.End()
	require.NoError(t, err)
	assert.False(t, left)
	assert.Empty(t, storedReservations(t, base), "released")

	var none *BudgetHold
	none.EndBy(time.Now()) // a nil hold does nothing
	h, _, _ = hungHold(t, base, false)
	h.EndBy(time.Time{})
	h.g.mu.Lock()
	assert.True(t, h.endBy.IsZero(), "a zero deadline does nothing")
	h.g.mu.Unlock()
	require.NoError(t, h.Release())
}

func TestHoldGroup_ARenewalOnceEveryHoldEndedReadsNothing(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, s, _ := hungHold(t, base, false)
	_, err := h.End()
	require.NoError(t, err)
	s.hangReads.Store(true)
	start := time.Now()
	require.NoError(t, h.renew(), "the renewal a ticker began as End ended the last hold")
	assert.Less(t, time.Since(start), endSlack, "the renewal waited on a read with nothing to renew, which End's stop waits for")
	assert.Zero(t, s.hung.Load())
}
