package cost

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3018 review, round 6. Round 5 kept a gate that records a location apart
// from a left reservation of its upload that records none, as every one
// v0.56.0 left does: a v0.57.0 resume of such an upload counted that
// reservation's stored data and its own stored part, the same data, so near
// its cap it was refused, and its ways on said to resume it. A gate, or a
// renewal, that records a location replaces and takes in such a
// reservation again, as v0.56.0's did, and takes on nothing of it that
// depends on where its data is: what it holds counts as confirmed stored,
// erring high, so no dry run at the gate's location releases it, or says
// S3 confirmed none of it. One that records none still takes in none that
// records one (round 4).

// eachVolumeStore3018 is eachStore3018 with project p's volume quota of
// quotaGB GiB, and no cost budget, with recordedGB GiB of p's recorded.
func eachVolumeStore3018(t *testing.T, quotaGB float64, recordedGB int64,
	fn func(t *testing.T, next func() *Manager, held func() []budgetReservation)) {
	set := func(t *testing.T, m *Manager) {
		t.Helper()
		require.NoError(t, m.SetProjectBudget("p", 0, quotaGB, 0.8, 0.8))
		recordVolume(t, m, "p", recordedGB)
	}
	t.Run("local", func(t *testing.T) {
		store, _ := localTestStore(t)
		set(t, testManager(t, store, &bytes.Buffer{}))
		fn(t, func() *Manager { return testManager(t, store, &bytes.Buffer{}) },
			func() []budgetReservation { return storedReservations(t, store) })
	})
	t.Run("S3", func(t *testing.T) {
		isolateBudgetStore(t)
		client := substrateS3At(t, time.Time{})
		open := func() *s3Store { return newS3Store(context.Background(), client, "accrual-test", "team/", nil) }
		set(t, testManager(t, open(), &bytes.Buffer{}))
		fn(t, func() *Manager { return testManager(t, open(), &bytes.Buffer{}) }, func() []budgetReservation {
			r, err := open().reservationStore().loadReservations(context.Background())
			require.NoError(t, err)
			return r.doc.Reservations
		})
	})
}

// TestReserveUploads_AResumeAtItsLocationReplacesAV056ReservationThatRecordsNone
// is the review's case A: p at 80 GiB of its 100 GiB quota, and upload
// up-l's v0.56.0 run left its reservation, which records no location,
// holding the 15 GiB it stored. Its resume, at s3://b/p, gates those 15 as
// its stored part, and 3 GiB to come: 98 in all, under the quota. It
// passes, replaces the left reservation, holding its data as stored, S3
// confirmed, and its record settles it. Round 5 counted the 15 twice, 113,
// and refused it.
func TestReserveUploads_AResumeAtItsLocationReplacesAV056ReservationThatRecordsNone(t *testing.T) {
	eachVolumeStore3018(t, 100, 80, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
		holds, err := next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Loads: [][]NewUpload{volumeLoad(15)}})
		require.NoError(t, err, "95 of 100")
		old := holds[0]
		storing(t, old, "up-l")
		left, err := old.End()
		require.NoError(t, err)
		require.True(t, left, "v0.56.0's run left it, with no location")

		stored := volumeLoad(15)
		stored[0].StoredSince = time.Now().Add(-time.Hour)
		holds, err = next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Location: "s3://b/p",
			Loads: [][]NewUpload{append(stored, volumeLoad(3)...)}})
		require.NoError(t, err, "80 recorded, the 15 stored and 3 to come: 98 of 100")
		h := holds[0]
		for _, r := range held() {
			assert.NotEqual(t, old.ID(), r.ID, "the resume's gate replaced the run's reservation")
		}
		assert.False(t, h.StoredBefore().IsZero(), "it holds the data the run stored")
		assert.False(t, h.Unconfirmed())
		assert.Equal(t, "s3://b/p", h.Location())

		h.Recorded()
		left, err = h.End()
		require.NoError(t, err)
		assert.False(t, left, "its record counts the whole upload")
		assert.Empty(t, held(), "nothing of up-l is counted but its record")
	})
}

// TestReserveUploads_AGateWithALocationTakesInOneThatRecordsNoneAsConfirmed
// is round 5's second case, as round 6 settles it: X, of upload up-l, left
// with no location, its run having sent writes S3 never confirmed. A gate
// of the upload at s3://b/p replaces X, and holds X's data as stored, S3
// confirmed, not as X's Unconfirmed: that data is wherever X's run stored
// it, which a dry run at s3://b/p doesn't tell. So its run, which then
// stores nothing, leaves its reservation, and no line of what the store
// holds says S3 confirmed none of its chunks, nor gives the release after
// a first dry run that finds nothing.
func TestReserveUploads_AGateWithALocationTakesInOneThatRecordsNoneAsConfirmed(t *testing.T) {
	eachStore3018(t, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
		x := unconfirmedLeftAt3018(t, next(), "up-l", "")
		holds, err := next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Location: "s3://b/p", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		h := holds[0]
		assertReplacedX := func() {
			t.Helper()
			for _, r := range held() {
				require.NotEqual(t, x.ID(), r.ID, "the gate replaced X")
			}
		}
		assertReplacedX()
		assert.False(t, h.res.Stored.IsZero(), "it holds X's data")
		assert.False(t, h.Unconfirmed(), "as stored, not as X's Unconfirmed")
		require.NoError(t, h.MayHaveStored())
		assert.False(t, h.Unconfirmed(), "its run's unanswered writes don't make X's data unconfirmed")
		require.NoError(t, h.renew())
		assertReplacedX()
		assert.False(t, h.Unconfirmed())

		left, err := h.End()
		require.NoError(t, err)
		assert.True(t, left, "it holds X's data")
		rs, err := next().GateReservations("p", true)
		require.NoError(t, err)
		require.Len(t, rs, 1)
		assert.Equal(t, "s3://b/p", rs[0].Location)
		assert.False(t, rs[0].Unconfirmed)
		text := leftReservationText(rs[0])
		assert.NotContains(t, text, unconfirmedMark, text)
		assert.NotContains(t, text, "so the run left nothing stored there", "no first dry run releases it: %s", text)
		assert.Contains(t, text, "If the first dry run already says that, don't release", text)
	})
}

// TestWaysOn_SayAResumeReplacesALeftReservationWithOrWithoutALocation pins
// the review's case C: a left reservation's line in a refusal and `budget
// status`, a stopped one's, and a failed cycle's, say alike that resuming
// the upload records it and replaces the reservation, whether it records a
// location or none, as a resume's gate replaces both.
func TestWaysOn_SayAResumeReplacesALeftReservationWithOrWithoutALocation(t *testing.T) {
	for name, text := range map[string]func(GateReservation) string{
		"left":    leftReservationText,
		"stopped": StoppedReservationText,
		"a cycle's": func(r GateReservation) string {
			r.Series = true
			return CycleWaysText(r, true)
		},
	} {
		for _, location := range []string{"s3://b/p", ""} {
			t.Run(name+" at "+location, func(t *testing.T) {
				r := adviceBase()
				r.Location = location
				if name == "stopped" {
					r.Left, r.Stopped, r.Keep = time.Time{}, true, r.Expires
				}
				got := text(r)
				assert.Contains(t, got, "records it and replaces the reservation", got)
				assert.NotContains(t, got, "doesn't replace", got)
			})
		}
	}
}
