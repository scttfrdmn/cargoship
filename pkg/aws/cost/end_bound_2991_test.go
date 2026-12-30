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
//
// #2989 review, round 3: a record that ended near the deadline, or past
// it, had the writes that follow it cut at once, untried. A record that
// landed had its settle cut, so the store kept the reservation for its
// data for a week beside the record; one that ran out of its bound had its
// unrecorded mark cut, so the store held the reservation as a running
// upload's. A record's end gives them EndBy's after, past the deadline.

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

// wait holds a call while on is set, until ctx ends or unhang is closed. A
// call whose ctx has ended fails at once, as an S3 client's does: the
// local store underneath never looks at ctx.
func (c hungCalls) wait(ctx context.Context, on *atomic.Bool, what string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s the reservations: %w", what, err)
	}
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
			h.EndBy(start.Add(200*time.Millisecond), time.Minute) // after runs from a record's end: there is none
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

// endAfter is the after a test gives EndBy, the bound a record's end gives
// the writes that follow it.
const endAfter = 500 * time.Millisecond

// requireSharedBound requires that took, from a record's end to its hold's
// End, is the record's end's bound (EndBy's after), as its writes are tried
// for it, and not twice that: the mark and the release or leave share it.
func requireSharedBound(t *testing.T, took time.Duration) {
	t.Helper()
	assert.GreaterOrEqual(t, took, endAfter-100*time.Millisecond, "the record's mark was cut untried")
	assert.Less(t, took, 2*endAfter-150*time.Millisecond, "its release or leave had a bound of its own")
}

func TestBudgetHold_AnUnrecordedMarkPastTheDeadlineIsTriedForTheRecordsEndsBound(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, s, _ := hungHold(t, base, true)
	s.hang.Store(true)
	h.EndBy(time.Now().Add(-time.Second), endAfter) // a record that ran out of its bound
	start := time.Now()
	err := h.Unrecorded("s3://bucket/prefix")
	requireCutShort(t, h, err)
	assert.Contains(t, err.Error(), "mark this upload's budget reservation as a completed upload's that no record counts")
	assert.True(t, h.Completed(), "the hold is marked all the same")
	left, err := h.End()
	requireSharedBound(t, time.Since(start))
	assert.True(t, left)
	requireCutShort(t, h, err)
	s.hang.Store(false)
	r := requireHeldAsItWas(t, base, h)
	assert.False(t, r.Stored.IsZero(), "kept for its stored data, as the store last held it")
}

func TestBudgetHold_AnUnrecordedMarkPastTheDeadlineIsWritten(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, _, _ := hungHold(t, base, true)
	h.EndBy(time.Now().Add(-time.Second), time.Minute) // a record that ran out of its bound
	require.NoError(t, h.Unrecorded("s3://bucket/prefix"), "the mark is tried, and the store answers it")
	r := requireHeldAsItWas(t, base, h)
	assert.False(t, r.Completed.IsZero(), "a completed upload's, which a later gate's refusal adopts, never resumes")
	assert.Equal(t, "s3://bucket/prefix", r.Location)
	left, err := h.End()
	require.NoError(t, err, "the leave is tried within the same bound, and the store answers it")
	assert.True(t, left)
	rs := storedReservations(t, base)
	require.Len(t, rs, 1)
	assert.False(t, rs[0].Left.IsZero(), "left")
	assert.False(t, rs[0].Completed.IsZero(), "left completed")
}

