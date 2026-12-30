package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3018 review, round 5. Round 4 keeps a reservation of an upload that
// records no location beside one of it that records one, and the ways on
// of each gave `budget release` by the upload's id, which removes both: the
// release the one's checks allowed removed the other, its data counted
// nowhere. The ways on of one beside another of its upload that a release
// by the upload's id removes too now give its own id. (Round 5's other
// case, a gate that records a location beside a left reservation that
// records none, round 6 settles otherwise: reservation_round6_3018_test.go.)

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
