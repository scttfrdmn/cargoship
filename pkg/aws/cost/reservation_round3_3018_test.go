package cost

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3018 review, round 3: `budget release`'s help named the one reservation
// a first dry run that finds nothing releases as one "budget status says
// may have stored data", which a refusal and status say of a run whose
// failure's cleanup removed its resume state too, whose data S3 confirmed;
// and the lines of an unconfirmed one that failed so, or was refused, or
// whose source is gone, didn't say S3 confirmed none of it. And a gate's
// reservation, or a renewal's, that records no location took in the left
// ones of its upload at two locations, and named only the last: what the
// other's run stored was counted, but named where it isn't.

// unconfirmedMark is what a refusal's and `budget status`'s lines say only
// of a reservation whose run S3 confirmed none of the writes of, and left
// it: the release help's mark of the one a first dry run at its recorded
// location that finds nothing releases.
const unconfirmedMark = "S3 confirmed none of its chunks or files as stored"

func TestLeftReservationText_OnlyAnUnconfirmedOneItsRunLeftSaysS3ConfirmedNoneOfIt(t *testing.T) {
	left := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		mod  func(*GateReservation)
	}{
		{"its state removed", func(r *GateReservation) { r.StateRemoved, r.NoResume = true, true }},
		{"refused", func(r *GateReservation) { r.Refused = true }},
		{"its source gone", func(r *GateReservation) { r.NoResume = true }},
		{"resumable", func(*GateReservation) {}},
		{"stopped", func(r *GateReservation) { r.Left, r.Stopped, r.Expires = time.Time{}, true, left }},
		{"stopped, its state removed", func(r *GateReservation) {
			r.Left, r.Stopped, r.Expires, r.StateRemoved, r.NoResume = time.Time{}, true, left, true, true
		}},
	} {
		for _, unconfirmed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, unconfirmed %v", c.name, unconfirmed), func(t *testing.T) {
				r := GateReservation{UploadID: "up", ID: "r1", Project: "p", Location: "s3://b/p", Left: left,
					Expires: left.Add(LeftReservationTTL), Keep: left.Add(LeftReservationTTL), Unconfirmed: unconfirmed}
				c.mod(&r)
				want := unconfirmed && !r.Stopped
				for name, text := range map[string]string{"a refusal": leftReservationText(r),
					"status's ways on": DeleteWaysText(r, true), "a run's own ways on": DeleteWaysText(r, false)} {
					assert.Equal(t, want, strings.Contains(text, unconfirmedMark), "%s: %s", name, text)
				}
			})
		}
	}
}

// eachStore3018 runs fn on a local store, and on an S3 store on the
// in-process Substrate emulator, each with project p's budget of $10 in a
// lifetime window: next is a Manager of its own on the store, as a run's
// is, and held is the reservations the store holds, as read.
func eachStore3018(t *testing.T, fn func(t *testing.T, next func() *Manager, held func() []budgetReservation)) {
	t.Run("local", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		fn(t, func() *Manager { return testManager(t, store, &bytes.Buffer{}) },
			func() []budgetReservation { return storedReservations(t, store) })
	})
	t.Run("S3", func(t *testing.T) {
		isolateBudgetStore(t)
		client := substrateS3At(t, time.Time{})
		open := func() *s3Store { return newS3Store(context.Background(), client, "accrual-test", "team/", nil) }
		set := testManager(t, open(), &bytes.Buffer{})
		require.NoError(t, set.SetProjectBudget("p", 10, 0, 0.8, 0.8))
		_, err := set.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
		require.NoError(t, err)
		fn(t, func() *Manager { return testManager(t, open(), &bytes.Buffer{}) }, func() []budgetReservation {
			r, err := open().reservationStore().loadReservations(context.Background())
			require.NoError(t, err)
			return r.doc.Reservations
		})
	})
}

// leftAt3018 is a reservation of upload id at location that a run of m left
// with data stored.
func leftAt3018(t *testing.T, m *Manager, id, location string) *BudgetHold {
	t.Helper()
	holds, err := m.ReserveUploads("p", HoldRequest{UploadID: id, Location: location, Loads: [][]NewUpload{smallLoad}})
	require.NoError(t, err)
	h := holds[0]
	storing(t, h, id)
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
	return h
}

// assertApart3018 asserts that rs holds mine, the reservation of a run of
// the upload that records no location of its own, and one of left, the
// left ones by id and location, which mine didn't take in: each holds
// data, and names its own location, mine that of the one it took in.
func assertApart3018(t *testing.T, rs []budgetReservation, mine string, left map[string]string) {
	t.Helper()
	locations := map[string]string{}
	for _, r := range rs {
		locations[r.ID] = r.Location
		assert.False(t, r.storedFrom().IsZero(), "%s holds data", r.ID)
	}
	require.Len(t, rs, 2, "mine, and the one at the other location: %v", locations)
	require.Contains(t, locations, mine)
	kept := ""
	for id := range left {
		if _, ok := locations[id]; ok {
			kept = id
		}
	}
	require.NotEmpty(t, kept, "one left one is kept: %v", locations)
	assert.Equal(t, left[kept], locations[kept], "the kept one names its own location")
	assert.NotEqual(t, left[kept], locations[mine], "mine names where what it took in is: %v", locations)
	assert.Contains(t, []string{"s3://b/p", "s3://b/q"}, locations[mine], "mine names where what it took in is")
}

func TestReserveUploads_AGateWithNoLocationKeepsLeftReservationsAtTwoLocationsApart(t *testing.T) {
	eachStore3018(t, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
		a := leftAt3018(t, next(), "up-l", "s3://b/p")
		b := leftAt3018(t, next(), "up-l", "s3://b/q")
		left := map[string]string{a.ID(): "s3://b/p", b.ID(): "s3://b/q"}
		require.Len(t, held(), 2, "neither replaced the other")

		holds, err := next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		h := holds[0]
		assertApart3018(t, held(), h.ID(), left)
		require.NoError(t, h.renew())
		assertApart3018(t, held(), h.ID(), left)
	})
}

func TestRenew_AHoldWithNoLocationKeepsLeftReservationsAtTwoLocationsApart(t *testing.T) {
	eachStore3018(t, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
		holds, err := next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		h := holds[0]
		a := leftAt3018(t, next(), "up-l", "s3://b/p")
		b := leftAt3018(t, next(), "up-l", "s3://b/q")
		require.Len(t, held(), 3, "a held one of another run is no gate's to replace")

		require.NoError(t, h.renew())
		assertApart3018(t, held(), h.ID(), map[string]string{a.ID(): "s3://b/p", b.ID(): "s3://b/q"})
		require.NoError(t, h.renew())
		assertApart3018(t, held(), h.ID(), map[string]string{a.ID(): "s3://b/p", b.ID(): "s3://b/q"})
	})
}
