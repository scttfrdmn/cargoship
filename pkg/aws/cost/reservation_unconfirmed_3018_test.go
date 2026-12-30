package cost

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3018: a run stopped during its first chunk, whose chunk write S3 never
// answered, stored nothing it knows of, but its reservation said it stored
// data, and named no location, so its ways on said s3://BUCKET/PREFIX, and
// the release rule took a first dry run that found nothing for a wrong URL.

// reservationOf3018 is the reservation with id in store, as read.
func reservationOf3018(t *testing.T, store localStore, id string) budgetReservation {
	t.Helper()
	for _, r := range storedReservations(t, store) {
		if r.ID == id {
			return r
		}
	}
	require.FailNow(t, "no reservation", id)
	return budgetReservation{}
}

// gateReservationOf3018 is the reservation of uploadID the gate counts in
// store, as a refusal and `budget status` show it.
func gateReservationOf3018(t *testing.T, store localStore, uploadID string) GateReservation {
	t.Helper()
	held, err := testManager(t, store, &bytes.Buffer{}).GateReservations("p", false)
	require.NoError(t, err)
	for _, r := range held {
		if r.UploadID == uploadID {
			return r
		}
	}
	require.FailNow(t, "no reservation of the upload", uploadID)
	return GateReservation{}
}

func TestReserveUploads_TheReservationRecordsItsLocationFromTheGate(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p",
		HoldRequest{Loads: [][]NewUpload{smallLoad}, Location: "s3://b/p"})
	require.NoError(t, err)
	require.Len(t, holds, 1)
	h := holds[0]
	assert.Equal(t, "s3://b/p", reservationOf3018(t, store, h.ID()).Location, "written by the gate, before the run starts")
	assert.Equal(t, "s3://b/p", h.Location())

	// A run killed after it stored data leaves its reservation as it last
	// wrote it, its location in it.
	storing(t, h, "up-k")
	h.abandon()
	assert.Equal(t, "s3://b/p", reservationOf3018(t, store, h.ID()).Location)
}

func TestBudgetHold_MayHaveStoredLeavesAnUnconfirmedReservation(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p",
		HoldRequest{Loads: [][]NewUpload{smallLoad}, Location: "s3://b/p"})
	require.NoError(t, err)
	h := holds[0]
	require.NoError(t, h.Name("up-u"))
	require.NoError(t, h.MayHaveStored())
	assert.True(t, h.Unconfirmed())
	assert.True(t, reservationOf3018(t, store, h.ID()).Unconfirmed, "the mark is written at once")

	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left, "S3 may hold what its run sent: it is left, erring high")
	r := gateReservationOf3018(t, store, "up-u")
	assert.True(t, r.Unconfirmed)
	assert.Equal(t, "s3://b/p", r.Location)

	refusal := leftReservationText(r)
	assert.Contains(t, refusal, "may have stored data no record counts")
	assert.Contains(t, refusal, "To delete what it may have stored")
	assert.Contains(t, refusal, "`cargoship delete s3://b/p/uploads/up-u --dry-run`")
	assert.NotContains(t, refusal, "s3://BUCKET/PREFIX")
	assert.Contains(t, refusal, "run the dry run again 15 minutes after its run stopped")
}

func TestBudgetHold_AConfirmedStoreClearsUnconfirmed(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	h, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	require.NoError(t, h.Name("up-c"))
	require.NoError(t, h.MayHaveStored())
	require.True(t, reservationOf3018(t, store, h.ID()).Unconfirmed)
	require.NoError(t, h.Stored())
	assert.False(t, h.Unconfirmed())
	assert.False(t, reservationOf3018(t, store, h.ID()).Unconfirmed, "its run stored data")
	require.NoError(t, h.Release())
}

func TestBudgetHold_MayHaveStoredOfAResumeWithStoredDataIsConfirmed(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	stored := smallLoad[0]
	stored.StoredSince = time.Now().Add(-time.Hour) // its earlier runs stored it
	holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p",
		HoldRequest{UploadID: "up-r", Loads: [][]NewUpload{smallLoad, {stored}}})
	require.NoError(t, err)
	h := holds[0]
	require.NoError(t, h.MayHaveStored())
	assert.False(t, h.Unconfirmed(), "what its earlier runs stored is stored")
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
	assert.False(t, gateReservationOf3018(t, store, "up-r").Unconfirmed)
}

