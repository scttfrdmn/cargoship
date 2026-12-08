package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlanHand_ACloseReportsOnlyItsOwnEarlyDeletion (#2058 review, round
// 4): a close by hand at the instant of a listing's partial close, which
// deleted half the entry and booked the rest of its minimum for that half,
// reports what it books itself, for the half the listing left, not the
// listing's charge too: where it finishes one under way at the listing's
// close, and where --at is that close's time. So does the same command
// run again, which writes nothing. Before, each reported both charges,
// twice what the ledger books for the close.
func TestPlanHand_ACloseReportsOnlyItsOwnEarlyDeletion(t *testing.T) {
	measured := handTime.AddDate(0, 0, 5)
	for name, tc := range map[string]struct {
		at      bool // the listing's close is at --at, not after it
		closing []AccrualClosing
	}{
		"finishing at the listing's close": {closing: testClosing()},
		"at --at, the listing's close":     {at: true},
	} {
		t.Run(name, func(t *testing.T) {
			end := measured
			if tc.at {
				end = handTime
			}
			x := girEntry()
			x.Closes = []AccrualClose{{ID: "measured", At: end, StoredBytes: 5 * gib, Objects: 5, RemainingBytes: 5 * gib, RemainingObjects: 5,
				Reason: CloseReconcile}}
			l := AccrualLedger{Entries: []AccrualEntry{x}, Closing: tc.closing}
			require.NoError(t, l.Validate())
			want := earlyDeletion(x, 5*gib, 5, end)
			require.Positive(t, want.ListCost, "the close is inside the minimum, or the case tests nothing")
			require.Equal(t, want, x.earlyDeletionAt(end), "the listing's close booked the same for its half, or the case tests nothing")

			out, rep, changed, err := planHand(l, handReq(HandClose), handRan, handAll)
			require.NoError(t, err)
			require.True(t, changed)
			got, closed := closedOf(t, out, "x")
			require.True(t, closed)
			require.Equal(t, end, got)
			assertAmount(t, want.ListCost, want.NetCost, rep.EarlyDeletion, "the close's own, for the half the listing left")

			_, rep, changed, err = planHand(out, handReq(HandClose), handRan, handAll)
			require.NoError(t, err, "again")
			assert.False(t, changed, "writes nothing again")
			assertAmount(t, want.ListCost, want.NetCost, rep.EarlyDeletion, "again, the close's own")
		})
	}
}
