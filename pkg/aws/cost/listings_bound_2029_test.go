package cost

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2029: a move made by S3 Replication, which its listing can't date, is
// bounded by an earlier listing a reconcile with --apply recorded of where
// the upload is now, that found none of it there.

// listingOfMovedTo is a record of movedTo, listed at at, finding uploads
// (sorted), each first listed then, with no listing before: the first of
// movedTo recorded.
func listingOfMovedTo(at time.Time, uploads ...string) map[string]ListingRecord {
	r := ListingRecord{Location: movedTo, At: at}
	for _, u := range uploads {
		r.Uploads = append(r.Uploads, ListingUpload{Upload: u, FirstListedAt: at})
	}
	return map[string]ListingRecord{movedTo: r}
}

// TestPlanReconcile_AListingBoundsAReplicatedMove: "a", recorded 40 days
// before the snapshot, was replicated to movedTo, whose copy keeps the
// LastModified of its object, written a minute before the record, and
// deleted here. A listing of movedTo at t0 that found none of "up-a" there
// proves the copy was made after t0, and a copy is made no earlier than
// what it copies was written, its LastModified. So a run of p with --adopt
// opens the data there from the later of the two, and closes "a" at the
// snapshot, with the rest of its minimum: neither errs low.
func TestPlanReconcile_AListingBoundsAReplicatedMove(t *testing.T) {
	written := daysBefore(40).Add(-time.Minute)
	for _, tc := range []struct {
		name string
		t0   time.Time
		from time.Time
		why  string
	}{
		{"listed after the upload was written", daysBefore(10), daysBefore(10), "the later of the two, the listing"},
		{"listed before the upload existed", daysBefore(60), written, "the later of the two, its earliest LastModified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, listings := replicatedA()
			req := ReconcileRequest{Project: "p", Adopt: true, Listings: listings, listed: listingOfMovedTo(tc.t0, "up-z")}
			out, rep := planOf(t, req, a)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			assert.Equal(t, reconcileAt, rep.Changes[0].At, "closed at the snapshot, which errs high")
			assert.Contains(t, rep.Changes[0].Detail, "closed at the snapshot")
			assert.Equal(t, tc.from, rep.Changes[1].At)
			d := rep.Changes[1].Detail
			assert.Contains(t, d, fmt.Sprintf("listed %q at %s and found none of its upload", movedTo, tc.t0.Format(time.RFC3339)), "names the listing")
			assert.Contains(t, d, "earliest LastModified of its data here in \"GLACIER_IR\", "+written.Format(time.RFC3339), "names the object time")
			assert.Contains(t, d, tc.why)
			o := movedOpened(out)
			require.Len(t, o, 1)
			assert.Equal(t, tc.from, o[0].Start, "opened from the bound, not from t0 alone")
			assert.Empty(t, rep.Untracked)
			assert.Equal(t, reconcileAt, entryByID(t, out, "a").Closes[0].At)
		})
	}
}

// TestPlanReconcile_AClassRewrittenAfterTheCopyIsBoundedByTheListing: "a"
// (GLACIER_IR) and "b" (STANDARD) of "up-a", recorded 40 days before the
// snapshot, were replicated to movedTo. The GLACIER_IR there keeps its
// source's LastModified, so the move is a replica's; but every STANDARD
// object there was written after the entries' data was, as the ledger
// knows it: rewritten there after the copy, so its LastModified bounds
// nothing, and it is opened from the listing, which errs high, not from
// its LastModified, which would err low.
func TestPlanReconcile_AClassRewrittenAfterTheCopyIsBoundedByTheListing(t *testing.T) {
	t0 := daysBefore(60)
	written := daysBefore(40).Add(-time.Minute)
	a, _ := replicatedA()
	b := locatedEntry("b", "p", config.StorageClassStandard, gib, gib, 1)
	b.UploadID, b.Start, b.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
	data := datedAt(dataIn("GLACIER_IR", gib, 1), written, written)
	data["STANDARD"] = datedAt(dataIn("STANDARD", gib, 1), daysBefore(5), daysBefore(5))["STANDARD"]
	listings := movedFrom(ListedUpload{Data: data, Manifest: true, Newest: daysBefore(5)})
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings, listed: listingOfMovedTo(t0)}, a, b)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedClosed, ReconcileMovedOpened, ReconcileMovedOpened}, codesOf(rep))
	from := map[config.StorageClass]time.Time{}
	for _, e := range movedOpened(out) {
		from[e.Class] = e.Start
	}
	assert.Equal(t, written, from[config.StorageClassGlacierIR], "its earliest LastModified, a replica's")
	assert.Equal(t, t0, from[config.StorageClassStandard], "the listing: its LastModified is a rewrite's")
	for _, c := range rep.Changes[2:] {
		if c.Class == config.StorageClassStandard {
			assert.Contains(t, c.Detail, `some of its data here in "STANDARD" was last modified after its entries' data was written`)
		}
	}
}

