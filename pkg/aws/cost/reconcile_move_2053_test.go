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
// no final manifest, or was stored within --min-age; or is ready, but an
// entry of its upload was closed within --min-age (closedRecent). p's "b",
// of the same upload, is open under s3://o/x,
// which the run doesn't list. A run that lists s3://o/x checks there, so the
// move is refused for good: every run, with --adopt or without, names
// s3://o/x on the first run, not the wait for s3://a/x's data, books
// nothing, and leaves "a" open. So does every row of the data where the
// upload is now: no run adopts it until s3://o/x is listed (#2053 review).
// Before, the run said the move waits for s3://a/x, and named s3://o/x only
// once that data was ready; and without --adopt, the ready data said that
// `budget reconcile "p" --adopt` adopts it.
func TestPlanReconcile_AMoveRefusedForGoodDoesntWaitOnUnreadyData(t *testing.T) {
	const first, o = "s3://a/x", "s3://o/x"
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	b := locatedEntry("b", "p", config.StorageClassStandard, gib, gib, 1)
	b.UploadID, b.Location = "up-a", o
	// c, of the same upload, was closed within --min-age (closedRecent).
	c := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	c.UploadID, c.Location = "up-a", ""
	c.Closes = []AccrualClose{{ID: "del", At: reconcileAt.Add(-time.Minute), Whole: true, Reason: CloseDelete}}
	copied := daysBefore(30)
	// firstAt is the listings, with up-a's copy at first, which has a final
	// manifest or not, and was last stored at newest.
	firstAt := func(manifest bool, newest time.Time) []ReconcileListing {
		u := movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)
		u.Manifest, u.Newest = manifest, newest
		return append(movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)), listingAt(first, map[string]ListedUpload{"up-a": u}))
	}
	for name, tc := range map[string]struct {
		listings []ReconcileListing
		entries  []AccrualEntry
	}{
		"no final manifest":              {firstAt(false, copied), []AccrualEntry{a, b}},
		"stored within min-age":          {firstAt(true, reconcileAt.Add(-time.Minute)), []AccrualEntry{a, b}},
		"an entry closed within min-age": {firstAt(true, copied), []AccrualEntry{a, b, c}},
	} {
		for _, adopt := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, adopt %v", name, adopt), func(t *testing.T) {
				out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: adopt, Listings: tc.listings, MinAge: DefaultReconcileMinAge}, tc.entries...)
				assert.Empty(t, rep.Changes, "nothing is booked")
				assert.Empty(t, entryByID(t, out, "a").Closes, "the source entry stays open")
				require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
				why := rep.Skipped[0].Reason
				assert.Contains(t, why, `its upload has an open entry under "`+o+`", which this run doesn't list`, "named on the first run")
				assert.NotContains(t, why, "waits", "a move refused for good doesn't wait")
				if !adopt {
					assert.Contains(t, why, "its move can't be booked: ")
				}
				require.NotEmpty(t, rep.Untracked)
				for _, u := range rep.Untracked {
					assert.Equal(t, ReconcileUntracked, u.Code, "%s", u.Location)
					assert.Contains(t, u.Reason, `its upload has an open entry under "`+o+`", which this run doesn't list`,
						"%s: no run adopts it until %s is listed", u.Location, o)
				}
			})
		}
	}
}

// TestPlanReconcile_ALooseEntryRefusedForGoodDoesntWait (#2053 review): the
// move of "a" from testLocation to movedTo, whose copy has no final
// manifest, can't close up-a's loose entry "b" for a reason no wait clears:
// the upload is stored under a second location listed too, or "b" is
// another project's. Every run, with --adopt or without, reports that on
// the first run. Before, the move waited for movedTo's data, and named the
// loose entry only once that data was ready.
func TestPlanReconcile_ALooseEntryRefusedForGoodDoesntWait(t *testing.T) {
	const n = "s3://n/x"
	listings := func(also ...ReconcileListing) []ReconcileListing {
		out := movedListings()
		u := out[1].Uploads["up-a"]
		u.Manifest = false
		out[1].Uploads["up-a"] = u
		return append(out, also...)
	}
	d := locatedEntry("d", "p", config.StorageClassStandard, gib, gib, 1)
	d.UploadID, d.Location = "up-a", n
	theirs := movedEntries("p")
	theirs[1].Project = "q"
	for name, tc := range map[string]struct {
		listings []ReconcileListing
		entries  []AccrualEntry
		why      string
	}{
		"stored under a second location": {
			listings(listingAt(n, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1))})),
			append(movedEntries("p"), d),
			`entry "b" (project "p", with no location) may stand for part of its upload, which is stored under more than one location listed ("` +
				movedTo + `", "` + n + `"), so it can't be closed in the move`,
		},
		"another project's loose entry": {
			listings(), theirs,
			`entry "b" (project "q", with no location) may stand for part of its upload, and a run of project "p" doesn't change it`,
		},
	} {
		for _, adopt := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, adopt %v", name, adopt), func(t *testing.T) {
				out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: adopt, Listings: tc.listings}, tc.entries...)
				for _, c := range rep.Changes {
					assert.NotEqual(t, ReconcileMovedClosed, c.Code, "nothing is closed in a move")
					assert.NotEqual(t, ReconcileMovedOpened, c.Code)
				}
				assert.Empty(t, entryByID(t, out, "a").Closes, "the source entry stays open")
				var why string
				for _, s := range rep.Skipped {
					if s.EntryID == "a" {
						why = s.Reason
						assert.Equal(t, ReconcileMoved, s.Code)
					}
				}
				assert.Contains(t, why, tc.why, "named on the first run")
				assert.NotContains(t, why, "waits", "a move refused for good doesn't wait")
				for _, u := range rep.Untracked {
					assert.NotContains(t, u.Reason, "waits for", "%s", u.Location)
				}
			})
		}
	}
}
