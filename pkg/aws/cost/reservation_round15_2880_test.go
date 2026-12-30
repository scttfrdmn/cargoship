package cost

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 15: a reservation that holds stored data no record
// counts expired ReservationTTL after its last renewal, like any other, so
// another writer dropped it as a dead run's once it was past that, by its
// own clock. Rounds 13 and 14 rebuilt what such a drop lost, from what the
// gate knew, and each rule left a case out: a landed write some of whose
// left reservations were still there, one whose data came from its loads'
// StoredSince alone, and one another writer, its clock ahead, dropped while
// the gate's clock still had it live. A run that resumed an upload, took in
// its left reservation, and died lost it the same way. Now such a
// reservation is kept (Keep) for as long as a left one lasts: no writer
// drops it, and every gate counts it, until then.

// script is how the reservation writes of a scriptedStore go, in turn:
// each answered as a conflict, having been stored first when landed is
// set, after which then runs. Once it is used up, writes go through.
type script struct {
	mu    sync.Mutex
	steps []scriptStep
}

type scriptStep struct {
	landed bool
	then   func()
}

// scriptedStore is a local store whose reservation writes go as s says.
type scriptedStore struct {
	localStore
	s *script
}

func (s scriptedStore) reservationStore() reservationStore {
	return scriptedWrites{reservationStore: s.localStore.reservationStore(), s: s.s}
}

type scriptedWrites struct {
	reservationStore
	s *script
}

func (w scriptedWrites) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	w.s.mu.Lock()
	if len(w.s.steps) == 0 {
		w.s.mu.Unlock()
		return w.reservationStore.saveReservations(ctx, d, tok)
	}
	step := w.s.steps[0]
	w.s.steps = w.s.steps[1:]
	w.s.mu.Unlock()
	if step.landed {
		if err := w.reservationStore.saveReservations(ctx, d, tok); err != nil {
			return err
		}
	}
	if step.then != nil {
		step.then()
	}
	return fmt.Errorf("conditional put: %w", ErrBudgetStoreConflict)
}

// clockedManager is a manager of store on clock.
func clockedManager(t *testing.T, store BudgetStore, clock *pinnedClock) *Manager {
	t.Helper()
	m := testManager(t, store, &bytes.Buffer{})
	m.SetAccrualClock(clock.now)
	return m
}

// leftOn puts in store a reservation of uploadID left by a run, on clock,
// that stored data, and returns when its data was stored.
func leftOn(t *testing.T, store localStore, uploadID string, clock *pinnedClock) time.Time {
	t.Helper()
	h, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	storing(t, h, uploadID)
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
	for _, r := range storedReservations(t, store) {
		if r.ID == h.ID() {
			return r.Stored
		}
	}
	require.FailNow(t, "the left reservation isn't in the store")
	return time.Time{}
}

// anotherGate is another upload's gate on store, on clock, released at
// once: a write that drops the reservations it takes for dead runs'.
func anotherGate(t *testing.T, store localStore, clock *pinnedClock) {
	t.Helper()
	h, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	require.NoError(t, h.Release())
}

// putLeft writes in store, as another run would, a reservation of uploadID
// that run left at at, having stored data from then.
func putLeft(t *testing.T, store localStore, uploadID string, at time.Time) {
	t.Helper()
	rs := store.reservationStore()
	r, err := rs.loadReservations(context.Background())
	require.NoError(t, err)
	res := budgetReservation{ID: newReservationID(), Holder: newReservationID(), Project: "p", UploadID: uploadID,
		Loads: [][]reservedUpload{{reservedOf(smallLoad[0])}}, Made: at, Expires: at.Add(LeftReservationTTL), Left: at, Stored: at}
	require.NoError(t, rs.saveReservations(context.Background(), reservationDoc{Reservations: append(r.doc.Reservations, res)}, r.token))
}

// refuseAll sets store's budget so low that every gate refuses.
func refuseAll(t *testing.T, store localStore) {
	t.Helper()
	require.NoError(t, testManager(t, store, &bytes.Buffer{}).SetProjectBudget("p", 0.0001, 0, 0.8, 0.8))
}

