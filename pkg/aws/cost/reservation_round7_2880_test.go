package cost

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 7: a gate whose write lost the compare-and-swap kept,
// in its next attempt, what it took of a reservation it replaced in the
// first, though the next attempt's read no longer had it; a completed run
// whose record failed left a 7-day reservation though it stored nothing;
// and the refusal for a reservation that can't be counted said to release
// it by its upload's id, which removes every reservation of the upload, a
// running resume's among them.

func TestReserveWindowBudgets_ALostSwapKeepsNothingOfWhatItReplaced(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	a := testManager(t, store, &bytes.Buffer{})
	h, err := a.ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	h.Refused("s3://b/p")
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)

	// Between the resume's read and its write, the left reservation goes,
	// as when its data is deleted and `budget release` removes it.
	ctx := context.Background()
	raced := raceStore{localStore: store, once: &sync.Once{}, before: func() {
		r, err := store.reservationStore().loadReservations(ctx)
		require.NoError(t, err)
		require.NoError(t, store.reservationStore().saveReservations(ctx, reservationDoc{}, r.token))
	}}
	b := testManager(t, raced, &bytes.Buffer{})
	resumed, err := b.ReserveWindowBudgets("p", "up-1", smallLoad)
	require.NoError(t, err)
	assert.False(t, resumed.VersionRefused(), "its second read has no refused reservation of the upload")
	assert.True(t, resumed.Resumable())
	assert.Empty(t, resumed.Location())
	left, err = resumed.End()
	require.NoError(t, err)
	assert.False(t, left, "nothing it holds is stored, so it is released")
	assert.Empty(t, reservationsIn(t, store))
}

func TestBudgetHold_UnrecordedLeavesOnlyAHoldThatHoldsStoredData(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	m := testManager(t, store, &bytes.Buffer{})
	t.Run("a run that stored nothing", func(t *testing.T) {
		h, err := m.ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		require.NoError(t, h.Name("up-1"))
		require.NoError(t, h.Unrecorded("s3://b/p"))
		assert.False(t, h.Completed(), "no data of it to record")
		left, err := h.End()
		require.NoError(t, err)
		assert.False(t, left, "it is released")
		assert.Empty(t, reservationsIn(t, store))
	})
	t.Run("a run that stored data", func(t *testing.T) {
		h, err := m.ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		storing(t, h, "up-2")
		require.NoError(t, h.Unrecorded("s3://b/p"))
		assert.True(t, h.Completed())
		left, err := h.End()
		require.NoError(t, err)
		assert.True(t, left, "what it stored no record counts")
		rs := storedReservations(t, store)
		require.Len(t, rs, 1)
		assert.False(t, rs[0].Completed.IsZero())
	})
}

func TestReserveWindowBudgets_AnUncountableReservationIsReleasedByItsOwnID(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	m := testManager(t, store, &bytes.Buffer{})
	bad, err := m.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	require.NoError(t, bad.Name("up-1"))
	bad.abandon()
	editReservations(t, store, func(e map[string]any) { firstLoad(e)["bytes"] = -1 })
	_, err = testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.True(t, errors.Is(err, ErrBudgetStoreCorrupt), "%v", err)
	assert.Contains(t, err.Error(), "`cargoship budget release "+bad.res.ID+"` removes it")
	assert.NotContains(t, err.Error(), "cargoship budget release up-1", "which removes every reservation of the upload")
}
