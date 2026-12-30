package cost

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3018 review, round 5. Round 4 keeps a reservation of an upload that
// records no location beside one of it that records one, and the ways on
// of each gave `budget release` by the upload's id, which removes both: the
// release the one's checks allowed removed the other, its data counted
// nowhere. And a gate that records a location still replaced a left
// reservation of its upload that records none, and took on its
// Unconfirmed, so its line said S3 confirmed none of the chunks at its
// location of data stored who knows where. A gate, or a renewal, now
// replaces, takes in and inherits from no reservation of its upload whose
// location isn't its own, either way; and the ways on of one beside
// another of its upload that a release by the upload's id removes too give
// its own id.

// unconfirmedLeftAt3018 is a reservation of upload id at location ("" for
// none) that a run of m left having sent writes S3 never confirmed
// (MayHaveStored).
func unconfirmedLeftAt3018(t *testing.T, m *Manager, id, location string) *BudgetHold {
	t.Helper()
	holds, err := m.ReserveUploads("p", HoldRequest{UploadID: id, Location: location, Loads: [][]NewUpload{smallLoad}})
	require.NoError(t, err)
	h := holds[0]
	require.NoError(t, h.Name(id))
	require.NoError(t, h.MayHaveStored())
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
	return h
}

// TestWaysOn_OfOneOfAnUploadsReservationsAtTwoLocationsReleaseItByItsOwnID
// is the review's first case: A, left at s3://b/p, unconfirmed, and B,
// left with no location, of upload up-l. The ways on of each, in a
// refusal, `budget status` and a run's own warning, release it by its own
// id, and A's release leaves B.
func TestWaysOn_OfOneOfAnUploadsReservationsAtTwoLocationsReleaseItByItsOwnID(t *testing.T) {
	eachStore3018(t, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
		a := unconfirmedLeftAt3018(t, next(), "up-l", "s3://b/p")
		b := leftAt3018(t, next(), "up-l", "")
		m := next()
		rs, err := m.GateReservations("p", true)
		require.NoError(t, err)
		require.Len(t, rs, 2, "%v", rs)
		byUpload := "`" + ReleaseCommand("up-l") + "`"
		for _, r := range rs {
			own := "`" + ReleaseCommand(r.ID) + "`"
			for name, text := range map[string]string{"a refusal": leftReservationText(r),
				"status's ways on": DeleteWaysText(r, true), "a run's own ways on": DeleteWaysText(r, false)} {
				assert.Contains(t, text, own, "%s of %s: %s", name, r.Location, text)
				assert.NotContains(t, text, byUpload, "%s of %s: %s", name, r.Location, text)
			}
		}
		gone, _, err := m.ReleaseReservations(a.ID())
		require.NoError(t, err)
		require.Len(t, gone, 1)
		rest := held()
		require.Len(t, rest, 1)
		assert.Equal(t, b.ID(), rest[0].ID, "B stays")
	})
}

// TestReserveUploads_AGateWithALocationTakesInNoLeftReservationThatNamesNone
// is the review's second case: X, of upload up-l, left with no location,
// unconfirmed. A gate of the upload at s3://b/p keeps X, inherits neither
// its data nor its Unconfirmed, nor does its renewal; its run, which then
// stores nothing, releases it, and no line of what the store holds says S3
// confirmed none of the chunks of X's data.
func TestReserveUploads_AGateWithALocationTakesInNoLeftReservationThatNamesNone(t *testing.T) {
	eachStore3018(t, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
		x := unconfirmedLeftAt3018(t, next(), "up-l", "")
		holds, err := next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Location: "s3://b/p", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		h := holds[0]
		assertKeptX := func() {
			t.Helper()
			locations := map[string]string{}
			for _, r := range held() {
				locations[r.ID] = r.Location
			}
			require.Contains(t, locations, x.ID(), "X is kept: %v", locations)
			assert.Empty(t, locations[x.ID()], "with no location")
		}
		assertKeptX()
		assert.False(t, h.Unconfirmed(), "it takes on none of X's")
		assert.True(t, h.StoredBefore().IsZero(), "nor X's data")
		require.NoError(t, h.renew())
		assertKeptX()
		assert.False(t, h.Unconfirmed())

		left, err := h.End()
		require.NoError(t, err)
		assert.False(t, left, "its run stored nothing")
		assertKeptX()
		rs, err := next().GateReservations("p", true)
		require.NoError(t, err)
		for _, r := range rs {
			text := leftReservationText(r)
			assert.False(t, strings.Contains(text, unconfirmedMark), "%s: %s", r.Location, text)
		}
	})
}

// TestWaysOn_OfALeftReservationWithNoLocationSayAResumeDoesntReplaceIt
// pins that the ways on of a reservation that records no location, as
// every one v0.56.0 left, don't say a resume replaces it: a resume's
// records where the upload is stored, so the two stay apart, and both are
// counted until the one with no location is released or lapses. One that
// records its location still says the resume replaces it.
func TestWaysOn_OfALeftReservationWithNoLocationSayAResumeDoesntReplaceIt(t *testing.T) {
	const apart = "doesn't replace the reservation, which records no location"
	eachStore3018(t, func(t *testing.T, next func() *Manager, held func() []budgetReservation) {
		x := unconfirmedLeftAt3018(t, next(), "up-l", "")
		holds, err := next().ReserveUploads("p", HoldRequest{UploadID: "up-l", Location: "s3://b/p", Loads: [][]NewUpload{smallLoad}})
		require.NoError(t, err)
		ids := []string{}
		for _, r := range held() {
			ids = append(ids, r.ID)
		}
		require.Contains(t, ids, x.ID(), "the resume's gate keeps it")
		rs, err := next().GateReservations("p", true)
		require.NoError(t, err)
		var found bool
		for _, r := range rs {
			if r.ID != x.ID() {
				continue
			}
			found = true
			text := leftReservationText(r)
			assert.NotContains(t, text, "replaces the reservation", text)
			assert.Contains(t, text, apart, text)
			assertInOrder(t, text, "`cargoship resume up-l` there", apart, "`cargoship budget release up-l` removes it")
		}
		require.True(t, found, "status shows it")
		_, err = holds[0].End()
		require.NoError(t, err)
	})

	for name, text := range map[string]func(GateReservation) string{
		"left":    leftReservationText,
		"stopped": StoppedReservationText,
		"a cycle's": func(r GateReservation) string {
			r.Series = true
			return CycleWaysText(r, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := adviceBase()
			if name == "stopped" {
				r.Left, r.Stopped, r.Keep = time.Time{}, true, r.Expires
			}
			assert.Contains(t, text(r), "records it and replaces the reservation", "one at its location")
			r.Location = ""
			got := text(r)
			assert.NotContains(t, got, "replaces the reservation", got)
			assert.Contains(t, got, apart, got)
			assert.Contains(t, got, "`cargoship budget release up-1` removes it", got)
		})
	}
}