// leftSince reports whether store holds a left reservation of uploadID that
// counts its data from since or earlier.
func leftSince(t *testing.T, store localStore, uploadID string, since time.Time) bool {
	t.Helper()
	return slices.ContainsFunc(storedReservations(t, store), func(r budgetReservation) bool {
		return r.UploadID == uploadID && !r.Left.IsZero() && !r.Stored.IsZero() && !r.Stored.After(since)
	})
}

// Finding 1: a gate whose landed write took in one left reservation, and
// whose later attempt took in another, written meanwhile, that is still
// there, didn't write the landed one again once it was dropped: one of what
// it took in was still there, so it took the write for one that never
// landed.
func TestReserveUploads_ALandedWriteIsKeptWhileAnotherLeftOneOfItsUploadStays(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	since := leftOn(t, base, "up-1", clock)
	s := &script{steps: []scriptStep{
		{landed: true, then: func() {
			clock.add(ReservationTTL + time.Minute)
			anotherGate(t, base, clock)
			putLeft(t, base, "up-1", clock.now()) // another run of the upload's
		}},
		{then: func() { refuseAll(t, base) }},
	}}
	_, err := clockedManager(t, scriptedStore{localStore: base, s: s}, clock).ReserveUploads("p",
		HoldRequest{UploadID: "up-1", Loads: [][]NewUpload{smallLoad}})
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over)
	assert.True(t, leftSince(t, base, "up-1", since), "the gate's landed write, left, counts the first left one's data from when it was stored")
	assert.Equal(t, 2, leftFor(t, base, "up-1"), "it and the other run's")
}

// Finding 2: a landed write whose data came only from its loads'
// StoredSince, a resume's earlier runs', took nothing in from a left
// reservation, so it wasn't written again once it was dropped.
func TestReserveUploads_ALandedWriteOfDataStoredBeforeTheGateIsKept(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	since := clock.now().Add(-time.Hour)
	load := slices.Clone(smallLoad)
	load[0].StoredSince = since
	s := &script{steps: []scriptStep{{landed: true, then: func() {
		clock.add(ReservationTTL + time.Minute)
		anotherGate(t, base, clock)
		refuseAll(t, base)
	}}}}
	_, err := clockedManager(t, scriptedStore{localStore: base, s: s}, clock).ReserveUploads("p",
		HoldRequest{UploadID: "up-1", Loads: [][]NewUpload{load}})
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over)
	rs := storedReservations(t, base)
	require.Len(t, rs, 1, "the gate's landed write")
	assert.False(t, rs[0].Left.IsZero(), "left, lasting LeftReservationTTL")
	assert.True(t, rs[0].Stored.Equal(since), "counting the data from when its loads say it was stored")
}

// Finding 3: another writer whose clock is ahead, with a store that gives
// no time, took a landed write for a dead run's and dropped it, while the
// gate's own clock still had it live, so the gate took it for one that
// was never written.
func TestReserveUploads_ALandedWriteIsKeptFromAWriterWhoseClockIsAhead(t *testing.T) {
	resume := HoldRequest{UploadID: "up-1", Loads: [][]NewUpload{smallLoad}}
	setUp := func(t *testing.T, then func(base localStore)) (localStore, *Manager, time.Time) {
		t.Helper()
		base := reservedLifetimeBudget(t, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		since := leftOn(t, base, "up-1", clock)
		ahead := &pinnedClock{at: clock.now().Add(ReservationTTL + 5*time.Minute)}
		s := &script{steps: []scriptStep{{landed: true, then: func() {
			anotherGate(t, base, ahead)
			if then != nil {
				then(base)
			}
		}}}}
		return base, clockedManager(t, scriptedStore{localStore: base, s: s}, clock), since
	}
	t.Run("then a refusal", func(t *testing.T) {
		base, m, since := setUp(t, func(base localStore) { refuseAll(t, base) })
		_, err := m.ReserveUploads("p", resume)
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over)
		assert.True(t, leftSince(t, base, "up-1", since), "left, with the left one's data")
	})
	t.Run("then a retry that is written", func(t *testing.T) {
		base, m, since := setUp(t, nil)
		holds, err := m.ReserveUploads("p", resume)
		require.NoError(t, err)
		require.Len(t, holds, 1)
		left, err := holds[0].End()
		require.NoError(t, err)
		assert.True(t, left, "the hold took in what its landed write held: it is left, not released")
		assert.True(t, leftSince(t, base, "up-1", since), "with the left one's data")
	})
}

