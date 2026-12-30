package cost

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #3044 review: a record settled a reservation of its upload by comparing
// the record's time, on its host's clock, with the reservation's, on the
// store's, so a recording host whose clock ran ahead settled reservations
// written after its record; by the upload id alone, so a record of the
// same id under another project, or at another location, settled it; and
// whether its run left it or only stopped renewing it, though a run that
// stopped renewing may still be storing. A settled hold's release dropped
// every left or stopped reservation of its upload, those written after its
// record too.

// recordUploadAt is recordUploadOf, its record locating the upload at
// location.
func recordUploadAt(t *testing.T, m *Manager, project, uploadID string, gb int64, location string) {
	t.Helper()
	usage := []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: gb * gib, StoredBytes: gb * gib, Objects: 1,
		Location: location}}
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), uploadID, usage, "us-east-1", uploadID, project, nil))
}

// TestReserveUploads_ARecordFromAHostAheadOfTheStoreSettlesNothingWrittenAfterIt:
// the recording host's clock runs 10 minutes ahead of the store's, and the
// run that left the reservation went on storing for 5 minutes after the
// record. The record's time, by its host's clock, is after the leave; by
// the store's it is before, and the reservation holds what the record
// doesn't count.
func TestReserveUploads_ARecordFromAHostAheadOfTheStoreSettlesNothingWrittenAfterIt(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-10 * time.Minute)} // the store's; this host, which dates the record, is ahead
	h, err := gateVolume(t, store, clock, "p", 60)
	require.NoError(t, err)
	storing(t, h, "up-s")
	recordUploadOf(t, clockedManager(t, store, clock), "p", "up-s", 10)
	clock.add(5 * time.Minute) // the run goes on storing, and leaves after the record
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)

	m := clockedManager(t, store, clock)
	held, err := m.GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, held, 1, "it was left after the record, by the store's clock")
	_, err = m.ReserveWindowBudgets("p", "", volumeLoad(35))
	overVolume(t, err)
	assert.Contains(t, heldIDs(t, store), h.ID())
}

// TestReserveUploads_ARecordUnderAnotherProjectSettlesNothing: a record of
// the same upload id under project q counts nothing of project p's.
func TestReserveUploads_ARecordUnderAnotherProjectSettlesNothing(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Hour)}
	h, err := gateVolume(t, store, clock, "p", 60)
	require.NoError(t, err)
	storing(t, h, "up-q")
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
	recordUploadOf(t, clockedManager(t, store, clock), "q", "up-q", 60)

	_, err = gateVolume(t, store, clock, "p", 50)
	overVolume(t, err)
	assert.Contains(t, heldIDs(t, store), h.ID())
}

// TestReserveUploads_ARecordAtAnotherLocationSettlesNothing: a record of
// the upload at another location than the reservation's counts nothing it
// holds; one at its location settles it.
func TestReserveUploads_ARecordAtAnotherLocationSettlesNothing(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Hour)}
	run, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-l", volumeLoad(60))
	require.NoError(t, err)
	require.NoError(t, run.Stored())
	require.NoError(t, run.Unrecorded("s3://b/one"))
	left, err := run.End()
	require.NoError(t, err)
	require.True(t, left)

	recordUploadAt(t, clockedManager(t, store, clock), "p", "up-l", 10, "s3://b/two")
	_, err = gateVolume(t, store, clock, "p", 35)
	overVolume(t, err) // 10 recorded, 60 reserved and 35 in
	require.Contains(t, heldIDs(t, store), run.ID())

	recordUploadAt(t, clockedManager(t, store, clock), "p", "up-l", 10, "s3://b/one")
	g, err := gateVolume(t, store, clock, "p", 35)
	require.NoError(t, err, "20 recorded and 35 in: the reservation is the second record's")
	require.NoError(t, g.Release())
	assert.NotContains(t, heldIDs(t, store), run.ID())
}

// TestReserveUploads_AStoppedReservationIsntSettledByARecord: resume A,
// holding data an earlier run stored, is killed, and resume B records the
// upload. A's run stopped renewing its reservation, but a run that stops
// renewing (a host suspended, or cut off from the budget store) may still
// be storing: no record settles it. It stays counted, erring high, as long
// as it is kept for its data.
func TestReserveUploads_AStoppedReservationIsntSettledByARecord(t *testing.T) {
	store := volumeQuota(t, 200, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(-time.Hour)}
	a, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-y", volumeLoad(60))
	require.NoError(t, err)
	storing(t, a, "up-y")
	a.abandon() // killed, or suspended

	clock.add(time.Minute)
	b, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-y", volumeLoad(60))
	require.NoError(t, err)
	require.NoError(t, b.Stored())
	recordUploadOf(t, clockedManager(t, store, clock), "p", "up-y", 60)
	b.Recorded()
	left, err := b.End()
	require.NoError(t, err)
	require.False(t, left)

	clock.add(ReservationTTL) // A's has expired, kept for its data
	m := clockedManager(t, store, clock)
	held, err := m.GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.True(t, held[0].Stopped)
	_, err = m.ReserveWindowBudgets("p", "", volumeLoad(100))
	overVolume(t, err) // 60 recorded, A's 60 and 100 in
	assert.Contains(t, heldIDs(t, store), a.ID())
}

