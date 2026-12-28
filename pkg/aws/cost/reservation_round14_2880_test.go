package cost

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 14: a write of a gate's that landed, its answer lost,
// was kept once it expired only from that gate's own writes (round 13).
// Another process's write, a renewal or another upload's gate, dropped it
// as a dead run's once it was past ReservationTTL, and the left reservation
// it replaced was gone: the gate's next read had neither, so a retry that
// was written held nothing stored, and a refusal had nothing to leave.

func TestReserveUploads_AWriteThatLandedIsKeptOnceAnotherWriterDropsIt(t *testing.T) {
	resume := HoldRequest{UploadID: "up-1", Loads: [][]NewUpload{smallLoad}}
	setUp := func(t *testing.T, then func(base localStore)) (localStore, *Manager) {
		t.Helper()
		base := reservedLifetimeBudget(t, 10)
		leftOf(t, base, "up-1")
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		r := &raced{armed: true, landed: true, then: func() {
			clock.add(ReservationTTL + time.Minute)
			// Another upload's gate, on the same clock, dropped the expired
			// copy as a dead run's. Round 15: it keeps it, as it holds the
			// left one's stored data (Keep).
			other := testManager(t, base, &bytes.Buffer{})
			other.SetAccrualClock(clock.now)
			h, err := other.ReserveWindowBudgets("p", "", smallLoad)
			require.NoError(t, err)
			require.NoError(t, h.Release())
			rs := storedReservations(t, base)
			require.Len(t, rs, 1, "the left one is gone, replaced by the landed copy, which is kept")
			assert.True(t, rs[0].Left.IsZero() && !rs[0].live(clock.now()) && !rs[0].Stored.IsZero(),
				"the landed copy, expired, holding the left one's data")
			if then != nil {
				then(base)
			}
		}}
		m := testManager(t, racedStore{localStore: base, r: r}, &bytes.Buffer{})
		m.SetAccrualClock(clock.now)
		return base, m
	}
	assertLeft := func(t *testing.T, base localStore) {
		t.Helper()
		rs := storedReservations(t, base)
		require.Len(t, rs, 1, "one reservation of the upload, which counts the left one's data")
		assert.Equal(t, "up-1", rs[0].UploadID)
		assert.False(t, rs[0].Left.IsZero(), "left, lasting LeftReservationTTL")
		assert.False(t, rs[0].Stored.IsZero(), "with the left one's data")
	}
	t.Run("then a refusal", func(t *testing.T) {
		base, m := setUp(t, func(base localStore) {
			require.NoError(t, testManager(t, base, &bytes.Buffer{}).SetProjectBudget("p", 0.0001, 0, 0.8, 0.8))
		})
		_, err := m.ReserveUploads("p", resume)
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over)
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