// A resume that took in its upload's left reservation, was written, and
// then died, its renewals stopping, kept that data counted only until its
// own reservation expired, ReservationTTL on.
func TestReserveUploads_ADeadResumeKeepsWhatItTookInCounted(t *testing.T) {
	setUp := func(t *testing.T) (localStore, *pinnedClock, time.Time) {
		t.Helper()
		base := reservedLifetimeBudget(t, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		since := leftOn(t, base, "up-1", clock)
		h, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "up-1", bigLoad)
		require.NoError(t, err)
		h.abandon() // its process died
		clock.add(ReservationTTL + time.Minute)
		return base, clock, since
	}
	t.Run("another gate counts it", func(t *testing.T) {
		base, clock, since := setUp(t)
		_, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "", bigLoad)
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over, "the dead resume's load and this one's are over the budget")
		assert.Contains(t, err.Error(), "stopped renewing", "the refusal says its run stopped renewing it")
		assert.Contains(t, err.Error(), ReleaseCommand("up-1"), "and how to release it")
		rs := storedReservations(t, base)
		require.Len(t, rs, 1, "no writer drops it")
		assert.False(t, rs[0].Stored.After(since), "it counts the left one's data")
	})
	t.Run("a resume of the upload replaces it", func(t *testing.T) {
		base, clock, since := setUp(t)
		h, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "up-1", bigLoad)
		require.NoError(t, err, "the dead resume's isn't counted beside it: it is replaced")
		left, err := h.End()
		require.NoError(t, err)
		assert.True(t, left, "the resume took in what the dead one held")
		require.Len(t, storedReservations(t, base), 1)
		assert.True(t, leftSince(t, base, "up-1", since))
	})
	t.Run("budget release removes it", func(t *testing.T) {
		base, clock, _ := setUp(t)
		released, held, err := clockedManager(t, base, clock).ReleaseReservations("up-1")
		require.NoError(t, err)
		assert.Len(t, released, 1)
		assert.Empty(t, held, "its run doesn't hold it any longer: it stopped renewing it")
		assert.Empty(t, storedReservations(t, base))
	})
	t.Run("it lapses as a left one does, with a note", func(t *testing.T) {
		base, clock, _ := setUp(t)
		clock.add(LeftReservationTTL)
		h, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "", bigLoad)
		require.NoError(t, err, "no longer counted")
		require.True(t, slices.ContainsFunc(h.Notes(), func(n string) bool {
			return strings.Contains(n, "stopped renewing")
		}), "the gate that drops it says so: %q", h.Notes())
		require.NoError(t, h.Release())
		assert.Empty(t, storedReservations(t, base), "dropped")
	})
}

// deadStoring is a hold of upload, on store and clock, whose run stored
// data and then died, its renewals stopping, with its reservation's id.
func deadStoring(t *testing.T, store localStore, clock *pinnedClock, req HoldRequest, upload string) string {
	t.Helper()
	holds, err := clockedManager(t, store, clock).ReserveUploads("p", req)
	require.NoError(t, err)
	require.Len(t, holds, 1)
	storing(t, holds[0], upload)
	holds[0].abandon()
	return holds[0].ID()
}

