package cost

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3018 review, round 2: the release once a first dry run at the recorded
// location already says nothing is stored, and a second, 15 minutes after
// the run stopped, says it again, was given for every reservation that
// records its location. It is for one whose run stored nothing S3
// confirmed (Unconfirmed) only, and only once its run left it: a run S3
// confirmed data of stored it, so a dry run that finds nothing didn't look
// where it is; and a run that stopped renewing its reservation without
// leaving it (Stopped) may still be storing, which no dry run can tell.

// releasedAtTheLocation is the release a first dry run that finds nothing
// at the recorded location leads to (deleteRest).
const releasedAtTheLocation = "run the dry run again 15 minutes after its run stopped, and if it says that again, " +
	"`cargoship budget release up` removes the reservation"

func TestDeleteWaysText_ReleasesOnAFirstDryRunThatFindsNothingOnlyForAnUnconfirmedRunThatLeftIt(t *testing.T) {
	left := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		r       GateReservation
		release bool
		want    []string
	}{
		{"unconfirmed, left", GateReservation{UploadID: "up", Location: "s3://b/p", Left: left, Unconfirmed: true}, true,
			[]string{"If the first dry run already says that, its URL is the run's own, from the location the reservation " +
				"records, and S3 confirmed none of its chunks or files as stored"}},
		{"unconfirmed, its state removed", GateReservation{UploadID: "up", Location: "s3://b/p", Left: left, Unconfirmed: true,
			StateRemoved: true, NoResume: true}, true, nil},
		{"confirmed, left", GateReservation{UploadID: "up", Location: "s3://b/p", Left: left}, false,
			[]string{"If the first dry run already says that, don't release: its run stored data, as far as the reservation says"}},
		{"confirmed, its state removed", GateReservation{UploadID: "up", Location: "s3://b/p", Left: left, StateRemoved: true,
			NoResume: true}, false, []string{"don't release: its run stored data, as far as the reservation says"}},
		{"confirmed, refused", GateReservation{UploadID: "up", Location: "s3://b/p", Left: left, Refused: true}, false,
			[]string{"don't release: its run stored data, as far as the reservation says"}},
		{"unconfirmed, stopped", GateReservation{UploadID: "up", Location: "s3://b/p", Stopped: true, Unconfirmed: true,
			Expires: left, Keep: left.Add(7 * 24 * time.Hour)}, false,
			[]string{"If the first dry run already says that, don't release: its run stopped renewing the reservation " +
				"without leaving it, so it may still be storing, which no dry run can tell",
				"until 2027-01-11 10:00 UTC"}},
		{"confirmed, stopped", GateReservation{UploadID: "up", Location: "s3://b/p", Stopped: true, Expires: left,
			Keep: left.Add(7 * 24 * time.Hour)}, false,
			[]string{"don't release: its run stopped renewing the reservation without leaving it"}},
		{"no location", GateReservation{UploadID: "up", Left: left, Unconfirmed: true}, false,
			[]string{"If the first dry run already says nothing is stored, that URL is wrong"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, shared := range []bool{false, true} {
				text := DeleteWaysText(c.r, shared)
				if c.release {
					assert.Contains(t, text, releasedAtTheLocation, "shared %v", shared)
				} else {
					assert.NotContains(t, text, releasedAtTheLocation, "shared %v", shared)
					assert.NotContains(t, text, "15 minutes after", "shared %v", shared)
				}
				assert.NotContains(t, text, "after that run is gone", "shared %v: nothing says when it is", shared)
				for _, w := range c.want {
					assert.Contains(t, text, w, "shared %v", shared)
				}
			}
		})
	}
}

// leftWithData is a reservation of upload id at location that a run of
// one Manager left with data stored.
func leftWithData(t *testing.T, store localStore, id, location string) *BudgetHold {
	t.Helper()
	holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p",
		HoldRequest{UploadID: id, Location: location, Loads: [][]NewUpload{smallLoad}})
	require.NoError(t, err)
	h := holds[0]
	storing(t, h, id)
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
	return h
}

// A gate's reservation replaced a left one of its upload by its id alone,
// and kept its own location, so the reservation named where the new run
// stores it, not where the stopped run's data is. A left one that records
// another location is kept, and counted, with its own location; one that
// records none, or the same, is replaced, its location kept.
func TestReserveUploads_ALeftReservationAtAnotherLocationIsKept(t *testing.T) {
	t.Run("another location", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		first := leftWithData(t, store, "up-l", "s3://b/p")
		holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p",
			HoldRequest{UploadID: "up-l", Location: "s3://b/q", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		h := holds[0]
		require.Contains(t, heldIDs3018(t, store), first.ID(), "it holds for data stored elsewhere")
		assert.Equal(t, "s3://b/p", reservationOf3018(t, store, first.ID()).Location)
		assert.Equal(t, "s3://b/q", reservationOf3018(t, store, h.ID()).Location)
		assert.True(t, reservationOf3018(t, store, h.ID()).Stored.IsZero(), "it takes in none of the other's data")

		require.NoError(t, h.renew())
		assert.Contains(t, heldIDs3018(t, store), first.ID(), "nor does its renewal replace it")
		assert.Equal(t, "s3://b/q", reservationOf3018(t, store, h.ID()).Location)
		require.NoError(t, h.Release())
		assert.Equal(t, []string{first.ID()}, heldIDs3018(t, store))
	})
	t.Run("the same", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		first := leftWithData(t, store, "up-l", "s3://b/p")
		holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p",
			HoldRequest{UploadID: "up-l", Location: "s3://b/p", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		h := holds[0]
		assert.NotContains(t, heldIDs3018(t, store), first.ID(), "the resume replaces it")
		assert.Equal(t, "s3://b/p", reservationOf3018(t, store, h.ID()).Location, "where the data is")
		assert.False(t, reservationOf3018(t, store, h.ID()).Stored.IsZero())
	})
	// #3018 review, round 4: a gate that records no location takes in none
	// that records one, erring high: it can't tell that its run stores the
	// upload there.
	t.Run("none", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		first := leftWithData(t, store, "up-l", "s3://b/p")
		holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p",
			HoldRequest{UploadID: "up-l", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		h := holds[0]
		assert.Contains(t, heldIDs3018(t, store), first.ID(), "kept, and counted")
		assert.Equal(t, "s3://b/p", reservationOf3018(t, store, first.ID()).Location)
		assert.Empty(t, reservationOf3018(t, store, h.ID()).Location, "it names no location")
		assert.True(t, reservationOf3018(t, store, h.ID()).Stored.IsZero(), "it takes in none of the other's data")
	})
}

// inheriting: what another reservation of the upload held, stored at its
// location, is named there.
func TestInheriting_PrefersTheLocationOfTheDataTheOtherHolds(t *testing.T) {
	at := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	stored := budgetReservation{UploadID: "up", Location: "s3://b/p", Stored: at, Left: at}
	assert.Equal(t, "s3://b/p", budgetReservation{UploadID: "up", Location: "s3://b/q"}.inheriting(stored).Location)
	assert.Equal(t, "s3://b/p", budgetReservation{UploadID: "up"}.inheriting(stored).Location)
	none := budgetReservation{UploadID: "up", Location: "s3://b/p", Left: at}
	assert.Equal(t, "s3://b/q", budgetReservation{UploadID: "up", Location: "s3://b/q"}.inheriting(none).Location,
		"the other holds no data")
	assert.Equal(t, "s3://b/p", budgetReservation{UploadID: "up"}.inheriting(none).Location)
}
