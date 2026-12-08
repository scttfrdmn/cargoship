package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestReconcileReport_SaysWhatAMoveDid (#1979): a move's close and the
// entry it opens are described, and counted among the closes and the
// entries opened, as gone and adopted are. Unnamed, a moved_closed change
// printed as its early deletion alone, and the tally left both out. Each
// is dated when the move took place, not at the snapshot (#1979 review,
// round 2), so neither says it errs high.
func TestReconcileReport_SaysWhatAMoveDid(t *testing.T) {
	seen := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	began, ended := time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 30, 0, 0, 0, 0, time.UTC)
	closed := cost.ReconcileChange{Code: cost.ReconcileMovedClosed, FromBytes: 1 << 30, FromObjects: 1, Detail: "moved there", SeenAt: seen, At: ended,
		Class: config.StorageClassGlacierIR}
	opened := cost.ReconcileChange{Code: cost.ReconcileMovedOpened, ToBytes: 1 << 30, ToObjects: 1, Detail: "moved here", At: began,
		Class: config.StorageClassGlacierIR, Rate: &cost.AccrualRate{List: 0.004, Net: 0.004, Source: "table"}}
	assert.Equal(t, formatBytes(1<<30)+" in 1 objects closed at 2027-01-30T00:00:00Z (moved there)", describeChange(closed))
	assert.Equal(t, formatBytes(1<<30)+" in 1 objects opened from 2027-01-20T00:00:00Z (moved here), at $0.004 list / $0.004 net per GB-month (table)",
		describeChange(opened))
	assert.Equal(t, "closes 1, corrections 0, entries opened 1, locations given 0, re-pricings 0",
		tally(cost.ReconcileReport{Changes: []cost.ReconcileChange{closed, opened}}))

	at := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		changes []cost.ReconcileChange
		header  string
	}{
		"a move":  {[]cost.ReconcileChange{closed, opened}, ": every close, re-pricing and entry is dated at this snapshot, but a move's, dated when the move was made\n"},
		"no move": {[]cost.ReconcileChange{}, ": every close, re-pricing and entry is dated at this snapshot\n"},
	} {
		var out strings.Builder
		printReconcile(&out, cost.ReconcileReport{At: at, Changes: tc.changes}, false)
		first, _, _ := strings.Cut(out.String(), "\n")
		assert.Equal(t, "Reconcile of the accrual ledger at 2027-03-01T12:00:00Z (UTC)"+tc.header, first+"\n", name)
	}
}