// A resume of an upload whose only run may have stored data replaces that
// run's reservation, and takes in that it is unconfirmed, unless the
// resume's own state says its runs stored data.
func TestReserveUploads_AResumeTakesInUnconfirmed(t *testing.T) {
	for _, c := range []struct {
		name        string
		storedFirst bool
		want        bool
	}{
		{"a resume whose state says nothing is stored", false, true},
		{"a resume whose state says data is stored", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := reservedLifetimeBudget(t, 10)
			m := testManager(t, store, &bytes.Buffer{})
			first, err := m.ReserveWindowBudgets("p", "", smallLoad)
			require.NoError(t, err)
			require.NoError(t, first.Name("up-i"))
			require.NoError(t, first.MayHaveStored())
			left, err := first.End()
			require.NoError(t, err)
			require.True(t, left)

			loads := [][]NewUpload{smallLoad}
			if c.storedFirst {
				stored := smallLoad[0]
				stored.StoredSince = time.Now().Add(-time.Hour)
				loads = append(loads, []NewUpload{stored})
			}
			holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p", HoldRequest{UploadID: "up-i", Loads: loads})
			require.NoError(t, err)
			h := holds[0]
			assert.NotContains(t, heldIDs3018(t, store), first.ID(), "the resume replaces the first run's reservation")
			assert.Equal(t, c.want, h.Unconfirmed())
			assert.Equal(t, c.want, reservationOf3018(t, store, h.ID()).Unconfirmed)
			// Stopped before it sent anything: it leaves the reservation
			// it took in, as unconfirmed as it was.
			left, err = h.End()
			require.NoError(t, err)
			require.True(t, left)
			assert.Equal(t, c.want, gateReservationOf3018(t, store, "up-i").Unconfirmed)
		})
	}
}

// heldIDs3018 is the ids of the reservations store holds.
func heldIDs3018(t *testing.T, store localStore) []string {
	t.Helper()
	var ids []string
	for _, r := range storedReservations(t, store) {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestDeleteWaysText_AFirstDryRunThatFindsNothingAtTheRecordedLocation(t *testing.T) {
	stopped := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		r    GateReservation
		want []string
		not  []string
	}{
		// #3018 review, round 2: of a run that stored data, as far as the
		// reservation says, or that stopped renewing it, it doesn't release
		// (TestDeleteWaysText_ReleasesOnAFirstDryRunThatFindsNothingOnlyForAnUnconfirmedRunThatLeftIt).
		{"with its location recorded", GateReservation{UploadID: "up", Location: "s3://b/p", Left: stopped},
			[]string{"If the first dry run already says that, don't release: its run stored data"},
			[]string{"that URL is wrong", "run the dry run again 15 minutes"}},
		{"stopped, its location recorded", GateReservation{UploadID: "up", Location: "s3://b/p", Stopped: true,
			Expires: stopped},
			[]string{"If the first dry run already says that, don't release: its run stopped renewing the reservation"},
			[]string{"that URL is wrong", "run the dry run again 15 minutes", "after that run is gone"}},
		{"with no location", GateReservation{UploadID: "up", Left: stopped},
			[]string{"s3://BUCKET/PREFIX/uploads/up", "If the first dry run already says nothing is stored, that URL is wrong"},
			[]string{"its URL is the run's own"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, shared := range []bool{false, true} {
				text := DeleteWaysText(c.r, shared)
				for _, w := range c.want {
					assert.Contains(t, text, w)
				}
				for _, n := range c.not {
					assert.NotContains(t, text, n)
				}
				assert.NotContains(t, text, "may have stored", "a confirmed run's")
			}
		})
	}
}

func TestStoppedReservationText_AnUnconfirmedOneMayHaveStoredData(t *testing.T) {
	r := GateReservation{UploadID: "up", Location: "s3://b/p", Stopped: true, Unconfirmed: true,
		Expires: time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)}
	text := StoppedReservationText(r)
	assert.Contains(t, text, "made by a run that may have stored data no record counts")
	assert.Contains(t, text, "To delete what it may have stored")
	r.Unconfirmed = false
	assert.Contains(t, StoppedReservationText(r), "made by a run that stored data no record counts")
}
