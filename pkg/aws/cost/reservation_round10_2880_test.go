package cost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 10: a renewal took in a left reservation of its hold's
// upload, marking the hold storing with what that one held, before its
// write was known to have worked. A write that failed, leaving the left
// one in the store, then left two reservations of one upload, each lasting
// LeftReservationTTL, the hold's with what it took from the other as its
// own. And Stored, Unrecorded, ID, Series and Project read the hold's
// reservation without the lock a renewal writes it under, which is a data
// race.

// refusingReservations is a local store whose reservation writes S3 would
// refuse, while refuse is set: nothing of them is written.
type refusingReservations struct {
	localStore
	refuse *atomic.Bool
}

func (s refusingReservations) reservationStore() reservationStore {
	return refusedWrites{reservationStore: s.localStore.reservationStore(), refuse: s.refuse}
}

type refusedWrites struct {
	reservationStore
	refuse *atomic.Bool
}

func (w refusedWrites) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	if w.refuse.Load() {
		return fmt.Errorf("%w: s3:PutObject of the reservations was refused", errAccrualAccessDenied)
	}
	return w.reservationStore.saveReservations(ctx, d, tok)
}

// heldWrites is a local store whose reservation writes, while hold is set,
// each wait for a receive on release, having said so on entered.
type heldWrites struct {
	localStore
	hold              *atomic.Bool
	entered, released chan struct{}
}

func (s heldWrites) reservationStore() reservationStore {
	return heldSaves{reservationStore: s.localStore.reservationStore(), s: s}
}

type heldSaves struct {
	reservationStore
	s heldWrites
}

func (w heldSaves) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	if w.s.hold.Load() {
		w.s.entered <- struct{}{}
		<-w.s.released
	}
	return w.reservationStore.saveReservations(ctx, d, tok)
}

// leftOf puts in store a reservation of uploadID left by a run that stored
// data: a resume of the upload's gate on another host takes it in.
func leftOf(t *testing.T, store localStore, uploadID string) {
	t.Helper()
	h, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	storing(t, h, uploadID)
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
}

// leftFor is the left reservations of uploadID in store.
func leftFor(t *testing.T, store localStore, uploadID string) (n int) {
	t.Helper()
	for _, r := range storedReservations(t, store) {
		if r.UploadID == uploadID && !r.Left.IsZero() {
			n++
		}
	}
	return n
}

func TestBudgetHold_ARenewalTakesInALeftReservationOnceItsWriteMayHaveLanded(t *testing.T) {
	t.Run("a write S3 refused", func(t *testing.T) {
		base := reservedLifetimeBudget(t, 10)
		leftOf(t, base, "up-1")
		var refuse atomic.Bool
		h, err := testManager(t, refusingReservations{localStore: base, refuse: &refuse}, &bytes.Buffer{}).
			ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		refuse.Store(true)
		require.Error(t, h.Name("up-1"), "the renewal that names it is refused")
		refuse.Store(false)
		require.Equal(t, 1, leftFor(t, base, "up-1"), "the store still holds the left one")

		left, err := h.End()
		require.NoError(t, err)
		assert.False(t, left, "it took nothing in, and its run stored nothing: it is released")
		assert.Equal(t, 1, leftFor(t, base, "up-1"), "one left reservation of the upload, not two")
		assert.Len(t, storedReservations(t, base), 1)
	})
	t.Run("a write that may have landed", func(t *testing.T) {
		base := reservedLifetimeBudget(t, 10)
		leftOf(t, base, "up-1")
		var fail atomic.Bool
		h, err := testManager(t, flakyReservations{localStore: base, fail: &fail}, &bytes.Buffer{}).
			ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		fail.Store(true)
		require.Error(t, h.Name("up-1"))
		fail.Store(false)

		left, err := h.End()
		require.NoError(t, err)
		assert.True(t, left, "the store may hold it with the left one taken in, and that one gone: it is left, erring high")
		assert.Equal(t, 2, leftFor(t, base, "up-1"))
	})
	t.Run("an End while the write is in flight", func(t *testing.T) {
		base := reservedLifetimeBudget(t, 10)
		leftOf(t, base, "up-1")
		s := heldWrites{localStore: base, hold: &atomic.Bool{}, entered: make(chan struct{}), released: make(chan struct{})}
		h, err := testManager(t, s, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		s.hold.Store(true)
		named := make(chan error, 1)
		go func() { named <- h.Name("up-1") }()
		<-s.entered
		s.hold.Store(false)
		type ended struct {
			left bool
			err  error
		}
		end := make(chan ended, 1)
		go func() {
			left, err := h.End()
			end <- ended{left, err}
		}()
		time.Sleep(50 * time.Millisecond) // End reaches the write in flight
		close(s.released)
		require.NoError(t, <-named)
		e := <-end
		require.NoError(t, e.err)
		assert.True(t, e.left, "the write took the left one in and removed it: End leaves the hold's, which holds it now")
		assert.Equal(t, 1, leftFor(t, base, "up-1"))
	})
}

func TestBudgetHold_ItsReservationIsReadUnderTheLockARenewalWritesItUnder(t *testing.T) {
	base := reservedLifetimeBudget(t, 10)
	h, err := testManager(t, base, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	require.NoError(t, h.Name("up-1"))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _, _ = h.ID(), h.Series(), h.Project()
			if err := h.Stored(); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 5 {
		leftOf(t, base, "up-1") // each renewal takes one in, rewriting h's reservation
		require.NoError(t, h.renew())
	}
	close(stop)
	wg.Wait()
	assert.Zero(t, leftFor(t, base, "up-1"))
	require.NoError(t, errors.Join(h.Release()))
}