// TestPlanReconcile_AReplicatedMoveNoListingBounds: no record of movedTo,
// one from the snapshot or later, or one whose first recorded listing found
// the upload there already, and so no recorded listing found none of it
// (#2066 review), bounds nothing: the move books nothing, as before, and
// the reason says why and names --moved-at. So does a move from before the
// record was kept.
func TestPlanReconcile_AReplicatedMoveNoListingBounds(t *testing.T) {
	for name, tc := range map[string]struct {
		listed map[string]ListingRecord
		why    string
	}{
		"no record":           {nil, fmt.Sprintf("no reconcile with --apply recorded a listing of %q before this one", movedTo)},
		"a record of another": {map[string]ListingRecord{testLocation: {Location: testLocation, At: daysBefore(10)}}, "no reconcile with --apply recorded a listing"},
		"one at the snapshot": {listingOfMovedTo(reconcileAt), "no reconcile with --apply recorded a listing"},
		"the first finding it there": {listingOfMovedTo(daysBefore(10), "up-a", "up-z"), fmt.Sprintf("the first listing of %q that a reconcile "+
			"with --apply recorded, at %s, found the upload there already, and each recorded since did too", movedTo, daysBefore(10).Format(time.RFC3339))},
	} {
		t.Run(name, func(t *testing.T) {
			a, listings := replicatedA()
			for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "p"}} {
				run.Listings, run.listed = listings, tc.listed
				out, rep := planOf(t, run, a)
				assertReplica(t, out, rep, a, dataIn("GLACIER_IR", gib, 1))
				s := skipOf(rep, "a")
				require.NotNil(t, s)
				assert.Contains(t, s.Reason, tc.why, "adopt %v", run.Adopt)
				assert.Contains(t, s.Reason, "--moved-at up-a=TIME", "adopt %v", run.Adopt)
			}
		})
	}
}

// TestPlanReconcile_ABoundedMoveWithoutAdopt: a run without --adopt reports
// a replicated move a listing bounds as one a run of its project with
// --adopt books, not as a replica, and books nothing.
func TestPlanReconcile_ABoundedMoveWithoutAdopt(t *testing.T) {
	a, listings := replicatedA()
	out, rep := planOf(t, ReconcileRequest{Project: "p", Listings: listings, listed: listingOfMovedTo(daysBefore(10))}, a)
	assert.Empty(t, rep.Changes)
	assert.Empty(t, entryByID(t, out, "a").Closes)
	require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
	assert.Contains(t, rep.Skipped[0].Reason, `budget reconcile "p" --adopt`)
	assert.Contains(t, rep.Skipped[0].Reason, "bounded by the listing")
	for _, u := range rep.Untracked {
		assert.NotEqual(t, ReconcileReplica, u.Code, "%s", u.Location)
	}
}

// TestPlanReconcile_MovedAtBeforeTheListingIsRefused: --moved-at still dates
// a bounded move, but a TIME before the listing that found none of the
// upload where it is now can't be when the copy there was made: it is
// refused, naming that listing. A TIME after it books the move from TIME.
func TestPlanReconcile_MovedAtBeforeTheListingIsRefused(t *testing.T) {
	t0 := daysBefore(20)
	a, listings := replicatedA()
	req := ReconcileRequest{Project: "p", Adopt: true, Listings: listings, listed: listingOfMovedTo(t0), MovedAt: map[string]time.Time{"up-a": daysBefore(30)}}
	_, _, err := planReconcile(AccrualLedger{Entries: []AccrualEntry{a}}, withAt(req), testOpen, nil)
	require.ErrorIs(t, err, ErrMovedAt)
	assert.Contains(t, err.Error(), fmt.Sprintf("before %s, when a reconcile with --apply listed %q and found none of the upload there", t0.Format(time.RFC3339), movedTo))

	req.MovedAt["up-a"] = daysBefore(15)
	_, rep := planOf(t, req, a)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, daysBefore(15), rep.Changes[1].At, "--moved-at dates it")
}

// withAt is req at reconcileAt when it names no time.
func withAt(req ReconcileRequest) ReconcileRequest {
	if req.At.IsZero() {
		req.At = reconcileAt
	}
	return req
}
