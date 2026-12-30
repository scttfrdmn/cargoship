package cost

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3012: a reservation of upload X that a run left was counted for up to 7
// days after a later record of X counted the same data: an --ignore-budget
// resume records X with no hold, so nothing settled the reservation. A
// record of an upload now settles each reservation of it that a run left
// before the record: the gate doesn't count it, and its write drops it.
// (#3044 review: not one whose run only stopped renewing it, which may
// still be storing; reservation_settled_review_3012_test.go. Round 3: by
// the store's clock where it has one, an S3 store's, and by the record's
// host's, taken as a day earlier, where it hasn't, a local store's, so the
// tests run on both, a reservation left a day and more before the record;
// reservation_settled_round3_3012_test.go.)
//
// #2965: a resume that found its upload completed by a run that hadn't
// recorded it yet left a reservation of it as a completed upload's that no
// record counts, and the other run's record then counted it a second time.
// A record of a completed upload settles such a reservation too.

// heldIDs is the ids of the reservations store holds.
func heldIDs(t *testing.T, store localStore) []string {
	t.Helper()
	var ids []string
	for _, r := range storedReservations(t, store) {
		ids = append(ids, r.ID)
	}
	return ids
}

// TestReserveUploads_ARecordWithNoHoldSettlesTheLeftReservation is the
// issue's first path: a run of up-x stored data and left its reservation,
// and an --ignore-budget resume, which reserves nothing, recorded up-x.
// The gate counted up-x twice, its record and its reservation, until the
// reservation's 7 days ran out.
func TestReserveUploads_ARecordWithNoHoldSettlesTheLeftReservation(t *testing.T) {
	forEachSettleStore(t, -25*time.Hour, func(t *testing.T, s settleStore) {
		s.quota(t, 100)
		h, err := s.gate(t, "", 60)
		require.NoError(t, err)
		storing(t, h, "up-x")
		left, err := h.End()
		require.NoError(t, err)
		require.True(t, left, "the run stored data no record counts")

		s.clock.add(2 * time.Minute)
		s.record(t, "up-x", 60, "s3://b/p") // --ignore-budget: no hold

		s.clock.add(time.Minute)
		m := s.manager(t)
		held, err := m.GateReservations("p", false)
		require.NoError(t, err)
		assert.Empty(t, held, "the record counts what the left reservation holds")

		g, err := m.ReserveWindowBudgets("p", "", volumeLoad(30))
		require.NoError(t, err, "60 GB recorded and 30 in: the left reservation's 60 GB is the record's, counted once")
		notes := strings.Join(g.Notes(), "\n")
		assert.Contains(t, notes, "upload up-x's reservation")
		assert.Contains(t, notes, "a record of the upload made since counts")
		assert.NotContains(t, s.held(t), h.ID(), "the gate's write drops it")
		require.NoError(t, g.Release())
	})
}

// TestReserveUploads_ARecordBeforeTheRunsLastWriteDoesntSettleIt: a
// reservation whose run wrote it after the record, as a run of the upload
// that went on storing beside the one that recorded it does, holds what
// that run stored since, which the record may not count: it stays counted,
// erring high.
func TestReserveUploads_ARecordBeforeTheRunsLastWriteDoesntSettleIt(t *testing.T) {
	store := volumeQuota(t, 200, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Hour)}
	a, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-w", volumeLoad(60))
	require.NoError(t, err)
	storing(t, a, "up-w")
	recordUploadAt(t, clockedManager(t, store, clock), "p", "up-w", 60, "s3://b/p") // another run's, at this host's time

	clock.add(2 * time.Hour) // past the record
	require.NoError(t, a.renew())
	a.abandon()
	clock.add(ReservationTTL)

	m := clockedManager(t, store, clock)
	held, err := m.GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, held, 1, "A wrote its reservation after the record")
	assert.True(t, held[0].Stopped)
	_, err = m.ReserveWindowBudgets("p", "", volumeLoad(100))
	overVolume(t, err)
}

// TestReserveUploads_ALeftReservationAfterTheRecordStaysCounted: a record
// made before a run left its reservation doesn't count what that run went
// on storing: the reservation stays counted.
func TestReserveUploads_ALeftReservationAfterTheRecordStaysCounted(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(time.Hour)} // the record is before the leave
	h, err := gateVolume(t, store, clock, "p", 60)
	require.NoError(t, err)
	storing(t, h, "up-v")
	recordUploadAt(t, clockedManager(t, store, clock), "p", "up-v", 10, "s3://b/p")
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)

	_, err = gateVolume(t, store, clock, "p", 35)
	overVolume(t, err)
	assert.Contains(t, heldIDs(t, store), h.ID())
}

// TestReserveUploads_ARecordSettlesACompletedUploadsReservation is #2965:
// run 2, a resume, found upload up-c completed by run 1, which hadn't
// recorded it yet, and left its reservation as a completed upload's that no
// record counts. Run 1's record then counts the upload: the reservation is
// settled, though the record's time is before run 2 left it, as the record
// was made after run 2's gate. #3044 review, round 3: by the store's clock,
// less a minute, on an S3 store; by its host's, less a day, on a local one.
func TestReserveUploads_ARecordSettlesACompletedUploadsReservation(t *testing.T) {
	forEachSettleStore(t, -25*time.Hour, func(t *testing.T, s settleStore) {
		s.quota(t, 100)
		run2, err := s.gate(t, "up-c", 60)
		require.NoError(t, err)
		require.NoError(t, run2.Stored()) // the stored part of its earlier runs
		s.clock.add(2 * time.Minute)
		s.record(t, "up-c", 60, "s3://b/p")
		s.clock.add(time.Minute) // run 2 leaves after run 1's record
		require.NoError(t, run2.Unrecorded("s3://b/p"))
		left, err := run2.End()
		require.NoError(t, err)
		require.True(t, left, "run 2 saw no record")

		m := s.manager(t)
		held, err := m.GateReservations("p", false)
		require.NoError(t, err)
		assert.Empty(t, held, "run 1's record counts the completed upload")
		g, err := m.ReserveWindowBudgets("p", "", volumeLoad(30))
		require.NoError(t, err, "60 GB recorded and 30 in")
		require.NoError(t, g.Release())
		assert.False(t, slices.Contains(s.held(t), run2.ID()))
	})
}

// TestReserveUploads_ARecordOfAnotherUploadSettlesNothing: only a record
// of the reservation's own upload settles it.
func TestReserveUploads_ARecordOfAnotherUploadSettlesNothing(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-25 * time.Hour)} // a day before the record, by this host's clock
	h, err := gateVolume(t, store, clock, "p", 60)
	require.NoError(t, err)
	storing(t, h, "up-a")
	_, err = h.End()
	require.NoError(t, err)
	recordUploadAt(t, testManager(t, store, &bytes.Buffer{}), "p", "up-b", 10, "s3://b/p")

	_, err = gateVolume(t, store, clock, "p", 35)
	overVolume(t, err)
}