func TestBudgetHold_ARecordsMarkIsCutAtTheDeadlineAndItsReleaseToo(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, s, log := hungHold(t, base, true)
	s.hang.Store(true)
	start := time.Now()
	h.EndBy(start.Add(200*time.Millisecond), 50*time.Millisecond) // the record ends before it: the deadline stands
	h.Recorded(UploadRecord{})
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

func TestBudgetHold_ARecordThatEndsPastTheDeadlineSettlesAndReleases(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, _, log := hungHold(t, base, true)
	require.False(t, requireHeldAsItWas(t, base, h).Keep.IsZero(), "kept for its stored data while it runs")
	h.EndBy(time.Now().Add(50*time.Millisecond), time.Minute) // a signal's
	time.Sleep(100 * time.Millisecond)                        // a record that lands inside its own bound, past the signal's
	h.Recorded(UploadRecord{})
	assert.NotContains(t, log.String(), "couldn't be marked as one a record counts", "the settle was cut")
	r := requireHeldAsItWas(t, base, h)
	assert.True(t, r.Keep.IsZero(), "the record counts its data: it isn't kept beside it")
	assert.True(t, r.Stored.IsZero())
	left, err := h.End()
	require.NoError(t, err, "the release is tried within the record's end's bound, and the store answers it")
	assert.False(t, left)
	assert.Empty(t, storedReservations(t, base), "released")
}

func TestBudgetHold_AReleaseAfterARecordsFailureIsTried(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, _, _ := hungHold(t, base, false)
	h.EndBy(time.Now().Add(-time.Second), time.Minute) // a record that ran out of its bound
	require.NoError(t, h.Unrecorded("s3://bucket/prefix"), "a hold that stored nothing isn't marked")
	left, err := h.End()
	require.NoError(t, err, "the release is tried within the record's end's bound, and the store answers it")
	assert.False(t, left)
	assert.Empty(t, storedReservations(t, base), "released")
}

func TestBudgetHold_ARecordsEndPastTheDeadlineGivesItsWritesOneBound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		earlier bool // an earlier deadline is given as the record's mark is in flight
		again   bool // the record's mark is made again, as an upload's caller repeats it
	}{{"one deadline", false, false}, {"an earlier deadline during the mark", true, false}, {"a mark again", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			base := reservedLifetimeBudget(t, 10)
			h, s, _ := hungHold(t, base, true)
			s.hang.Store(true)
			h.EndBy(time.Now().Add(-time.Second), endAfter)
			start := time.Now()
			settled := make(chan struct{})
			go func() {
				defer close(settled)
				h.Recorded(UploadRecord{})
			}()
			if tc.earlier {
				require.Eventually(t, func() bool { return s.hung.Load() == 1 }, endSlack, time.Millisecond,
					"the mark is in flight")
				h.EndBy(time.Now().Add(-time.Hour), 0)
			}
			<-settled
			if tc.again {
				h.Recorded(UploadRecord{})
			}
			left, err := h.End()
			requireSharedBound(t, time.Since(start))
			assert.False(t, left, "a record counts it: released, as End decides")
			requireCutShort(t, h, err)
			s.hang.Store(false)
			r := requireHeldAsItWas(t, base, h)
			assert.False(t, r.Keep.IsZero(), "the store never answered: still kept for its data, counted high")
		})
	}
}

// TestBudgetHold_ARecordsEndBoundsItsGroupsOtherHolds pins the #2989
// review, round 4. A create upload of several directories holds one
// reservation each, in one group. A signal stops it as a directory's record
// ends past the signal's deadline, and the holds of the directories it kept
// from starting end as the run returns: their releases were cut untried,
// as no record of theirs ended. A record's end bounds every hold of its
// group, from the latest one's: an earlier directory's record, which ended
// before the deadline, doesn't stand for it.
//
// #3101: ran's record ended just after first's bound lapsed, and ran's
// settle and the two releases had to land in what was left of a 2 s bound,
// with each write slowed to 150 ms (#3055): a loaded runner's store took
// longer. Now first's bound lapses, and its timers fire, before any of
// ran's writes begin, so a bound taken from first's record cuts each of
// them at once, however fast the runner; ran's own bound gives them after,
// 3 s, five times the slowest the writes took on a loaded runner. A
// renewal, as the group's ticker makes, is in flight as those timers fire:
// a timer cuts only the write of a hold past its bound, so it lands.
func TestBudgetHold_ARecordsEndBoundsItsGroupsOtherHolds(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	s := newHungStore(base)
	load := HoldRequest{Loads: [][]NewUpload{smallLoad}}
	holds, err := testManager(t, s, &bytes.Buffer{}).ReserveUploads("p", load, load, load)
	require.NoError(t, err)
	// directories that completed, the second as the signal came, and one the
	// signal kept from starting
	first, ran, unstarted := holds[0], holds[1], holds[2]
	const after = 3 * time.Second
	deadline := time.Now().Add(50 * time.Millisecond) // the signal's
	for _, h := range holds {
		h.EndBy(deadline, after)
	}
	require.NoError(t, first.Name("up-1"))
	require.NoError(t, first.Stored())
	first.Recorded(UploadRecord{}) // before the deadline
	firstEnded := groupRecordEnd(first)
	_, err = first.End()
	require.NoError(t, err)

	s.hang.Store(true)
	renewed := make(chan error, 1)
	go func() { renewed <- ran.g.renew() }()
	require.Eventually(t, func() bool { return s.hung.Load() == 1 }, endSlack, time.Millisecond,
		"the renewal is in flight")
	// No hook tells when a timer has fired: this waits past the deadline's
	// and first's bound's, with the renewal in flight.
	time.Sleep(time.Until(firstEnded.Add(after)) + 250*time.Millisecond)
	s.hang.Store(false)
	close(s.unhang)
	require.NoError(t, <-renewed, "a timer cut a renewal that no hold past its bound waits for")
	assert.True(t, holdEndsAt(ran).Equal(firstEnded.Add(after)), "first's record's end bounds the group") // supplementary
	require.False(t, time.Now().Before(firstEnded.Add(after)),
		"first's bound has lapsed: a write of ran's bounded by it is cut at once")

	require.NoError(t, ran.Name("up-2"))
	require.NoError(t, ran.Stored())
	ran.Recorded(UploadRecord{}) // past the deadline, and past first's bound
	ranEnded := groupRecordEnd(ran)
	// Supplementary to the releases below, which tell the two bounds apart
	// by whether they land: the bound each hold's cut reads (endsAt).
	assert.True(t, ranEnded.After(firstEnded), "ran's record's end is the group's latest")
	for _, h := range []*BudgetHold{ran, unstarted} {
		assert.True(t, holdEndsAt(h).Equal(ranEnded.Add(after)),
			"its writes are bounded from the latest record's end, not first's, nor the deadline: %v, want %v",
			holdEndsAt(h), ranEnded.Add(after))
	}
	_, err = ran.End()
	require.NoError(t, err, "ran's release is tried within its own record's end's bound, and the store answers it")
	left, err := unstarted.End()
	t.Logf("the release returned %v after ran's record ended, within a bound of %v", time.Since(ranEnded), after)
	require.NoError(t, err, "the release is tried within the latest record's end's bound, and the store answers it")
	assert.False(t, left)
	assert.Empty(t, storedReservations(t, base), "every directory's released")
}

