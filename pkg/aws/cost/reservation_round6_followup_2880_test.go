package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 6 follow-up: a fresh run's failure cleanup removes
// the upload's local resume state, and its left reservation still gave a
// resume as the way on, which fails with no state to load.

func TestBudgetHold_AReservationWhoseResumeStateWasRemovedNamesNoResume(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	ms := clockedManagers(t, store, clock, 2)
	h, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	require.NoError(t, h.Name("up-1"))
	h.ResumeStateRemoved("s3://b/p")
	require.NoError(t, h.Stored(), "the mark is written with the reservation's next write")
	assert.True(t, h.StateRemoved())
	assert.False(t, h.Resumable())
	assert.False(t, h.VersionRefused())
	assert.Equal(t, "s3://b/p", h.Location())
	rs := storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.True(t, rs[0].StateRemoved, "written with the hold's storing mark")
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left, "S3 may hold what it sent")
	rs = storedReservations(t, store)
	require.Len(t, rs, 1)
	gr := gateReservationOf(rs[0])
	assert.True(t, gr.StateRemoved)
	assert.True(t, gr.NoResume, "its upload can't be resumed")
	text := leftReservationText(gr)
	assert.Contains(t, text, "its cleanup removed its resume state, so no resume can finish it. To delete what it stored, first check")
	assert.Contains(t, text, "Then `cargoship delete s3://b/p/uploads/up-1 --dry-run` reads it as the delete would, and deletes "+
		"nothing.")
	assert.Contains(t, text, "For one that didn't complete, delete what it lists (`cargoship delete s3://b/p/uploads/up-1`).")
	assert.Contains(t, text, releasedOnceNothingIsStored)
	assert.NotContains(t, text, "cargoship resume")

	// A resume of it (create upload --resume --upload-id, from what S3 holds
	// of it) replaces it, and ends by what its own run's cleanup does.
	clock.add(time.Hour)
	// #3018 review, round 4: at the location its run recorded, as a
	// resume's gate gives it; one that gives none replaces none that names one.
	holds, err := ms[1].ReserveUploads("p", HoldRequest{UploadID: "up-1", Location: "s3://b/p", Loads: [][]NewUpload{bigLoad}})
	require.NoError(t, err, "the resume replaces it")
	resumed := holds[0]
	assert.False(t, resumed.StateRemoved(), "a resume ran, so the mark isn't inherited")
	assert.True(t, resumed.Resumable())
	assert.Equal(t, "s3://b/p", resumed.Location())
	left, err = resumed.End()
	require.NoError(t, err)
	assert.True(t, left, "what the first run stored is still counted")
	rs = storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.False(t, rs[0].StateRemoved)

	var nilHold *BudgetHold
	nilHold.ResumeStateRemoved("s3://b/p")
	assert.False(t, nilHold.StateRemoved())
	assert.Equal(t, "cargoship delete s3://b/uploads/up-1 --dry-run", CheckUploadCommand("s3://b/", "up-1"))
	assert.Equal(t, "cargoship delete s3://BUCKET/PREFIX/uploads/up-1 --dry-run", CheckUploadCommand("", "up-1"))
}
