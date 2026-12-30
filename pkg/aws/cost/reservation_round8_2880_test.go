package cost

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 8: a hold whose run sent a write S3 never answered as
// stored isn't released by what a listing found (Cleared, RecordedListed):
// S3 may store the write after the listing. A record of the whole upload
// releases it, as it counts the object that write is of.
func TestBudgetHold_AListingDoesntReleaseAHoldWhoseRunSentAWriteUnanswered(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	m := testManager(t, store, &bytes.Buffer{})
	for name, tc := range map[string]struct {
		settle     func(*BudgetHold)
		unanswered bool
		left       bool
	}{
		"cleared":                                   {settle: (*BudgetHold).Cleared},
		"cleared, a write unanswered":               {settle: (*BudgetHold).Cleared, unanswered: true, left: true},
		"what a listing found recorded":             {settle: func(h *BudgetHold) { h.RecordedListed(UploadRecord{}) }},
		"what a listing found recorded, unanswered": {settle: func(h *BudgetHold) { h.RecordedListed(UploadRecord{}) }, unanswered: true, left: true},
		"the upload recorded, a write unanswered":   {settle: func(h *BudgetHold) { h.Recorded(UploadRecord{}) }, unanswered: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := m.ReserveWindowBudgets("p", "", smallLoad)
			require.NoError(t, err)
			storing(t, h, "up-1")
			if tc.unanswered {
				h.SentUnanswered()
			}
			assert.Equal(t, tc.unanswered, h.Unanswered())
			tc.settle(h)
			left, err := h.End()
			require.NoError(t, err)
			assert.Equal(t, tc.left, left)
			if !tc.left {
				assert.Empty(t, reservationsIn(t, store))
				return
			}
			require.Len(t, storedReservations(t, store), 1)
			for _, r := range storedReservations(t, store) {
				_, _, err := testManager(t, store, &bytes.Buffer{}).ReleaseReservations(r.ID)
				require.NoError(t, err)
			}
		})
	}
	var none *BudgetHold
	none.SentUnanswered()
	assert.False(t, none.Unanswered())
}
