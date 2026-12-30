package cost

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 17: settle decided whether to write a hold's
// reservation from what the hold held, under g.mu alone, without waiting
// for a write in flight. A renewal begun while the hold was reserved, its
// upload's left reservation taken in, writes it kept 7 days for that data;
// a record settling the hold while that write was in flight saw nothing
// stored, so didn't write, and the store kept the Keep: should the process
// then die, or End's release fail, other gates counted the reservation for
// 7 days beside the record. Now settle decides once no write is in flight.

// heldFlakyWrites is a local store whose reservation writes, while hold is
// set, each wait for a receive on released, having said so on entered, and
// fail while fail is set.
type heldFlakyWrites struct {
	localStore
	hold, fail        *atomic.Bool
	entered, released chan struct{}
}

func (s heldFlakyWrites) reservationStore() reservationStore {
	return heldFlakySaves{reservationStore: s.localStore.reservationStore(), s: s}
}

type heldFlakySaves struct {
	reservationStore
	s heldFlakyWrites
}

func (w heldFlakySaves) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	if w.s.hold.Load() {
		w.s.entered <- struct{}{}
		<-w.s.released
	}
	if w.s.fail.Load() {
		return errors.New("injected reservations write failure")
	}
	return w.reservationStore.saveReservations(ctx, d, tok)
}

// recordedMidWrite is a hold on store, of a manager on clock, reserved for
// no upload, then named for uploadID, whose left reservation it takes in:
// its record settles it while the write that takes that in is in flight.
// The hold is returned once both are done; its writes fail while fail is
// set.
func recordedMidWrite(t *testing.T, store localStore, clock *pinnedClock, uploadID string, fail *atomic.Bool) *BudgetHold {
	t.Helper()
	var hold atomic.Bool
	held := heldFlakyWrites{localStore: store, hold: &hold, fail: fail, entered: make(chan struct{}), released: make(chan struct{})}
	h, err := clockedManager(t, held, clock).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	require.True(t, h.res.Stored.IsZero(), "reserved for no upload, it holds no stored data")
	hold.Store(true)
	named := make(chan error, 1)
	go func() { named <- h.Name(uploadID) }()
	<-held.entered // Name's write, taking in the left one, is in flight
	hold.Store(false)
	recorded := make(chan struct{})
	go func() {
		h.Recorded(UploadRecord{})
		close(recorded)
	}()
	select {
	case <-recorded: // settle didn't wait for the write
	case <-time.After(time.Second): // it waits for it
	}
	held.released <- struct{}{}
	require.NoError(t, <-named)
	<-recorded
	return h
}

func TestBudgetHold_ARecordedHoldSettledMidWriteLapsesAtItsExpiry(t *testing.T) {
	t.Run("its run dies before End", func(t *testing.T) {
		base := reservedLifetimeBudget(t, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		leftOn(t, base, "up-1", clock)
		h := recordedMidWrite(t, base, clock, "up-1", &atomic.Bool{})
		h.abandon() // its process died before End
		assertLapses(t, base, clock)
	})
	t.Run("its release fails", func(t *testing.T) {
		var fail atomic.Bool
		base := reservedLifetimeBudget(t, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		leftOn(t, base, "up-1", clock)
		h := recordedMidWrite(t, base, clock, "up-1", &fail)
		fail.Store(true)
		left, err := h.End()
		fail.Store(false)
		require.Error(t, err)
		assert.False(t, left, "released, not left: a record counts it")
		assert.Contains(t, err.Error(), "other gates count it until "+h.Expires().UTC().Format(time.RFC3339), "until its expiry")
		assert.NotContains(t, err.Error(), "a record counts what its run stored", "settle's write didn't fail")
		assert.NotContains(t, err.Error(), "no record counts")
		assertLapses(t, base, clock)
	})
}

// release's error says the store may still hold a settled reservation as
// kept for stored data only once settle's write of it failed: not for a
// settle that had nothing to write, or whose write landed.
func TestBudgetHold_AReleaseErrorSaysSettlesWriteFailedOnlyWhenItDid(t *testing.T) {
	var fail atomic.Bool
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	h, err := clockedManager(t, flakyReservations{localStore: base, fail: &fail}, clock).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	h.Recorded(UploadRecord{}) // nothing stored: nothing to write
	h.g.mu.Lock()
	kept := h.res.Expires.Add(LeftReservationTTL)
	h.res.Keep = kept // as a Keep a write whose answer was lost took in
	h.g.mu.Unlock()
	fail.Store(true)
	_, err = h.End()
	fail.Store(false)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "a record counts what its run stored", "settle didn't try a write")
	assert.Contains(t, err.Error(), "other gates count it until "+kept.UTC().Format(time.RFC3339))
}
