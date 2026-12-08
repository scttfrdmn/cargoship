package cost

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1979 review, round 5. W7: a move's wait applies only to the data that
// move would adopt, the data its project owns, not to another project's data
// at the same location. And the F6 shape, for data: a run without --adopt
// reports the data a move waits for as the run with --adopt would, with no
// final manifest, or stored within --min-age, never naming an --adopt run
// that adopts nothing.

// untrackedAt is rep's untracked data under key, in class.
func untrackedAt(rep ReconcileReport, key, class string) *ReconcileUntrackedData {
	for i := range rep.Untracked {
		if _, ok := rep.Untracked[i].Data[class]; ok && rep.Untracked[i].Location == key {
			return &rep.Untracked[i]
		}
	}
	return nil
}

// TestPlanReconcile_AnotherProjectsMoveDoesntWaitForThisData (W7): p's "a",
// STANDARD at testLocation, may have been moved to movedTo or to s3://n/x,
// which has no final manifest, so p's move waits. q's "qa", GLACIER at
// s3://c/x, may have been moved to movedTo alone, since q's open "qn" is
// recorded at s3://n/x. movedTo holds a STANDARD copy, p's by its class, and
// a GLACIER one, q's. A run of every project without --adopt reports p's
// STANDARD there as waiting for s3://n/x, and q's GLACIER as untracked,
// naming q's --adopt run, which books q's move, not as waiting: q's move
// doesn't wait.
func TestPlanReconcile_AnotherProjectsMoveDoesntWaitForThisData(t *testing.T) {
	const c, n = "s3://c/x", "s3://n/x"
	copied := daysBefore(30)
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	a.UploadID = "up-a"
	qa := locatedEntry("qa", "q", config.StorageClassGlacier, gib, gib, 1)
	qa.UploadID, qa.Location = "up-a", c
	qn := locatedEntry("qn", "q", config.StorageClassGlacier, gib, gib, 1)
	qn.UploadID, qn.Location = "up-a", n
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	atN := movedUploadAt(both, copied, copied)
	atN.Manifest = false
	listings := []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		listingAt(c, map[string]ListedUpload{}),
		{Location: movedTo, Region: movedRegion, Uploads: map[string]ListedUpload{"up-a": movedUploadAt(both, copied, copied)}},
		listingAt(n, map[string]ListedUpload{"up-a": atN}),
	}

	_, rep := planOf(t, ReconcileRequest{Listings: listings, MinAge: DefaultReconcileMinAge}, a, qa, qn)
	assert.Empty(t, rep.Changes)
	std := untrackedAt(rep, movedTo, "STANDARD")
	require.NotNil(t, std, "p's STANDARD at %s is reported", movedTo)
	assert.Equal(t, ReconcileMoved, std.Code, "p's move waits")
	assert.Contains(t, std.Reason, `waits for its upload's data under "`+n+`"`)
	gl := untrackedAt(rep, movedTo, "GLACIER")
	require.NotNil(t, gl, "q's GLACIER at %s is reported", movedTo)
	assert.Equal(t, ReconcileUntracked, gl.Code, "q's move doesn't wait: %s", gl.Reason)
	assert.NotContains(t, gl.Reason, "waits for")
	assert.Contains(t, gl.Reason, `budget reconcile "q" --adopt`)

	out, rep := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: listings, MinAge: DefaultReconcileMinAge}, a, qa, qn)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep), "q's --adopt run books q's move, as the report said")
	assert.Equal(t, "qa", rep.Changes[0].EntryID)
	assert.Equal(t, config.StorageClassGlacier, rep.Changes[1].Class)
	assert.Empty(t, entryByID(t, out, "a").Closes, "p's move still waits")
}

// TestPlanReconcile_DataAMoveWaitsForIsntOfferedToAdopt (F6, for data): p's
// "a" may have been moved to movedTo and s3://n/x, whose data has no final
// manifest, or was stored within --min-age, so the move waits for it. A run
// of p, or of every project, without --adopt reports that data as p's run
// with --adopt does, no_final_manifest or recent, naming no --adopt run,
// which would adopt none of it. Before, it was untracked, "budget reconcile
// "p" --adopt adopts it, and closes the moved entries".
func TestPlanReconcile_DataAMoveWaitsForIsntOfferedToAdopt(t *testing.T) {
	const n = "s3://n/x"
	copied, later := daysBefore(30), daysBefore(20)
	listings := func(manifest bool, newest time.Time) []ReconcileListing {
		there := movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)
		second := movedUploadAt(dataIn("GLACIER_IR", gib, 1), later, later)
		second.Manifest, second.Newest = manifest, newest
		return append(movedFrom(there), listingAt(n, map[string]ListedUpload{"up-a": second}))
	}
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	a.UploadID = "up-a"
	for name, tc := range map[string]struct {
		listings []ReconcileListing
		code     ReconcileCode
		why      string
	}{
		"no final manifest":     {listings(false, later), ReconcileNoFinalManifest, "it has no final manifest"},
		"stored within min-age": {listings(true, reconcileAt.Add(-time.Minute)), ReconcileRecent, "it was stored within 15m0s of the snapshot"},
	} {
		t.Run(name, func(t *testing.T) {
			_, adopted := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: tc.listings, MinAge: DefaultReconcileMinAge}, a)
			want := untrackedAt(adopted, n, "GLACIER_IR")
			require.NotNil(t, want)
			require.Equal(t, tc.code, want.Code, "the --adopt run's")
			for _, project := range []string{"p", ""} {
				t.Run(fmt.Sprintf("a run of project %q without --adopt", project), func(t *testing.T) {
					_, rep := planOf(t, ReconcileRequest{Project: project, Listings: tc.listings, MinAge: DefaultReconcileMinAge}, a)
					got := untrackedAt(rep, n, "GLACIER_IR")
					require.NotNil(t, got)
					assert.Equal(t, tc.code, got.Code)
					assert.Contains(t, got.Reason, tc.why)
					assert.NotContains(t, got.Reason, "--adopt", "it names no run that adopts it")
				})
			}
		})
	}
}
