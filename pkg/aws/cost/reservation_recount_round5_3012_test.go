package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Round 7 dropped RecountText, the reconcile and release this round gave
// such an upload, for StaysCountedText, which gives no way on
// (TestStaysCountedText_SaysItStaysCountedAndWhereToSeeIt).

// TestBudgetHold_ANilHoldBeginsNoRecordAndCountsAll pins that a nil hold,
// a run's with no budget gate, has no record to begin and nothing a record
// leaves uncounted.
func TestBudgetHold_ANilHoldBeginsNoRecordAndCountsAll(t *testing.T) {
	var h *BudgetHold
	assert.NotPanics(t, h.Recording)
	assert.False(t, h.Uncounted())
	assert.True(t, h.Recorded(UploadRecord{}), "nothing to settle")
}

// TestBudgetHold_ARecordAnotherRunMadeOfAnUploadItsRunStoredLeavesItUncounted
// pins, on both stores, that a record another run made of a hold's upload
// doesn't settle the hold once its own run stored data, which may be after
// the record, and marks it uncounted, at the record's location, for its
// end's text (StaysCountedText, round 7); and that no record, or one of
// another upload, doesn't mark it so.
func TestBudgetHold_ARecordAnotherRunMadeOfAnUploadItsRunStoredLeavesItUncounted(t *testing.T) {
	forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
		s.quota(t, 200)
		h, err := s.gate(t, "up-1", 60)
		require.NoError(t, err)
		require.NoError(t, h.Stored())
		assert.False(t, h.CountedByRecord(UploadRecord{}), "no record")
		assert.False(t, h.CountedByRecord(s.record(t, "up-2", 10, "s3://b/p")), "another upload's")
		assert.False(t, h.Uncounted(), "neither is a record of its upload")

		assert.False(t, h.CountedByRecord(s.record(t, "up-1", 10, "s3://b/p")), "its run stored data, maybe after the record")
		assert.True(t, h.Uncounted())
		assert.Equal(t, "s3://b/p", h.Location(), "the record's location, its run having given none")
		left, err := h.End()
		require.NoError(t, err)
		assert.True(t, left)
	})
}

// TestUploadRecord_OfNoUploadOrNoLocationIsNone pins that UploadRecord
// finds no record for an upload with no id, or with no location: one of
// the same id at another location counts none of this upload.
func TestUploadRecord_OfNoUploadOrNoLocationIsNone(t *testing.T) {
	m := new(Manager)
	assert.False(t, m.UploadRecord("p", "", "s3://b/p").Found())
	assert.False(t, m.UploadRecord("p", "up-1", "").Found())
	assert.Equal(t, "not a location", locationKey("not a location"), "kept as given")
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, at, budgetReservation{Expires: at.Add(ReservationTTL)}.lastWritten(), "a held one's last renewal")
}
