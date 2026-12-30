package cost

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 16: a hold that a record settled kept the Keep it
// was written with while it was storing (round 15), and its renewals wrote
// it back: should its process then die before End, or End's release fail,
// other gates counted the reservation for 7 days, beside the record, as
// one whose run stopped with data no record counts. Before round 15 it
// lapsed within ReservationTTL. Now a hold that settles is written at once
// with no stored data and no Keep, so it lapses at its expiry.

// storingRecorded is a hold on store, of a manager on clock, whose run
// stored data, was renewed, and whose record then counted that data: a
// resume's of upload, taking in its left reservation, when resume is set.
func storingRecorded(t *testing.T, store BudgetStore, clock *pinnedClock, resume bool) *BudgetHold {
	t.Helper()
	m := clockedManager(t, store, clock)
	var h *BudgetHold
	var err error
	if resume {
		h, err = m.ReserveWindowBudgets("p", "up-1", smallLoad)
		require.NoError(t, err)
		require.False(t, h.res.Stored.IsZero(), "it took in the left one's data")
	} else {
		h, err = m.ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		storing(t, h, "up-1")
	}
	clock.add(time.Minute)
	require.NoError(t, h.renew())
	h.Recorded(UploadRecord{})
	return h
}

// assertLapses asserts that, past ReservationTTL, no gate on store counts
// a reservation, and the next write drops it.
func assertLapses(t *testing.T, store localStore, clock *pinnedClock) {
	t.Helper()
	rs := storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.True(t, rs[0].Keep.IsZero(), "settled, it isn't kept for stored data: %s", rs[0].Keep)
	assert.True(t, rs[0].Stored.IsZero(), "nor marked as holding data no record counts")
	clock.add(ReservationTTL + time.Minute)
	held, err := clockedManager(t, store, clock).GateReservations("p", false)
	require.NoError(t, err)
	assert.Empty(t, held, "it lapsed at its expiry")
	h, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "not counted beside the record")
	require.NoError(t, h.Release())
	assert.Empty(t, storedReservations(t, store), "dropped")
}

func TestBudgetHold_ARecordedHoldWhoseRunDiesLapsesAtItsExpiry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		resume         bool
		renewedSettled bool
	}{
		{"its own run's data", false, false},
		{"its own run's data, renewed once settled", false, true},
		{"a resume's, with a left one's data taken in", true, false},
		{"a resume's, renewed once settled", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := reservedLifetimeBudget(t, 10)
			clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
			if tc.resume {
				leftOn(t, base, "up-1", clock)
			}
			h := storingRecorded(t, base, clock, tc.resume)
			if tc.renewedSettled {
				clock.add(time.Minute)
				require.NoError(t, h.renew())
			}
			h.abandon() // its process died before End
			assertLapses(t, base, clock)
		})
	}
}

func TestBudgetHold_ARecordedHoldWhoseReleaseFailsLapsesAtItsExpiry(t *testing.T) {
	var fail atomic.Bool
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	h := storingRecorded(t, flakyReservations{localStore: base, fail: &fail}, clock, false)
	fail.Store(true)
	left, err := h.End()
	fail.Store(false)
	require.Error(t, err)
	assert.False(t, left, "released, not left: a record counts it")
	assert.Contains(t, err.Error(), "other gates count it until "+h.Expires().UTC().Format(time.RFC3339),
		"until its expiry")
	assert.NotContains(t, err.Error(), h.Expires().Add(LeftReservationTTL-ReservationTTL).UTC().Format("2006-01-02"),
		"not 7 days on")
	assert.NotContains(t, err.Error(), "no record counts")
	assertLapses(t, base, clock)
}

// A settle whose write fails and a release that fails leave the store as
// its last write had it: kept for the data it held. The release error says
// so, and that a record counts that data, not that none does.
func TestBudgetHold_ARecordedHoldThatCantBeWrittenSaysWhatTheStoreHolds(t *testing.T) {
	var fail atomic.Bool
	base := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	m := clockedManager(t, flakyReservations{localStore: base, fail: &fail}, clock)
	h, err := m.ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	kept := storedReservations(t, base)[0].Keep
	fail.Store(true)
	h.Recorded(UploadRecord{})
	_, err = h.End()
	fail.Store(false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a record counts what its run stored")
	assert.Contains(t, err.Error(), kept.UTC().Format(time.RFC3339))
	assert.Contains(t, err.Error(), ReleaseCommand(h.ID()))
}
