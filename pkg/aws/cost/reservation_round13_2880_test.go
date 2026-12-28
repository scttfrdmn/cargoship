package cost

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 13: a write of a gate's that landed, its answer
// lost, holds a reservation that expires ReservationTTL after it, and a
// gate whose later attempts ran past that dropped it as expired: endLanded's
// rewrite did before it could leave it, and a retry's judge did before the
// gate could take in what it held. The left reservation it replaced was
// gone, so what that one's run stored was counted nowhere.

func TestReserveUploads_AWriteThatLandedIsKeptOnceItExpires(t *testing.T) {
	resume := HoldRequest{UploadID: "up-1", Loads: [][]NewUpload{smallLoad}}
	setUp := func(t *testing.T, then func(base localStore, clock *pinnedClock)) (localStore, *Manager) {
		t.Helper()
		base := reservedLifetimeBudget(t, 10)
		leftOf(t, base, "up-1")
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		r := &raced{armed: true, landed: true, then: func() {
			clock.add(ReservationTTL + time.Minute) // the gate's next attempt runs past the landed one's expiry
			if then != nil {
				then(base, clock)
			}
		}}
		m := testManager(t, racedStore{localStore: base, r: r}, &bytes.Buffer{})
		m.SetAccrualClock(clock.now)
		return base, m
	}
	assertLeft := func(t *testing.T, base localStore) {
		t.Helper()
		rs := storedReservations(t, base)
		require.Len(t, rs, 1, "the gate's, which replaced the left one")
		assert.Equal(t, "up-1", rs[0].UploadID)
		assert.False(t, rs[0].Left.IsZero(), "left, lasting LeftReservationTTL")
		assert.False(t, rs[0].Stored.IsZero(), "with the left one's data")
	}
	t.Run("then a refusal", func(t *testing.T) {
		base, m := setUp(t, func(base localStore, _ *pinnedClock) {
			require.NoError(t, testManager(t, base, &bytes.Buffer{}).SetProjectBudget("p", 0.0001, 0, 0.8, 0.8))
		})
		_, err := m.ReserveUploads("p", resume)
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over)
		assertLeft(t, base)
	})
	t.Run("then its budget removed", func(t *testing.T) {
		base, m := setUp(t, func(base localStore, _ *pinnedClock) {
			require.NoError(t, testManager(t, base, &bytes.Buffer{}).RemoveProjectBudget("p"))
		})
		holds, err := m.ReserveUploads("p", resume)
		require.NoError(t, err)
		assert.Empty(t, holds)
		assertLeft(t, base)
	})
	t.Run("then a retry that is written", func(t *testing.T) {
		base, m := setUp(t, nil)
		holds, err := m.ReserveUploads("p", resume)
		require.NoError(t, err)
		require.Len(t, holds, 1)
		left, err := holds[0].End()
		require.NoError(t, err)
		assert.True(t, left, "the hold took in what its landed write held: it is left, not released")
		assertLeft(t, base)
	})
}
