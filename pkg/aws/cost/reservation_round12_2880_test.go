package cost

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 12: a gate ended the reservations of its writes that
// may have landed (round 11) by leaving them, and a leave writes its
// reservation whether the store has it or not. A gate that lost a real
// race, nothing of its write stored, and then refused, so wrote a second
// left reservation of its upload, beside the one it would have replaced,
// for LeftReservationTTL. And a gate whose budget was removed after a
// write of its landed returned no holds and no error, which didn't end
// that write's reservation: it lapsed within ReservationTTL, and the left
// one it replaced was gone.

// raced is how the next reservation write of a racedStore goes, once
// armed: answered as a conflict, having been stored first when landed is
// set, after which then runs.
type raced struct {
	mu            sync.Mutex
	armed, landed bool
	then          func()
}

// racedStore is a local store whose next reservation write goes as r says.
type racedStore struct {
	localStore
	r *raced
}

func (s racedStore) reservationStore() reservationStore {
	return racedWrites{reservationStore: s.localStore.reservationStore(), r: s.r}
}

type racedWrites struct {
	reservationStore
	r *raced
}

func (w racedWrites) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	w.r.mu.Lock()
	armed, landed, then := w.r.armed, w.r.landed, w.r.then
	w.r.armed = false
	w.r.mu.Unlock()
	if !armed {
		return w.reservationStore.saveReservations(ctx, d, tok)
	}
	if landed {
		if err := w.reservationStore.saveReservations(ctx, d, tok); err != nil {
			return err
		}
	}
	if then != nil {
		then()
	}
	return fmt.Errorf("conditional put: %w", ErrBudgetStoreConflict)
}

func TestReserveUploads_AGateEndsOnlyTheReservationsOfItsWritesThatLanded(t *testing.T) {
	resume := HoldRequest{UploadID: "up-1", Loads: [][]NewUpload{smallLoad}}
	t.Run("a race lost, nothing stored, then a refusal", func(t *testing.T) {
		base := reservedLifetimeBudget(t, 10)
		leftOf(t, base, "up-1")
		r := &raced{armed: true, then: func() {
			require.NoError(t, testManager(t, base, &bytes.Buffer{}).SetProjectBudget("p", 0.0001, 0, 0.8, 0.8))
		}}
		_, err := testManager(t, racedStore{localStore: base, r: r}, &bytes.Buffer{}).ReserveUploads("p", resume)
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over, "the retry's check refuses")
		rs := storedReservations(t, base)
		require.Len(t, rs, 1, "the left one alone: the gate's write wasn't stored, and none is added")
		assert.Equal(t, 1, leftFor(t, base, "up-1"))
	})
	t.Run("a write that landed, then its budget removed", func(t *testing.T) {
		base := reservedLifetimeBudget(t, 10)
		leftOf(t, base, "up-1")
		r := &raced{armed: true, landed: true, then: func() {
			require.NoError(t, testManager(t, base, &bytes.Buffer{}).RemoveProjectBudget("p"))
		}}
		holds, err := testManager(t, racedStore{localStore: base, r: r}, &bytes.Buffer{}).ReserveUploads("p", resume)
		require.NoError(t, err, "no budget to check")
		assert.Empty(t, holds)
		rs := storedReservations(t, base)
		require.Len(t, rs, 1, "the gate's, which replaced the left one")
		assert.False(t, rs[0].Left.IsZero(), "left, lasting LeftReservationTTL, not a held one lapsing in ReservationTTL")
		assert.False(t, rs[0].Stored.IsZero(), "with the left one's data")
	})
	t.Run("a write that landed, holding nothing stored, then its budget removed", func(t *testing.T) {
		base := reservedLifetimeBudget(t, 10)
		r := &raced{armed: true, landed: true, then: func() {
			require.NoError(t, testManager(t, base, &bytes.Buffer{}).RemoveProjectBudget("p"))
		}}
		_, err := testManager(t, racedStore{localStore: base, r: r}, &bytes.Buffer{}).ReserveUploads("p", resume)
		require.NoError(t, err)
		assert.Empty(t, storedReservations(t, base), "removed: it holds nothing stored")
	})
}
