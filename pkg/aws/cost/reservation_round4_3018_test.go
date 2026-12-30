package cost

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3018 review, round 4. A gate, or a renewal, of a reservation that
// records no location took in the first left reservation of its upload
// that named one, took on its location, and kept the others apart; a
// settled hold, which takes in nothing, learnt the location for one pass
// only, so its next renewal deleted the reservation it had kept. And the
// one that took on a location then called it the run's own URL. A gate or
// renewal that records no location now takes in, inherits from and
// deletes no left reservation that names one: each stays counted, with its
// own location, until its own record, resume or release settles it, erring
// high. And only a reservation that records its location says S3
// confirmed none of its chunks or files as stored, as `budget release`'s
// help names it by.

// assertKept3018 asserts that rs holds mine, which records no location,
// and each of left, the left ones by id and location, each with its own
// location, all holding data.
func assertKept3018(t *testing.T, rs []budgetReservation, mine string, left map[string]string) {
	t.Helper()
	locations := map[string]string{}
	for _, r := range rs {
		locations[r.ID] = r.Location
	}
	require.Contains(t, locations, mine)
	assert.Empty(t, locations[mine], "mine names no location: %v", locations)
	for id, at := range left {
		require.Contains(t, locations, id, "a left one at %s is kept: %v", at, locations)
		assert.Equal(t, at, locations[id], "it names its own location")
	}
	assert.Len(t, rs, len(left)+1, "%v", locations)
}

func TestReserveUploads_AGateWithNoLocationTakesInNoLeftReservationThatNamesOne(t *testing.T) {
	eachStore3018(t, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
		a := leftAt3018(t, next(), "up-l", "s3://b/p")
		b := leftAt3018(t, next(), "up-l", "s3://b/q")
		left := map[string]string{a.ID(): "s3://b/p", b.ID(): "s3://b/q"}

		holds, err := next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		h := holds[0]
		assertKept3018(t, held(), h.ID(), left)
		assert.Empty(t, h.Location(), "it is no run's own URL")
		require.NoError(t, h.renew())
		assertKept3018(t, held(), h.ID(), left)
	})
}

func TestRenew_AHoldWithNoLocationTakesInNoLeftReservationThatNamesOne(t *testing.T) {
	for _, settled := range []bool{false, true} {
		name := "held"
		if settled {
			name = "settled by its record"
		}
		t.Run(name, func(t *testing.T) {
			eachStore3018(t, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
				holds, err := next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Loads: [][]NewUpload{smallLoad}})
				require.NoError(t, err)
				h := holds[0]
				a := leftAt3018(t, next(), "up-l", "s3://b/p")
				b := leftAt3018(t, next(), "up-l", "s3://b/q")
				left := map[string]string{a.ID(): "s3://b/p", b.ID(): "s3://b/q"}
				if settled {
					h.Recorded() // a record of no location it names
				}
				for range 2 {
					require.NoError(t, h.renew())
					assertKept3018(t, held(), h.ID(), left)
				}
				assert.Empty(t, h.Location())
			})
		})
	}
}

// TestLeftReservationText_AnUnconfirmedOneWithNoLocationDoesntSayS3ConfirmedNone:
// a reservation S3 confirmed none of the writes of that records no
// location, as a gate before v0.57.0 made, isn't the one `budget release`'s
// help names, and its release still refuses a first dry run that finds
// nothing, as for any whose location is to be filled in.
func TestLeftReservationText_AnUnconfirmedOneWithNoLocationDoesntSayS3ConfirmedNone(t *testing.T) {
	left := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	for _, location := range []string{"", "s3://b/p"} {
		t.Run("at "+location, func(t *testing.T) {
			r := GateReservation{UploadID: "up", ID: "r1", Project: "p", Location: location, Left: left,
				Expires: left.Add(LeftReservationTTL), Keep: left.Add(LeftReservationTTL), Unconfirmed: true}
			for name, text := range map[string]string{"a refusal": leftReservationText(r),
				"status's ways on": DeleteWaysText(r, true), "a run's own ways on": DeleteWaysText(r, false)} {
				assert.Equal(t, location != "", strings.Contains(text, unconfirmedMark), "%s: %s", name, text)
				if location == "" {
					assert.Contains(t, text, "that URL is wrong, or the upload is stored elsewhere: don't release", name)
				}
			}
		})
	}
}
