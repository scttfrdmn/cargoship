package cost

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2053: a move refused for good doesn't wait, whatever the readiness of
// the data where its upload is now (#1979 review, round 4).

// TestPlanReconcile_AMoveRefusedForGoodDoesntWaitOnUnreadyData: "a" was
// moved to movedTo and to s3://a/x, which sorts first, and whose copy has
// no final manifest, or was stored within --min-age; p's "b", of the same
// upload, is open under s3://o/x, which the run doesn't list. A run that
// lists s3://o/x checks there, so the move is refused for good: every run,
// with --adopt or without, names s3://o/x on the first run, not the wait
// for s3://a/x's data, books nothing, and leaves "a" open. Before, the run
// said the move waits for s3://a/x, and named s3://o/x only once that data
// was ready.
func TestPlanReconcile_AMoveRefusedForGoodDoesntWaitOnUnreadyData(t *testing.T) {
	const first, o = "s3://a/x", "s3://o/x"
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	b := locatedEntry("b", "p", config.StorageClassStandard, gib, gib, 1)
	b.UploadID, b.Location = "up-a", o
	copied := daysBefore(30)
	for name, tc := range map[string]struct {
		manifest bool
		newest   time.Time
	}{
		"no final manifest":     {false, copied},
		"stored within min-age": {true, reconcileAt.Add(-time.Minute)},
	} {
		unready := movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)
		unready.Manifest, unready.Newest = tc.manifest, tc.newest
		listings := append(movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)),
			listingAt(first, map[string]ListedUpload{"up-a": unready}))
		for _, adopt := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, adopt %v", name, adopt), func(t *testing.T) {
				out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: adopt, Listings: listings, MinAge: DefaultReconcileMinAge}, a, b)
				assert.Empty(t, rep.Changes, "nothing is booked")
				assert.Empty(t, entryByID(t, out, "a").Closes, "the source entry stays open")
				require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
				why := rep.Skipped[0].Reason
				assert.Contains(t, why, `its upload has an open entry under "`+o+`", which this run doesn't list`, "named on the first run")
				assert.NotContains(t, why, "waits", "a move refused for good doesn't wait")
				if !adopt {
					assert.Contains(t, why, "its move can't be booked: ")
				}
				for _, u := range rep.Untracked {
					assert.NotContains(t, u.Reason, "waits for", "%s", u.Location)
				}
			})
		}
	}
}