func TestGateReservations_ListsAStoppedOneAsKeptForItsData(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	id := deadStoring(t, base, clock, HoldRequest{Loads: [][]NewUpload{smallLoad}}, "up-1")
	m := clockedManager(t, base, clock)
	held, err := m.GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.False(t, held[0].Stopped, "live: its run may still renew it")
	assert.True(t, held[0].Keep.Equal(clock.now().Add(LeftReservationTTL)), "kept as long as a left one, from its last write")

	clock.add(ReservationTTL + time.Minute)
	held, err = m.GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, held, 1, "listed past its expiry, as it is counted")
	assert.True(t, held[0].Stopped)
	assert.Equal(t, id, held[0].ID)
	text := StoppedReservationText(held[0])
	assert.Contains(t, text, "upload up-1's reservation, made by a run on ")
	assert.Contains(t, text, "was last renewed until "+held[0].Expires.UTC().Format("2006-01-02 15:04 UTC")+": the run stopped renewing it")
	assert.Contains(t, text, "until "+held[0].Keep.UTC().Format("2006-01-02 15:04 UTC"))
	assert.Contains(t, text, "`cargoship resume up-1`")
	assert.Contains(t, text, ReleaseCommand("up-1"))

	clock.add(LeftReservationTTL)
	held, err = m.GateReservations("p", false)
	require.NoError(t, err)
	assert.Empty(t, held, "past Keep it counts no longer")
}

func TestStoppedReservationText_GivesTheWaysOnOfHowItsRunEnded(t *testing.T) {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	base := GateReservation{UploadID: "up-1", ID: "r1", Project: "p", Host: "host-a", Made: at, Expires: at.Add(ReservationTTL),
		Keep: at.Add(LeftReservationTTL), Stopped: true, Location: "s3://b/p"}
	for _, tc := range []struct {
		name string
		mod  func(*GateReservation)
		want []string
		not  []string
	}{
		{"resumable", func(*GateReservation) {}, []string{"`cargoship resume up-1` there", ReleaseCommand("up-1")}, nil},
		{"no upload", func(r *GateReservation) { r.UploadID = "" }, []string{"reservation r1, made by", ReleaseCommand("r1")}, []string{"resume"}},
		{"completed", func(r *GateReservation) { r.Completed = at }, []string{AdoptText("p", "s3://b/p", "up-1", ReleaseCommand("up-1"))}, []string{"cargoship resume"}},
		{"series", func(r *GateReservation) { r.Series = true }, []string{"ghostship cycle's", "`cargoship resume up-1` there, with the agent stopped"},
			[]string{"resuming the upload"}},
		{"refused", func(r *GateReservation) { r.Refused, r.NoResume = true, true }, []string{DeleteUploadCommand("s3://b/p", "up-1")}, []string{"cargoship resume"}},
		{"state removed", func(r *GateReservation) { r.StateRemoved, r.NoResume = true, true }, []string{CheckUploadCommand("s3://b/p", "up-1")}, []string{"cargoship resume"}},
		{"no resume", func(r *GateReservation) { r.NoResume = true }, []string{"its source is gone"}, []string{"cargoship resume"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			tc.mod(&r)
			text := leftReservationText(r)
			assert.Equal(t, StoppedReservationText(r), text, "a refusal says what status does")
			assert.Contains(t, text, "stopped renewing it")
			for _, w := range tc.want {
				assert.Contains(t, text, w)
			}
			for _, n := range tc.not {
				assert.NotContains(t, text, n)
			}
		})
	}
}

// A series' cycle that died with data stored is kept counted by the
// series' later cycles, as a failed one that left its reservation is: what
// it stored stays in S3. Its expiry stays as it was, so it is still shown
// as one whose run stopped.
func TestReserveUploads_ASeriesKeepsAStoppedCycleCounted(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	cycle := HoldRequest{Series: "ghostship:writer-1", Loads: [][]NewUpload{smallLoad}}
	id := deadStoring(t, base, clock, cycle, "cycle-1")
	clock.add(ReservationTTL + time.Minute)
	before := storedReservations(t, base)[0]
	next, err := clockedManager(t, base, clock).ReserveUploads("p", cycle)
	require.NoError(t, err)
	require.NoError(t, next[0].Release())
	rs := storedReservations(t, base)
	require.Len(t, rs, 1)
	assert.Equal(t, id, rs[0].ID)
	assert.True(t, rs[0].Expires.Equal(before.Expires), "its expiry as its run left it")
	assert.True(t, rs[0].Keep.Equal(clock.now().Add(LeftReservationTTL)), "kept LeftReservationTTL from the series' gate")
	assert.True(t, rs[0].stoppedAt(clock.now()))
}

