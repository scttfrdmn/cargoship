package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 4: a run whose version a check refused left its
// reservation with a resume as the way on, though its local resume state
// was marked refused, or removed, so the resume refused too.

func TestBudgetHold_ARefusedRunsReservationNamesNoResume(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	ms := clockedManagers(t, store, clock, 2)
	h, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	h.Refused("s3://b/p")
	assert.True(t, h.VersionRefused())
	assert.False(t, h.Resumable())
	assert.Equal(t, "s3://b/p", h.Location())
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left, "what it stored no record counts")
	rs := storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.True(t, rs[0].Refused && rs[0].NoResume, "written with its end")
	text := leftReservationText(gateReservationOf(rs[0]))
	assert.Contains(t, text, "a check refused its version, so no resume may complete it. To delete what it stored, first check")
	assert.Contains(t, text, "delete what it lists (`cargoship delete s3://b/p/uploads/up-1`). If the dry run says `⛔ This "+
		"delete would be REFUSED`, don't delete")
	assert.Contains(t, text, releasedOnceNothingIsStored)
	assert.NotContains(t, text, "cargoship resume")

	// A resume of it, refused again before it writes anything, replaces it,
	// and its reservation is left refused too.
	clock.add(time.Hour)
	// #3018 review, round 4: at the location its run recorded, as a
	// resume's gate gives it; one that gives none replaces none that names one.
	holds, err := ms[1].ReserveUploads("p", HoldRequest{UploadID: "up-1", Location: "s3://b/p", Loads: [][]NewUpload{bigLoad}})
	require.NoError(t, err, "the resume replaces it")
	resumed := holds[0]
	assert.True(t, resumed.VersionRefused(), "the resume's hold is the refused run's")
	assert.Equal(t, "s3://b/p", resumed.Location())
	left, err = resumed.End()
	require.NoError(t, err)
	assert.True(t, left)
	rs = storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.True(t, rs[0].Refused, "still refused")

	var nilHold *BudgetHold
	nilHold.Refused("s3://b/p")
	assert.False(t, nilHold.VersionRefused())
}
