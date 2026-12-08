package cost

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1979 review, round 6: the F6 shape, for another project's data. A run of
// one project with --adopt reports data another project's run would adopt,
// but that has no final manifest, or was stored within --min-age, as that
// run reports it, naming no run that adopts nothing.

// TestPlanReconcile_AnotherProjectsUnreadyDataIsReportedSo: q's open "q3",
// a GiB of GLACIER of "up-a", is recorded at s3://n/x, which lists it there,
// and movedTo holds another copy, in STANDARD, which has no final manifest,
// or was stored within --min-age. q's run with --adopt reports it so, and
// adopts nothing; p's run with --adopt, and every run without, reports it
// as q's does, naming no --adopt run. Before, p's run reported it untracked,
// "budget reconcile "q" --adopt opens it there".
func TestPlanReconcile_AnotherProjectsUnreadyDataIsReportedSo(t *testing.T) {
	const n = "s3://n/x"
	stored := daysBefore(30)
	q3 := locatedEntry("q3", "q", config.StorageClassGlacier, gib, gib, 1)
	q3.UploadID, q3.Location = "up-a", n
	for name, tc := range map[string]struct {
		manifest bool
		newest   time.Time
		code     ReconcileCode
		why      string
	}{
		"no final manifest":     {false, stored, ReconcileNoFinalManifest, "it has no final manifest"},
		"stored within min-age": {true, reconcileAt.Add(-time.Minute), ReconcileRecent, "it was stored within 15m0s of the snapshot"},
	} {
		t.Run(name, func(t *testing.T) {
			copy := movedUploadAt(dataIn("STANDARD", gib, 1), stored, stored)
			copy.Manifest, copy.Newest = tc.manifest, tc.newest
			listings := []ReconcileListing{
				listingAt(n, map[string]ListedUpload{"up-a": movedUploadAt(dataIn("GLACIER", gib, 1), stored, stored)}),
				{Location: movedTo, Region: movedRegion, Uploads: map[string]ListedUpload{"up-a": copy}},
			}
			_, owner := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: listings, MinAge: DefaultReconcileMinAge}, q3)
			assert.Empty(t, owner.Changes, "q's run adopts nothing")
			want := untrackedAt(owner, movedTo, "STANDARD")
			require.NotNil(t, want)
			require.Equal(t, tc.code, want.Code, "q's run")
			for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "p"}, {}} {
				t.Run(fmt.Sprintf("project %q, adopt %v", run.Project, run.Adopt), func(t *testing.T) {
					run.Listings, run.MinAge = listings, DefaultReconcileMinAge
					_, rep := planOf(t, run, q3)
					assert.Empty(t, rep.Changes)
					got := untrackedAt(rep, movedTo, "STANDARD")
					require.NotNil(t, got)
					assert.Equal(t, tc.code, got.Code)
					assert.Contains(t, got.Reason, tc.why)
					assert.NotContains(t, got.Reason, "--adopt", "it names no run that adopts it")
				})
			}
		})
	}
}
