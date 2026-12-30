package cost

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecountText_CountsWhatWasStoredAfterTheRecordBeforeItsRelease pins
// the ways on #3044's review, round 5, gives an upload a record doesn't
// wholly count: the reconcile's dry run first, which writes nothing, and
// what to check in it; then its --apply; and the release, when there is
// one, last. With no location it gives none, and never a placeholder of
// one; a project that reads as a flag goes after "--".
func TestRecountText_CountsWhatWasStoredAfterTheRecordBeforeItsRelease(t *testing.T) {
	for _, tc := range []struct {
		name, project, location, release string
		dryRun, apply                    string
	}{
		{"at its location, with its release", "p", "s3://b/p", "cargoship budget release r1",
			"`cargoship budget reconcile p --location s3://b/p --adopt`",
			"`cargoship budget reconcile p --location s3://b/p --adopt --apply`"},
		{"at its location, with no release", "p", "s3://b/p", "",
			"`cargoship budget reconcile p --location s3://b/p --adopt`",
			"`cargoship budget reconcile p --location s3://b/p --adopt --apply`"},
		{"with no location", "p", "", "cargoship budget release up-1",
			"`cargoship budget reconcile p --adopt`", "`cargoship budget reconcile p --adopt --apply`"},
		{"with no project", "", "s3://b/p", "cargoship budget release up-1",
			"`cargoship budget reconcile PROJECT --location s3://b/p --adopt`",
			"`cargoship budget reconcile PROJECT --location s3://b/p --adopt --apply`"},
		{"a project that reads as a flag", "-p", "s3://b/p", "cargoship budget release up-1",
			"`cargoship budget reconcile --location s3://b/p --adopt -- -p`",
			"`cargoship budget reconcile --location s3://b/p --adopt --apply -- -p`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := RecountText(tc.project, tc.location, "up-1", tc.release)
			assert.Contains(t, text, ". Then "+tc.dryRun+" is a dry run of the reconcile", text) // round 6: after the check that no run is still storing it
			assertInOrder(t, text, tc.dryRun, "which writes nothing", "upload up-1, `resized` or `class_opened`",
				"nothing you don't expect", tc.apply)
			assert.NotContains(t, text, "BUCKET", "it gives no placeholder of a location")
			if tc.location == "" {
				assert.NotContains(t, text, "--location", text)
			}
			if tc.release == "" {
				assert.NotContains(t, text, "removes the reservation", text)
				assert.True(t, strings.HasSuffix(text, tc.apply+" counts it"), text)
				return
			}
			assert.True(t, strings.HasSuffix(text, tc.apply+" counts it, and then `"+tc.release+"` removes the reservation"), text)
		})
	}
}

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
// end's way on (RecountText); and that no record, or one of another upload,
// neither settles it nor marks it.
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
		assert.Equal(t, "s3://b/p", h.Location(), "the record's location, which its way on reconciles")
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
