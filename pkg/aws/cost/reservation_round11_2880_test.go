package cost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 11: a reservations PUT whose answer was lost may
// have landed, and the SDK's retry of it, against the ETag it replaced, is
// then answered 412: a conflict. A renewal that took in a left reservation
// in that write forgot it: its next attempt read the hold's own reservation
// with the left one's marks and wrote the hold's over it without them, and
// a conflict on the last attempt, or a read that failed after one, left the
// hold as it was. Either way the hold, reserved, released its reservation
// as it ended, and what the left one's run stored was counted nowhere.

// landing is how the reservation writes of a landingStore go: the next
// conflicts of them are stored and then answered as a conflict, as a PUT
// whose answer was lost is once the SDK's retry of it is refused; and
// after the last of those, the next failLoads reads fail.
type landing struct {
	mu                   sync.Mutex
	conflicts, failLoads int
	armed                bool
}

// arm makes the next conflicts writes land and answer a conflict, and the
// failLoads reads after them fail.
func (l *landing) arm(conflicts, failLoads int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conflicts, l.failLoads, l.armed = conflicts, failLoads, false
}

// landingStore is a local store whose reservation writes go as l says.
type landingStore struct {
	localStore
	l *landing
}

func (s landingStore) reservationStore() reservationStore {
	return landingWrites{reservationStore: s.localStore.reservationStore(), l: s.l}
}

type landingWrites struct {
	reservationStore
	l *landing
}

func (w landingWrites) loadReservations(ctx context.Context) (reservationRead, error) {
	w.l.mu.Lock()
	fail := w.l.armed && w.l.failLoads > 0
	if fail {
		w.l.failLoads--
	}
	w.l.mu.Unlock()
	if fail {
		return reservationRead{}, errors.New("injected reservations read failure")
	}
	return w.reservationStore.loadReservations(ctx)
}

func (w landingWrites) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	if err := w.reservationStore.saveReservations(ctx, d, tok); err != nil {
		return err
	}
	w.l.mu.Lock()
	defer w.l.mu.Unlock()
	if w.l.conflicts == 0 {
		return nil
	}
	w.l.conflicts--
	w.l.armed = w.l.conflicts == 0
	return fmt.Errorf("conditional put (its answer lost, the retry refused): %w", ErrBudgetStoreConflict)
}

func TestBudgetHold_ARenewalThatMayHaveLandedKeepsWhatItTookIn(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		conflicts, failLoads int
		fails                bool
	}{
		{name: "a conflict, then a retry that is written", conflicts: 1},
		{name: "a conflict on the last attempt", conflicts: reservationAttempts, fails: true},
		{name: "a conflict, then a read that fails", conflicts: 1, failLoads: 1, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := reservedLifetimeBudget(t, 10)
			leftOf(t, base, "up-1")
			l := &landing{}
			h, err := testManager(t, landingStore{localStore: base, l: l}, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
			require.NoError(t, err)
			l.arm(tc.conflicts, tc.failLoads)
			err = h.Name("up-1") // its renewal takes the left one in
			if tc.fails {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, leftFor(t, base, "up-1"), "the write that took it in landed")

			left, err := h.End()
			require.NoError(t, err)
			assert.True(t, left, "it holds what the left one's run stored: it is left, not released")
			rs := storedReservations(t, base)
			require.Len(t, rs, 1, "the hold's, which counts the left one's data")
			assert.Equal(t, h.ID(), rs[0].ID)
			assert.False(t, rs[0].Left.IsZero())
			assert.False(t, rs[0].Stored.IsZero(), "with the left one's marks")
		})
	}
}

func TestBudgetHold_ALeaveThatMayHaveLandedStaysLeft(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failLoads int
	}{
		{name: "a conflict, then a retry that is written"},
		{name: "a conflict, then a read that fails", failLoads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := reservedLifetimeBudget(t, 10)
			l := &landing{}
			h, err := testManager(t, landingStore{localStore: base, l: l}, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
			require.NoError(t, err)
			storing(t, h, "up-1")
			l.arm(1, tc.failLoads)
			left, _ := h.End()
			assert.True(t, left)
			assert.Equal(t, 1, leftFor(t, base, "up-1"), "the leave landed, and the store keeps it left")
			rs := storedReservations(t, base)
			require.Len(t, rs, 1)
			assert.False(t, rs[0].Stored.IsZero())
		})
	}
}

// And a resume's gate whose write replaced the left reservation of its
// upload, and may have landed, then gave up or refused: the reservation it
// may have written, with what the left one held, lapsed within
// ReservationTTL, as no hold renewed it, and the left one was gone.
func TestReserveUploads_AGateThatMayHaveWrittenAndFailsLeavesWhatItTookIn(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		conflicts, failLoads int
	}{
		{name: "a conflict on the last attempt", conflicts: reservationAttempts},
		{name: "a conflict, then a read that fails", conflicts: 1, failLoads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := reservedLifetimeBudget(t, 10)
			leftOf(t, base, "up-1")
			l := &landing{}
			l.arm(tc.conflicts, tc.failLoads)
			_, err := testManager(t, landingStore{localStore: base, l: l}, &bytes.Buffer{}).
				ReserveUploads("p", HoldRequest{UploadID: "up-1", Loads: [][]NewUpload{smallLoad}})
			require.Error(t, err, "the gate gives up")
			rs := storedReservations(t, base)
			require.Len(t, rs, 1, "one reservation of the upload, which counts the left one's data")
			assert.Equal(t, "up-1", rs[0].UploadID)
			assert.False(t, rs[0].Left.IsZero(), "left, lasting LeftReservationTTL, not a held one lapsing in ReservationTTL")
			assert.False(t, rs[0].Stored.IsZero())
		})
	}
}