// TestBudgetHold_ASettledHoldKeepsAReservationWrittenAfterItsRecord: run C,
// a resume of the upload beside run B, renews its reservation after B's
// record, so it may hold what C stored since, which B's record doesn't
// count. B's release, or a renewal of B's after its settle, dropped it once
// C had left it, or died. The store's clock is ahead of this host's, so
// the ledger's record, by this host's clock, settles nothing here.
func TestBudgetHold_ASettledHoldKeepsAReservationWrittenAfterItsRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		// end ends C's run, and then B's hold, at the clock's time.
		end func(t *testing.T, b, c *BudgetHold, clock *pinnedClock)
	}{
		{"C dies, then B is released", func(t *testing.T, b, c *BudgetHold, clock *pinnedClock) {
			c.abandon()
			clock.add(ReservationTTL + time.Minute)
			left, err := b.End()
			require.NoError(t, err)
			require.False(t, left)
		}},
		{"C leaves, then B is released", func(t *testing.T, b, c *BudgetHold, clock *pinnedClock) {
			left, err := c.End()
			require.NoError(t, err)
			require.True(t, left)
			left, err = b.End()
			require.NoError(t, err)
			require.False(t, left)
		}},
		{"C leaves, then B renews", func(t *testing.T, b, c *BudgetHold, clock *pinnedClock) {
			left, err := c.End()
			require.NoError(t, err)
			require.True(t, left)
			clock.add(time.Minute)
			require.NoError(t, b.renew())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := volumeQuota(t, 1000, 0)
			clock := &pinnedClock{at: time.Now().UTC().Add(time.Hour)}
			b, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-r", volumeLoad(60))
			require.NoError(t, err)
			require.NoError(t, b.Stored())
			c, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-r", volumeLoad(60))
			require.NoError(t, err)
			require.NoError(t, c.Stored())

			recordUploadOf(t, clockedManager(t, store, clock), "p", "up-r", 60)
			b.Recorded() // C's is live: kept
			clock.add(time.Minute)
			require.NoError(t, c.renew(), "C renews after B's record, storing")
			tc.end(t, b, c, clock)
			assert.Contains(t, heldIDs(t, store), c.ID(), "C's run wrote it after B's record")
			if b.ended {
				return
			}
			require.NoError(t, b.Release())
			assert.Contains(t, heldIDs(t, store), c.ID())
		})
	}
}

// TestBudgetHold_ASettledHoldDropsACompletedUploadsReservation is #2965 by
// the hold's path: run 2 found the upload completed by run 1, which hadn't
// recorded it yet, and left its reservation as a completed upload's after
// run 1's settle. Run 1's record counts the completed upload, so its
// release drops it, whichever clock is ahead.
func TestBudgetHold_ASettledHoldDropsACompletedUploadsReservation(t *testing.T) {
	store := volumeQuota(t, 1000, 0)
	clock := &pinnedClock{at: time.Now().UTC().Add(time.Hour)}
	run1, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-c", volumeLoad(60))
	require.NoError(t, err)
	require.NoError(t, run1.Stored())
	run2, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-c", volumeLoad(60))
	require.NoError(t, err)
	require.NoError(t, run2.Stored())
	require.NoError(t, run2.Unrecorded("s3://b/c"))

	recordUploadAt(t, clockedManager(t, store, clock), "p", "up-c", 60, "s3://b/c")
	run1.Recorded() // run 2's is live: kept
	left, err := run2.End()
	require.NoError(t, err)
	require.True(t, left, "run 2 saw no record")
	require.Contains(t, heldIDs(t, store), run2.ID())

	left, err = run1.End()
	require.NoError(t, err)
	require.False(t, left)
	assert.NotContains(t, heldIDs(t, store), run2.ID(), "run 1's record counts the completed upload")
}

// TestBudgetHold_ASettledHoldScopesWhatItDrops: a settled hold's release
// drops no reservation of the same upload id under another project.
func TestBudgetHold_ASettledHoldScopesWhatItDrops(t *testing.T) {
	store := volumeQuota(t, 1000, 0)
	require.NoError(t, testManager(t, store, &bytes.Buffer{}).SetProjectBudget("q", 0, 1000, 0.8, 0.8))
	clock := &pinnedClock{at: time.Now().UTC().Add(time.Hour)}
	other, err := clockedManager(t, store, clock).ReserveWindowBudgets("q", "up-o", volumeLoad(60))
	require.NoError(t, err)
	require.NoError(t, other.Stored())
	require.NoError(t, other.Unrecorded("s3://b/o"))
	run, err := clockedManager(t, store, clock).ReserveWindowBudgets("p", "up-o", volumeLoad(60))
	require.NoError(t, err)
	require.NoError(t, run.Stored())
	recordUploadAt(t, clockedManager(t, store, clock), "p", "up-o", 60, "s3://b/o")
	run.Recorded()
	left, err := other.End()
	require.NoError(t, err)
	require.True(t, left)

	left, err = run.End()
	require.NoError(t, err)
	require.False(t, left)
	assert.Contains(t, heldIDs(t, store), other.ID(), "project q's is not project p's upload")
}