// groupRecordEnd is when the latest record of h's group ended (recordEnd).
func groupRecordEnd(h *BudgetHold) time.Time {
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.g.recordEnd
}

// holdEndsAt is when h's final writes are cut short (endsAt).
func holdEndsAt(h *BudgetHold) time.Time {
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.endsAt()
}

func TestBudgetHold_AGroupsHoldsShareTheirRecordsEndsBound(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	s := newHungStore(base)
	load := HoldRequest{Loads: [][]NewUpload{smallLoad}}
	holds, err := testManager(t, s, &bytes.Buffer{}).ReserveUploads("p", load, load)
	require.NoError(t, err)
	ran, unstarted := holds[0], holds[1]
	require.NoError(t, ran.Name("up-1"))
	require.NoError(t, ran.Stored())
	deadline := time.Now().Add(-time.Second)
	ran.EndBy(deadline, endAfter)
	unstarted.EndBy(deadline, endAfter)
	s.hang.Store(true)
	start := time.Now()
	ran.Recorded(UploadRecord{})
	_, ranErr := ran.End()
	left, err := unstarted.End()
	requireSharedBound(t, time.Since(start))
	assert.False(t, left)
	requireCutShort(t, ran, ranErr)
	requireCutShort(t, unstarted, err)
	s.hang.Store(false)
	assert.Len(t, storedReservations(t, base), 2, "both as the store last held them")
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
			h.EndBy(start.Add(tc.in), time.Minute) // after runs from a record's end: there is none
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
	h.EndBy(start.Add(200*time.Millisecond), 0)
	h.EndBy(start.Add(time.Hour), 0)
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
	marking.EndBy(past, 0)
	ending.EndBy(past, 0) // a hold of the group whose End waits for the mark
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
	requireCutShort(t, marking, marking.Release()) // past its deadline, with no record's end
}

func TestBudgetHold_EndByWithAStoreThatAnswersEndsAsBefore(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, _, _ := hungHold(t, base, false)
	h.EndBy(time.Now().Add(time.Minute), time.Minute)
	left, err := h.End()
	require.NoError(t, err)
	assert.False(t, left)
	assert.Empty(t, storedReservations(t, base), "released")

	var none *BudgetHold
	none.EndBy(time.Now(), time.Minute) // a nil hold does nothing
	h, _, _ = hungHold(t, base, false)
	h.EndBy(time.Time{}, time.Minute)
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
