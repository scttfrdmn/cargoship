package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestReconcileReport_SaysAnUnlocatedEntryIsntRepriced (#2266): an entry
// with no location (every one adopted from a release before v0.52.0) is
// re-priced only by a run that locates it, so a run with no --location
// says it wasn't re-priced either, and how to have it re-priced. An
// adoption a save couldn't price for its region is re-priced so.
func TestReconcileReport_SaysAnUnlocatedEntryIsntRepriced(t *testing.T) {
	var out strings.Builder
	printReconcile(&out, cost.ReconcileReport{At: time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC), Unlocated: 2}, false)
	assert.Contains(t, out.String(), "\n2 open entries record no location, so they weren't checked, or re-priced; "+
		"give --location s3://bucket/prefix to find them by upload ID\n")
}
