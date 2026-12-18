package cost

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// reconciled2532 is e as an entry reconcile opened: one that stands for no
// record, so it counts no raw size.
func reconciled2532(e AccrualEntry) AccrualEntry {
	e.Origin, e.RawBytes = AccrualReconciled, 0
	return e
}

// hand2532 is e as data attributed to its project by hand (#2036).
func hand2532(e AccrualEntry) AccrualEntry {
	e.Origin, e.RawBytes = AccrualByHand, 0
	e.Hand = AccrualHand{Op: HandAttribute, At: e.Start, Note: "ours"}
	return e
}

// TestPlanReconcile_ARecordsEntryBesideOneReconcileOpenedIsCountedTwice pins
// #2532. E, an entry of upload V's record, has no location; R is an entry
// reconcile opened at s3://b/x//y, beside E while E had none, for all of V
// listed there, which the report called counted twice in part. Once E is
// placed at x//y by its upload ID, the two are in one class there, and both
// were skipped as shared_class on every run, so they counted V twice for
// good. Reconcile opens an entry only in a class none of its upload's open
// entries there is in, so R counts what E counts: E is closed as counted
// twice, a duplicate's close at the snapshot, which books no early
// deletion, up to what R counts. What E counts beyond that may have been
// deleted, and is closed as any close is. R is reconciled as it is alone,
// so a deletion R counted is booked once, on R.
func TestPlanReconcile_ARecordsEntryBesideOneReconcileOpenedIsCountedTwice(t *testing.T) {
	snap := reconcileAt
	ago := func(days int) time.Time { return snap.AddDate(0, 0, -days) }
	std, ia := config.StorageClassStandard, config.StorageClassStandardIA
	in := func(class config.StorageClass, bytes, objects int64) map[string]ListedClass {
		return dataIn(string(class), bytes, objects)
	}
	adopted := func(e AccrualEntry) AccrualEntry {
		e.Origin = AccrualAdopted
		return e
	}
	for _, tc := range []struct {
		name    string
		entries []AccrualEntry
		listed  map[string]ListedClass // all of V listed at x//y
		// closed is the entry closed, or cut, as counted twice; "" is none,
		// and E and R are both left as shared_class.
		closed string
		more   bool                // E counts more than R does
		early  map[string][2]int64 // the bytes and objects each entry books deleted early
		codes  []ReconcileCode     // the run's changes, in order
		after  map[string]int64    // what is open from the snapshot on, by class
	}{
		{
			name: "E with no location, placed at x//y by its upload ID",
			entries: []AccrualEntry{entry2496("E", "", std, 30*gib, 2, ago(60), false),
				reconciled2532(entry2496("R", xxy2496, std, 30*gib, 2, ago(20), false))},
			listed: in(std, 30*gib, 2), closed: "E",
			codes: []ReconcileCode{ReconcileLocated, ReconcileCountedTwice},
			after: map[string]int64{"STANDARD": 30 * gib},
		},
		{
			name: "E adopted, on its raw size with no object count, placed at x//y by an earlier run",
			entries: []AccrualEntry{adopted(entry2496("E", xxy2496, ia, 30*gib, 0, ago(15), true)),
				reconciled2532(entry2496("R", xxy2496, ia, 30*gib, 2, ago(10), false))},
			listed: in(ia, 30*gib, 2), closed: "E",
			codes: []ReconcileCode{ReconcileCountedTwice},
			after: map[string]int64{"STANDARD_IA": 30 * gib},
		},
		{
			name: "E on a raw size larger than what is listed, its objects all counted by R",
			entries: []AccrualEntry{entry2496("E", xxy2496, ia, 40*gib, 2, ago(15), true),
				reconciled2532(entry2496("R", xxy2496, ia, 30*gib, 2, ago(10), false))},
			listed: in(ia, 30*gib, 2), closed: "E",
			codes: []ReconcileCode{ReconcileCountedTwice},
			after: map[string]int64{"STANDARD_IA": 30 * gib},
		},
		// A file deleted since R was opened: R books it, and E's close of
		// the same file is a duplicate's, so it is booked once.
		{
			name: "a file R counted deleted",
			entries: []AccrualEntry{entry2496("E", xxy2496, ia, 30*gib, 2, ago(15), false),
				reconciled2532(entry2496("R", xxy2496, ia, 30*gib, 2, ago(10), false))},
			listed: in(ia, 10*gib, 1), closed: "E",
			early: map[string][2]int64{"R": {20 * gib, 1}},
			codes: []ReconcileCode{ReconcileCountedTwice, ReconcileResized},
			after: map[string]int64{"STANDARD_IA": 10 * gib},
		},
		// A file deleted before R was opened: R never counted it, so E
		// books it.
		{
			name: "a file deleted before R was opened",
			entries: []AccrualEntry{entry2496("E", xxy2496, ia, 30*gib, 2, ago(15), false),
				reconciled2532(entry2496("R", xxy2496, ia, 10*gib, 1, ago(10), false))},
			listed: in(ia, 10*gib, 1), closed: "E", more: true,
			early: map[string][2]int64{"E": {20 * gib, 1}},
			codes: []ReconcileCode{ReconcileCountedTwice},
			after: map[string]int64{"STANDARD_IA": 10 * gib},
		},
		// A lifecycle rule moved the data: R is closed with its class, and
		// E's count is R's, so V is counted once, in the class it is in.
		{
			name: "the data moved into another class",
			entries: []AccrualEntry{entry2496("E", xxy2496, std, 30*gib, 2, ago(60), false),
				reconciled2532(entry2496("R", xxy2496, std, 30*gib, 2, ago(20), false))},
			listed: in(ia, 30*gib, 2), closed: "E",
			codes: []ReconcileCode{ReconcileCountedTwice, ReconcileClassClosed, ReconcileClassOpened},
			after: map[string]int64{"STANDARD_IA": 30 * gib},
		},
		{
			name: "R counts fewer bytes than are listed",
			entries: []AccrualEntry{entry2496("E", xxy2496, std, 30*gib, 2, ago(60), false),
				reconciled2532(entry2496("R", xxy2496, std, 20*gib, 2, ago(20), false))},
			listed: in(std, 30*gib, 2),
			after:  map[string]int64{"STANDARD": 50 * gib},
		},
		// #2554 review, T1: one byte under is under.
		{
			name: "R counts one byte fewer than are listed, in as many objects",
			entries: []AccrualEntry{entry2496("E", xxy2496, std, 30*gib, 2, ago(60), false),
				reconciled2532(entry2496("R", xxy2496, std, 30*gib-1, 2, ago(20), false))},
			listed: in(std, 30*gib, 2),
			after:  map[string]int64{"STANDARD": 60*gib - 1},
		},
		{
			name: "R counts fewer objects than are listed",
			entries: []AccrualEntry{entry2496("E", xxy2496, std, 30*gib, 2, ago(60), false),
				reconciled2532(entry2496("R", xxy2496, std, 30*gib, 1, ago(20), false))},
			listed: in(std, 30*gib, 2),
			after:  map[string]int64{"STANDARD": 60 * gib},
		},
		{
			name: "two entries reconcile opened",
			entries: []AccrualEntry{reconciled2532(entry2496("E", xxy2496, std, 30*gib, 2, ago(60), false)),
				reconciled2532(entry2496("R", xxy2496, std, 30*gib, 2, ago(20), false))},
			listed: in(std, 30*gib, 2),
			after:  map[string]int64{"STANDARD": 60 * gib},
		},
		{
			name: "an attribution by hand beside R",
			entries: []AccrualEntry{hand2532(entry2496("E", xxy2496, std, 30*gib, 2, ago(60), false)),
				reconciled2532(entry2496("R", xxy2496, std, 30*gib, 2, ago(20), false))},
			listed: in(std, 30*gib, 2),
			after:  map[string]int64{"STANDARD": 60 * gib},
		},
		{
			name: "two entries of records",
			entries: []AccrualEntry{entry2496("E", xxy2496, std, 30*gib, 2, ago(60), false),
				entry2496("R", xxy2496, std, 30*gib, 2, ago(20), false)},
			listed: in(std, 30*gib, 2),
			after:  map[string]int64{"STANDARD": 60 * gib},
		},
		{
			name: "two entries of records beside R",
			entries: []AccrualEntry{reconciled2532(entry2496("R", xxy2496, std, 30*gib, 2, ago(20), false)),
				entry2496("E", xxy2496, std, 30*gib, 2, ago(60), false),
				entry2496("E2", xxy2496, std, 10*gib, 1, ago(60), false)},
			listed: in(std, 30*gib, 2),
			after:  map[string]int64{"STANDARD": 70 * gib},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			written := ago(100)
			listings := []ReconcileListing{listingAt(xxy2496, map[string]ListedUpload{"V": {
				Data: datedAt(tc.listed, written, written), Manifest: true, Newest: written}})}
			out, rep := planOf(t, ReconcileRequest{Project: "p", At: snap, Listings: listings}, tc.entries...)
			require.NoError(t, out.Validate())
			if tc.closed == "" {
				assert.Empty(t, rep.Changes)
				assert.Equal(t, []ReconcileCode{ReconcileSharedClass}, slices.Compact(skipCodes(rep)))
				assert.Equal(t, tc.after, openAt2496(out, snap.Add(time.Hour)))
				return
			}
			assert.Equal(t, tc.codes, codesOf(rep))
			assert.Empty(t, rep.Skipped, "no shared_class")
			var c ReconcileChange
			for _, ch := range rep.Changes {
				if ch.Code == ReconcileCountedTwice {
					c = ch
				}
			}
			require.Equal(t, tc.closed, c.EntryID)
			assert.Equal(t, tc.more, strings.Contains(c.Detail, "it counted more than that entry does"), c.Detail)
			assert.Equal(t, !tc.more, strings.Contains(c.Detail, "none of it was deleted"), c.Detail)
			assert.Contains(t, c.Detail, `entry "R"`)
			e := entryByID(t, out, tc.closed)
			assert.Equal(t, xxy2496, e.Location)
			end, closed := e.ClosedAt()
			require.True(t, closed, "%s is closed whole: %+v", tc.closed, e.Closes)
			assert.Equal(t, snap, end.UTC(), "at the snapshot, never earlier")
			var dup *AccrualClose
			for k := range e.Closes {
				if e.Closes[k].Duplicate {
					dup = &e.Closes[k]
				}
			}
			if assert.NotNil(t, dup, "%s's count made twice is closed as a duplicate's: %+v", tc.closed, e.Closes) {
				assert.Equal(t, snap, dup.At.UTC())
			}
			for _, id := range []string{"E", "R"} {
				want := 0.0
				if d, ok := tc.early[id]; ok {
					want = earlyDeletion(entryByID(t, AccrualLedger{Entries: tc.entries}, id), d[0], d[1], snap).ListCost
				}
				got := entryByID(t, out, id)
				assert.InDelta(t, want, got.earlyDeletionBooked().ListCost, 1e-9, "%s's early deletion", id)
			}
			before := map[string]int64{}
			for _, x := range tc.entries {
				bytes, _, _ := x.openSize()
				before[x.listedClass()] += bytes
			}
			assert.Equal(t, before, openAt2496(out, snap.Add(-time.Hour)), "both count V till the snapshot, which errs high")
			assert.Equal(t, tc.after, openAt2496(out, snap.Add(time.Hour)), "V is counted once from the snapshot")

			again, rep2 := planOf(t, ReconcileRequest{Project: "p", At: snap.Add(time.Hour), Listings: listings}, out.Entries...)
			assert.Empty(t, rep2.Changes, "a rerun changes nothing more: %v", codesOf(rep2))
			assert.Empty(t, rep2.Skipped)
			assert.Equal(t, openAt2496(out, snap.Add(2*time.Hour)), openAt2496(again, snap.Add(2*time.Hour)))
		})
	}
}