// A resume that began while a dead run's reservation of its upload was
// live counts both; once the dead one expires, the resume's next renewal
// takes it in, as it does a left one.
func TestBudgetHold_ARenewalReplacesAStoppedReservationOfItsUpload(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	dead := deadStoring(t, base, clock, HoldRequest{Loads: [][]NewUpload{smallLoad}}, "up-1")
	since := storedReservations(t, base)[0].Stored
	clock.add(time.Minute)
	h, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "up-1", smallLoad)
	require.NoError(t, err)
	assert.Len(t, storedReservations(t, base), 2, "the dead run's is live: its run may be storing still")
	clock.add(ReservationTTL)
	require.NoError(t, h.renew())
	rs := storedReservations(t, base)
	require.Len(t, rs, 1, "the dead one replaced")
	assert.NotEqual(t, dead, rs[0].ID)
	assert.True(t, rs[0].Stored.Equal(since), "the resume counts its data from when it was stored")
	assert.True(t, rs[0].Keep.Equal(clock.now().Add(LeftReservationTTL)))
	left, err := h.End()
	require.NoError(t, err)
	assert.True(t, left)
}

// A settled hold's renewal doesn't keep its reservation longer: a record
// counts what it holds. Round 16: nor as long as it was kept; settling
// writes it with no Keep at once, and a renewal after keeps it so.
func TestBudgetHold_ASettledHoldsRenewalDoesntKeepItLonger(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	h, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	clock.add(time.Hour)
	require.NoError(t, h.renew())
	kept := storedReservations(t, base)[0].Keep
	require.True(t, kept.Equal(clock.now().Add(LeftReservationTTL)), "a storing one's renewal keeps it on")
	h.Recorded(UploadRecord{})
	assert.True(t, storedReservations(t, base)[0].Keep.IsZero(), "settling writes it with no Keep, at once")
	clock.add(time.Hour)
	require.NoError(t, h.renew())
	rs := storedReservations(t, base)
	assert.True(t, rs[0].Keep.IsZero(), "a settled one's renewal doesn't keep it: was %s, now %s", kept, rs[0].Keep)
	assert.True(t, rs[0].Expires.Equal(clock.now().Add(ReservationTTL)), "but is renewed")
	left, err := h.End()
	require.NoError(t, err)
	assert.False(t, left)
}

// A reservation a gate replaces keeps what it held counted as long as it
// would have: one left by a writer whose clock is ahead lasts past the
// gate's LeftReservationTTL from now, and so does the gate's that takes
// it in, and the reservation that gate's run leaves.
func TestReserveUploads_WhatItTakesInStaysKeptAsLongAsItWas(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	putLeft(t, base, "up-1", clock.now().Add(time.Hour))
	until := storedReservations(t, base)[0].until()
	h, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "up-1", smallLoad)
	require.NoError(t, err)
	rs := storedReservations(t, base)
	require.Len(t, rs, 1)
	assert.True(t, rs[0].Keep.Equal(until), "kept until the left one would have expired: %s, not %s", rs[0].Keep, until)
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
	assert.True(t, storedReservations(t, base)[0].until().Equal(until), "and so is the one it leaves")
}

// One that can't be read is judged by the expiry and Keep that can be read
// of it: kept for its stored data, it refuses every gate, as one that
// hasn't expired does, until both have passed.
func TestJudgeReservations_AnUnreadableOneIsKeptAsItsKeepSays(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	deadStoring(t, base, clock, HoldRequest{Loads: [][]NewUpload{smallLoad}}, "up-9")
	editReservations(t, base, func(e map[string]any) { e["loads"] = "not loads" })
	clock.add(ReservationTTL + time.Minute)
	_, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "", smallLoad)
	var ue *BudgetUnenforceableError
	require.ErrorAs(t, err, &ue, "kept: its run stopped renewing it with data stored")
	assert.Contains(t, err.Error(), "upload up-9's reservation can't be counted")
	assert.Contains(t, err.Error(), "it doesn't expire until "+clock.now().Add(LeftReservationTTL-ReservationTTL-time.Minute).UTC().Format(time.RFC3339))
	clock.add(LeftReservationTTL)
	h, err := clockedManager(t, base, clock).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err, "past Keep it is dropped")
	require.NoError(t, h.Release())
}
