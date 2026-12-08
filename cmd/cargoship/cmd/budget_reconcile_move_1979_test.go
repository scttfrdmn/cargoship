package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestReconcileReport_SaysWhatAMoveDid (#1979): a move's close and the
// entry it opens are described, and counted among the closes and the
// entries opened, as gone and adopted are. Unnamed, a moved_closed change
// printed as its early deletion alone, and the tally left both out.
func TestReconcileReport_SaysWhatAMoveDid(t *testing.T) {
	seen := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	closed := cost.ReconcileChange{Code: cost.ReconcileMovedClosed, FromBytes: 1 << 30, FromObjects: 1, Detail: "moved there", SeenAt: seen,
		Class: config.StorageClassGlacierIR}
	opened := cost.ReconcileChange{Code: cost.ReconcileMovedOpened, ToBytes: 1 << 30, ToObjects: 1, Detail: "moved here",
		Class: config.StorageClassGlacierIR, Rate: &cost.AccrualRate{List: 0.004, Net: 0.004, Source: "table"}}
	assert.Equal(t, formatBytes(1<<30)+" in 1 objects closed at the snapshot (moved there). It left at some time between 2027-01-10T00:00:00Z and the snapshot, "+
		"so its storage is counted to the snapshot, which errs high", describeChange(closed))
	assert.Contains(t, describeChange(opened), formatBytes(1<<30)+" in 1 objects opened from the snapshot (moved here), at $0.004 list / $0.004 net per GB-month")
	assert.Equal(t, "closes 1, corrections 0, entries opened 1, locations given 0, re-pricings 0",
		tally(cost.ReconcileReport{Changes: []cost.ReconcileChange{closed, opened}}))
}
