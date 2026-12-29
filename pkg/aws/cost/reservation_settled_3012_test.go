package cost

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #3012: a reservation of upload X that a run left, or stopped renewing,
// was counted for up to 7 days after a later record of X counted the same
// data: an --ignore-budget resume records X with no hold, so nothing
// settles the reservation; and a resume that completes and records X soon
// after an earlier resume of it was killed releases its own reservation
// while the killed one's is still live, so no renewal drops it. A record of
// an upload now settles every reservation of it whose run stopped writing
// it before the record: the gate doesn't count it, and its write drops it.
//
// #2965: a resume that found its upload completed by a run that hadn't
// recorded it yet left a reservation of it as a completed upload's that no
// record counts, and the other run's record then counted it a second time.
// A record of a completed upload settles such a reservation too.

// recordUploadOf records gb GiB of STANDARD for project through m, as the
// record of upload uploadID: the record a run that completed it makes, at
// this host's time.
func recordUploadOf(t *testing.T, m *Manager, project, uploadID string, gb int64) {
	t.Helper()
	usage := []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: gb * gib, StoredBytes: gb * gib, Objects: 1}}
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), uploadID, usage, "us-east-1", uploadID, project, nil))
}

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
	store := volumeQuota(t, 100, 0)
	// An hour behind this host's clock, which dates the record: the record
	// is after the leave.
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Hour)}
	h, err := gateVolume(t, store, clock, "p", 60)
	require.NoError(t, err)
	storing(t, h, "up-x")
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left, "the run stored data no record counts")

	recordUploadOf(t, clockedManager(t, store, clock), "p", "up-x", 60) // --ignore-budget: no hold

	clock.add(time.Minute)
	m := clockedManager(t, store, clock)
	held, err := m.GateReservations("p", false)
	require.NoError(t, err)
	assert.Empty(t, held, "the record counts what the left reservation holds")

	g, err := m.ReserveWindowBudgets("p", "", volumeLoad(30))
	require.NoError(t, err, "60 GB recorded and 30 in: the left reservation's 60 GB is the record's, counted once")
	notes := strings.Join(g.Notes(), "\n")
	assert.Contains(t, notes, "upload up-x's reservation")
	assert.Contains(t, notes, "a record of the upload made since counts")
	assert.NotContains(t, heldIDs(t, store), h.ID(), "the gate's write drops it")
	require.NoError(t, g.Release())
}

// TestReserveUploads_ARecordAfterAKilledResumeSettlesItsReservation is the
// issue's second path: resume A, holding data an earlier run stored, is
// killed; resume B begins a minute later, counting A's reservation while
// it is live, completes, records and releases. A's reservation then
// expired unrenewed, and was kept, and counted beside B's record, for 7
// days.
func TestReserveUploads_ARecordAfterAKilledResumeSettlesItsReservation(t *testing.T) {
	store := volumeQuota(t, 200, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Hour)}
	a, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-y", volumeLoad(60))
	require.NoError(t, err)
	storing(t, a, "up-y")
	a.abandon() // killed

	clock.add(time.Minute)
	b, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-y", volumeLoad(60))
	require.NoError(t, err, "A's 60 GB and B's: under the 200 GB quota")
	require.NoError(t, b.Stored())
	recordUploadOf(t, clockedManager(t, store, clock), "p", "up-y", 60)
	b.Recorded()
	left, err := b.End()
	require.NoError(t, err)
	require.False(t, left, "B's record counts the upload")

	clock.add(ReservationTTL) // A's reservation has expired, kept for its data
	m := clockedManager(t, store, clock)
	held, err := m.GateReservations("p", false)
	require.NoError(t, err)
	assert.Empty(t, held, "B's record counts what A's reservation holds")
	g, err := m.ReserveWindowBudgets("p", "", volumeLoad(100))
	require.NoError(t, err, "60 GB recorded and 100 in: A's 60 GB is the record's, counted once")
	require.NoError(t, g.Release())
	assert.NotContains(t, heldIDs(t, store), a.ID(), "the gate's write drops it")
}

// TestBudgetHold_ASettledReleaseDropsItsUploadsStoppedReservations: a hold
// whose record counts its upload drops, as it releases, each reservation
// of the upload whose run stopped renewing it or left it, as its settle's
// renewal does (renewLocked): the record counts what they hold.
func TestBudgetHold_ASettledReleaseDropsItsUploadsStoppedReservations(t *testing.T) {
	store := volumeQuota(t, 200, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Hour)}
	a, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-z", volumeLoad(60))
	require.NoError(t, err)
	storing(t, a, "up-z")
	a.abandon()

	clock.add(time.Minute)
	b, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-z", volumeLoad(60))
	require.NoError(t, err)
	require.NoError(t, b.Stored())
	recordUploadOf(t, clockedManager(t, store, clock), "p", "up-z", 60)
	b.Recorded() // A's is still live: the settle's renewal keeps it
	require.Contains(t, heldIDs(t, store), a.ID())

	clock.add(ReservationTTL)
	left, err := b.End()
	require.NoError(t, err)
	require.False(t, left)
	assert.NotContains(t, heldIDs(t, store), a.ID(), "the release of a settled hold drops its upload's stopped reservations")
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
	recordUploadOf(t, clockedManager(t, store, clock), "p", "up-w", 60) // another run's, at this host's time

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
	recordUploadOf(t, clockedManager(t, store, clock), "p", "up-v", 10)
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
// settled, though the record's time is before run 2 left it.
func TestReserveUploads_ARecordSettlesACompletedUploadsReservation(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Minute)}
	run2, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-c", volumeLoad(60))
	require.NoError(t, err)
	require.NoError(t, run2.Stored()) // the stored part of its earlier runs
	clock.add(2 * time.Minute)        // run 2 leaves after run 1's record, by its clock
	recordUploadOf(t, clockedManager(t, store, clock), "p", "up-c", 60)
	require.NoError(t, run2.Unrecorded("s3://b/p"))
	left, err := run2.End()
	require.NoError(t, err)
	require.True(t, left, "run 2 saw no record")

	m := clockedManager(t, store, clock)
	held, err := m.GateReservations("p", false)
	require.NoError(t, err)
	assert.Empty(t, held, "run 1's record counts the completed upload")
	g, err := m.ReserveWindowBudgets("p", "", volumeLoad(30))
	require.NoError(t, err, "60 GB recorded and 30 in")
	require.NoError(t, g.Release())
	assert.False(t, slices.Contains(heldIDs(t, store), run2.ID()))
}

// TestReserveUploads_ARecordOfAnotherUploadSettlesNothing: only a record
// of the reservation's own upload settles it.
func TestReserveUploads_ARecordOfAnotherUploadSettlesNothing(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Hour)}
	h, err := gateVolume(t, store, clock, "p", 60)
	require.NoError(t, err)
	storing(t, h, "up-a")
	_, err = h.End()
	require.NoError(t, err)
	recordUploadOf(t, testManager(t, store, &bytes.Buffer{}), "p", "up-b", 10)

	_, err = gateVolume(t, store, clock, "p", 35)
	overVolume(t, err)
}
