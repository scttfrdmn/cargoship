package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3044 review, round 4. A hold's own record, on a local store, was dated a
// day before its host's time, and compared with when what its renewal took
// in may have been stored: a resume that took in the reservation of the run
// that crashed before it, and recorded the upload within the day, wasn't
// released, as v0.56.0 released it. A record was dated by the store's clock
// as this host's clock less the skew its book last measured, so a step of
// this host's clock since then dated it later. And a record of the hold's
// run, or a listing, settled what its gate took in of a run still holding
// its reservation, which may store until that reservation's expiry.

// TestBudgetHold_AResumeAfterACrashIsReleasedByItsRecord: run A stores
// upload up-1 and its process dies; a resume, by another process, takes in
// A's reservation, which no run renews, at its gate or, gated within A's
// expiry, at its renewal after it, and records the upload 20 minutes after
// A died. A stored nothing after the resume took it in, before its record,
// so the record counts it, on either store.
func TestBudgetHold_AResumeAfterACrashIsReleasedByItsRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		// gateAfter is how long after A died the resume gates.
		gateAfter time.Duration
	}{
		{"its renewal takes the dead run's in", time.Minute},
		{"its gate takes the dead run's in", ReservationTTL + time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
				s.quota(t, 200)
				a, err := s.gate(t, "up-1", 60)
				require.NoError(t, err)
				require.NoError(t, a.Stored())
				a.abandon() // its process died
				s.clock.add(tc.gateAfter)
				m := s.manager(t)
				r, err := m.ReserveWindowBudgets("p", "up-1", volumeLoad(60))
				require.NoError(t, err)
				if tc.gateAfter < ReservationTTL {
					require.Contains(t, s.held(t), a.ID(), "A's is live at the resume's gate")
					s.clock.add(ReservationTTL)
					require.NoError(t, r.renew(), "the resume's renewal takes A's in")
				}
				require.NotContains(t, s.held(t), a.ID())

				s.clock.add(4 * time.Minute)
				r.Recording()                                     // round 5: its run begins its record
				recordUploadAt(t, m, "p", "up-1", 60, "s3://b/p") // the resume completes, 20 minutes after A died
				assert.True(t, r.Recorded(m.UploadRecord("p", "up-1", "s3://b/p")), "its record counts what A stored")
				left, err := r.End()
				require.NoError(t, err)
				assert.False(t, left, "released")
				assert.Empty(t, s.held(t))
			})
		})
	}
}

// TestRecordAccrual_AStepOfTheHostsClockDoesntDateARecordLater: B's book
// reads the store at T0, as at its gate, and NTP, or a VM's resume, steps
// B's clock two hours ahead; B records upload up-1 ten seconds later, by
// the store's clock, and C, a run of it beside B, leaves its reservation two
// minutes after that. B's record is dated by the store's clock, from the
// read and the time since it, which no step of B's clock moves, so it
// doesn't settle what C left after it.
func TestRecordAccrual_AStepOfTheHostsClockDoesntDateARecordLater(t *testing.T) {
	clock := &pinnedClock{at: time.Now().UTC()} // the store's
	s := settleStore{BudgetStore: clockedS3Store(t, clock), clock: clock, s3: true}
	s.quota(t, 100)
	c, err := s.gate(t, "up-1", 60)
	require.NoError(t, err)
	require.NoError(t, c.Stored())

	host := &pinnedClock{at: clock.now()} // B's
	b := clockedManager(t, s.BudgetStore, host)
	b.accrualBook().mono = clock.now // the time since a read, which a step of B's clock doesn't move
	require.NoError(t, b.Reload())
	host.add(2 * time.Hour)
	clock.add(10 * time.Second)
	recordUploadAt(t, b, "p", "up-1", 10, "s3://b/p")
	clock.add(2 * time.Minute)
	left, err := c.End()
	require.NoError(t, err)
	require.True(t, left, "C left after B's record")

	_, err = s.gate(t, "", 35)
	overVolume(t, err) // 10 recorded, C's 60 and 35 in
	assert.Contains(t, s.held(t), c.ID(), "B's record doesn't settle what C left after it")
}

// TestBudgetHold_ItsRecordDoesntSettleALiveReservationItsGateTookIn: a
// process gates upload up-1 again while its first hold of it holds its
// reservation, live, as a run still storing does; the second gate takes the
// first's reservation in, which the first's run may store under until it
// expires. A record the second's run makes a minute later, or a listing,
// doesn't count what the first's run stores after it, so neither releases
// the second's reservation.
func TestBudgetHold_ItsRecordDoesntSettleALiveReservationItsGateTookIn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		settle func(h *BudgetHold, rec UploadRecord) bool
	}{
		{"its record", func(h *BudgetHold, rec UploadRecord) bool { return h.Recorded(rec) }},
		{"its record of a listing", func(h *BudgetHold, rec UploadRecord) bool { h.RecordedListed(rec); return false }},
		{"a listing that found none of it", func(h *BudgetHold, _ UploadRecord) bool { h.Cleared(); return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
				s.quota(t, 200)
				m := s.manager(t)
				first, err := m.ReserveWindowBudgets("p", "up-1", volumeLoad(60))
				require.NoError(t, err)
				require.NoError(t, first.Stored())
				second, err := m.ReserveWindowBudgets("p", "up-1", volumeLoad(60))
				require.NoError(t, err)
				require.NotContains(t, s.held(t), first.ID(), "the second gate took the first's in, live")

				s.clock.add(time.Minute)
				recordUploadAt(t, m, "p", "up-1", 60, "s3://b/p")
				assert.False(t, tc.settle(second, m.UploadRecord("p", "up-1", "s3://b/p")))
				left, err := second.End()
				require.NoError(t, err)
				assert.True(t, left, "left, holding what the first's run may store until its reservation expires")
				first.abandon()
			})
		})
	}
}
