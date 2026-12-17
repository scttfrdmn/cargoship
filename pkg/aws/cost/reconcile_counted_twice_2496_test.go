package cost

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

const xy2496, xxy2496 = "s3://b/x/y", "s3://b/x//y"

// entry2496 is upload V's open entry at loc of bytes in objects objects in
// class, from start, measured unless raw, with its class's minimum.
func entry2496(id, loc string, class config.StorageClass, bytes, objects int64, start time.Time, raw bool) AccrualEntry {
	e := testEntry(id, "p", class, bytes, objects, start)
	e.UploadID, e.Location = "V", loc
	if !raw {
		e.StoredBytes = bytes
	}
	e.MinDays = pricingfallback.MinStorageDays(class)
	return e
}

// openAt2496 is what out's entries of V hold open at at, by class.
func openAt2496(out AccrualLedger, at time.Time) map[string]int64 {
	held := map[string]int64{}
	for _, e := range out.Entries {
		if e.UploadID != "V" {
			continue
		}
		spans, _ := e.timeline()
		for _, s := range spans {
			if !s.from.After(at) && (s.to.IsZero() || s.to.After(at)) {
				held[e.listedClass()] += s.bytes
			}
		}
	}
	return held
}

// TestPlanReconcile_ACountedTwiceCloseNeverBillsLow pins #2496 review,
// rounds 2 and 3. V's files are stored under s3://b/x/y, and its entries
// there (E) and at s3://b/x//y (F, G) count them twice; x/y's listing says
// so (ListedUpload.CountedAt). E's close of the count made twice is a
// duplicate's, which books no early deletion, at the snapshot: both count
// the files till then, which errs high. Round 3 dated it where the entries
// at x//y began, where they held what is listed there; but an entry opened
// for copies of the files, deleted since, holds as much, and dated where it
// began, the files were counted by neither from then, which billed them
// low (L1). An entry on its raw size, as a direct upload's before v0.52.0
// is, is judged by its objects where it records them (N3), else by its
// bytes (U1). What E counted beyond what x//y counts may have been deleted:
// only that is closed as any close is, with its early deletion (N2).
func TestPlanReconcile_ACountedTwiceCloseNeverBillsLow(t *testing.T) {
	snap := reconcileAt
	ago := func(days int) time.Time { return snap.AddDate(0, 0, -days) }
	std, ia := config.StorageClassStandard, config.StorageClassStandardIA
	in := func(class config.StorageClass, bytes, objects int64) map[string]ListedClass {
		return dataIn(string(class), bytes, objects)
	}
	both := func(a, b map[string]ListedClass) map[string]ListedClass {
		out := map[string]ListedClass{}
		for _, m := range []map[string]ListedClass{a, b} {
			for c, l := range m {
				o := out[c]
				o.Bytes, o.Objects = o.Bytes+l.Bytes, o.Objects+l.Objects
				out[c] = o
			}
		}
		return out
	}
	cut := func(e AccrualEntry, at time.Time, deleted, deletedObjects int64) AccrualEntry {
		e.Closes = append(e.Closes, AccrualClose{ID: "earlier-" + e.ID, At: at, StoredBytes: deleted, Objects: deletedObjects,
			RemainingBytes: e.StoredBytes - deleted, RemainingObjects: e.Objects - deletedObjects, Reason: CloseReconcile})
		return e
	}
	// early is the early deletion of deleted of E's bytes, as objects
	// objects, at the snapshot.
	early := func(deleted, objects int64) func(e AccrualEntry) float64 {
		return func(e AccrualEntry) float64 { return earlyDeletion(e, deleted, objects, snap).ListCost }
	}

	for _, tc := range []struct {
		name    string
		entries []AccrualEntry
		here    map[string]ListedClass // what else of V is listed at x/y
		counted map[string]ListedClass // V's files at x/y, which x//y counts
		there   map[string]ListedClass // all of V listed at x//y
		// closed is the entries closed, or cut, as counted twice, each at
		// the snapshot.
		closed  []string
		probe   time.Time        // a time before the snapshot
		atLeast map[string]int64 // what was stored at probe, at the least, by class
		early   func(e AccrualEntry) float64
		more    bool // E counted more than is counted at x//y
	}{
		{
			name: "N1: x//y's entry holds own data deleted since, in another class",
			entries: []AccrualEntry{entry2496("E", xy2496, std, 30*gib, 2, ago(60), false),
				entry2496("G", xxy2496, ia, 400*gib, 4, ago(20), false)},
			counted: in(std, 30*gib, 2), there: both(in(std, 30*gib, 2), in(ia, 100*gib, 1)),
			closed: []string{"E"}, probe: ago(15),
			atLeast: map[string]int64{"STANDARD": 30 * gib, "STANDARD_IA": 400 * gib},
		},
		{
			name: "N1: x//y's entry holds own data deleted since, in the files' class",
			entries: []AccrualEntry{entry2496("E", xy2496, std, 30*gib, 2, ago(60), false),
				entry2496("G", xxy2496, std, 400*gib, 4, ago(20), false)},
			counted: in(std, 30*gib, 2), there: in(std, 130*gib, 3),
			closed: []string{"E"}, probe: ago(15),
			atLeast: map[string]int64{"STANDARD": 430 * gib},
		},
		// #2496 review, round 3, I-A: G was opened at x//y for copies of
		// the files, which were deleted since, so it holds what is listed
		// there, the files, as if it had stood for them from its start.
		{
			name: "L1: x//y's entry was opened for copies of the files, deleted since",
			entries: []AccrualEntry{entry2496("E", xy2496, std, 30*gib, 2, ago(60), false),
				entry2496("G", xxy2496, std, 30*gib, 2, ago(20), false)},
			counted: in(std, 30*gib, 2), there: in(std, 30*gib, 2),
			closed: []string{"E"}, probe: ago(15),
			atLeast: map[string]int64{"STANDARD": 60 * gib},
		},
		{
			name: "L1: copies in the files' class with a minimum",
			entries: []AccrualEntry{entry2496("E", xy2496, ia, 30*gib, 2, ago(60), false),
				entry2496("G", xxy2496, ia, 30*gib, 2, ago(20), false)},
			counted: in(ia, 30*gib, 2), there: in(ia, 30*gib, 2),
			closed: []string{"E"}, probe: ago(15),
			atLeast: map[string]int64{"STANDARD_IA": 60 * gib},
		},
		{
			name: "two entries at x//y",
			entries: []AccrualEntry{entry2496("E", xy2496, std, 10*gib, 1, ago(60), false),
				entry2496("E2", xy2496, ia, 20*gib, 1, ago(60), false),
				entry2496("F", xxy2496, std, 10*gib, 1, ago(20), false),
				entry2496("F2", xxy2496, ia, 20*gib, 1, ago(5), false)},
			counted: both(in(std, 10*gib, 1), in(ia, 20*gib, 1)), there: both(in(std, 10*gib, 1), in(ia, 20*gib, 1)),
			closed: []string{"E", "E2"}, probe: ago(3),
			atLeast: map[string]int64{"STANDARD": 20 * gib, "STANDARD_IA": 40 * gib},
		},
		{
			name: "x//y's entry began before E",
			entries: []AccrualEntry{entry2496("E", xy2496, ia, 30*gib, 2, ago(10), false),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(60), false)},
			counted: in(ia, 30*gib, 2), there: in(ia, 30*gib, 2),
			closed: []string{"E"}, probe: ago(5),
			atLeast: map[string]int64{"STANDARD_IA": 60 * gib},
		},
		{
			name: "E was cut since x//y's entry began",
			entries: []AccrualEntry{cut(entry2496("E", xy2496, std, 35*gib, 3, ago(60), false), ago(5), 5*gib, 1),
				entry2496("F", xxy2496, std, 30*gib, 2, ago(20), false)},
			counted: in(std, 30*gib, 2), there: in(std, 30*gib, 2),
			closed: []string{"E"}, probe: ago(3),
			atLeast: map[string]int64{"STANDARD": 60 * gib},
		},
		{
			name: "N3: E on its raw size, its objects all counted at x//y",
			entries: []AccrualEntry{entry2496("E", xy2496, ia, 30*gib, 2, ago(15), true),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(10), false)},
			counted: in(ia, 30*gib, 2), there: in(ia, 30*gib, 2),
			closed: []string{"E"}, probe: ago(5),
			atLeast: map[string]int64{"STANDARD_IA": 60 * gib},
		},
		{
			name: "N3c: E on a raw size larger than what is listed, its objects all counted at x//y",
			entries: []AccrualEntry{entry2496("E", xy2496, ia, 40*gib, 2, ago(15), true),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(10), false)},
			counted: in(ia, 30*gib, 2), there: in(ia, 30*gib, 2),
			closed: []string{"E"}, probe: ago(5),
			atLeast: map[string]int64{"STANDARD_IA": 70 * gib},
		},
		{
			name: "N3: E on its raw size, its files moved into another class since",
			entries: []AccrualEntry{entry2496("E", xy2496, std, 30*gib, 2, ago(15), true),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(10), false)},
			counted: in(ia, 30*gib, 2), there: in(ia, 30*gib, 2),
			closed: []string{"E"}, probe: ago(5),
			atLeast: map[string]int64{"STANDARD": 30 * gib, "STANDARD_IA": 30 * gib},
		},
		// #2496 review, round 3, nit 5 (norawonly): E's raw size is more
		// than what is stored, and its files moved class, so whether it
		// counts no more than x//y does is asked of all classes, by its
		// objects alone.
		{
			name: "N3: E on a raw size larger than what is listed, its files moved into another class since",
			entries: []AccrualEntry{entry2496("E", xy2496, std, 40*gib, 2, ago(15), true),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(10), false)},
			counted: in(ia, 30*gib, 2), there: in(ia, 30*gib, 2),
			closed: []string{"E"}, probe: ago(5),
			atLeast: map[string]int64{"STANDARD": 40 * gib, "STANDARD_IA": 30 * gib},
		},
		{
			name: "N2: a file deleted, so E counted more: only the rest books its early deletion",
			entries: []AccrualEntry{entry2496("E", xy2496, ia, 30*gib, 2, ago(15), false),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(10), false)},
			counted: in(ia, 10*gib, 1), there: in(ia, 10*gib, 1),
			closed: []string{"E"}, probe: ago(12),
			atLeast: map[string]int64{"STANDARD_IA": 30 * gib},
			early:   early(20*gib, 1),
			more:    true,
		},
		{
			name: "N2: a file deleted beside another object at x/y: cut to it, only the rest books its early deletion",
			entries: []AccrualEntry{entry2496("E", xy2496, ia, 35*gib, 3, ago(15), false),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(10), false)},
			here: in(ia, 5*gib, 1), counted: in(ia, 10*gib, 1), there: in(ia, 10*gib, 1),
			closed: []string{"E"}, probe: ago(12),
			atLeast: map[string]int64{"STANDARD_IA": 35 * gib},
			early:   early(20*gib, 1),
			more:    true,
		},
		// #2496 review, round 3, nit 2: E records no object count, so its
		// objects say nothing, and a file deleted was closed as a count
		// made twice, which booked no early deletion. It is judged by its
		// bytes: what it counts beyond x//y may have been deleted.
		{
			name: "U1: E on its raw size, with no object count, and a file deleted",
			entries: []AccrualEntry{entry2496("E", xy2496, ia, 30*gib, 0, ago(15), true),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(10), false)},
			counted: in(ia, 10*gib, 1), there: in(ia, 10*gib, 1),
			closed: []string{"E"}, probe: ago(12),
			atLeast: map[string]int64{"STANDARD_IA": 30 * gib},
			early:   early(20*gib, 0),
			more:    true,
		},
		// It is judged so in all classes too: as it counts more than x//y
		// does, it is closed as any close is.
		{
			name: "U1: E on its raw size, with no object count, its files moved into another class and one deleted",
			entries: []AccrualEntry{entry2496("E", xy2496, config.StorageClassGlacierIR, 30*gib, 0, ago(15), true),
				entry2496("F", xxy2496, ia, 30*gib, 2, ago(10), false)},
			counted: in(ia, 10*gib, 1), there: in(ia, 10*gib, 1),
			probe:   ago(12),
			atLeast: map[string]int64{"GLACIER_IR": 30 * gib},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			written := ago(100)
			listings := []ReconcileListing{
				listingAt(xy2496, map[string]ListedUpload{"V": {Data: datedAt(tc.here, written, written), Newest: written,
					CountedAt: xxy2496, Counted: tc.counted}}),
				listingAt(xxy2496, map[string]ListedUpload{"V": {Data: datedAt(tc.there, written, written), Manifest: true,
					Newest: written}}),
			}
			out, rep := planOf(t, ReconcileRequest{Project: "p", At: snap, Listings: listings}, tc.entries...)
			require.NoError(t, out.Validate())
			byEntry := map[string]ReconcileChange{}
			for _, c := range rep.Changes {
				if c.Code == ReconcileCountedTwice {
					byEntry[c.EntryID] = c
				}
			}
			require.Len(t, byEntry, len(tc.closed), "codes %v", codesOf(rep))
			for _, id := range tc.closed {
				e := entryByID(t, out, id)
				c, ok := byEntry[id]
				require.True(t, ok, "%s is closed, or cut, as counted twice: %v", id, codesOf(rep))
				var dup *AccrualClose
				for k := range e.Closes {
					if e.Closes[k].Duplicate {
						dup = &e.Closes[k]
					}
				}
				if assert.NotNil(t, dup, "%s's count made twice is closed as a duplicate's: %+v", id, e.Closes) {
					assert.Equal(t, snap, dup.At.UTC(), "%s's duplicate takes effect at the snapshot", id)
				}
				assert.True(t, c.At.IsZero(), "a close at the snapshot is reported as one: %s", c.At)
				want := 0.0
				if tc.early != nil {
					want = tc.early(entryByID(t, AccrualLedger{Entries: tc.entries}, id))
				}
				assert.InDelta(t, want, e.earlyDeletionBooked().ListCost, 1e-9, "%s's early deletion", id)
				assert.Equal(t, tc.more, strings.Contains(c.Detail, "it counted more than is counted there"), c.Detail)
				assert.Equal(t, !tc.more, strings.Contains(c.Detail, "none of them was deleted"), c.Detail)
			}
			if tc.closed == nil {
				e := entryByID(t, out, "E")
				assert.Positive(t, e.earlyDeletionBooked().ListCost, "what E counted may have been deleted: %v", codesOf(rep))
			}
			if tc.here != nil {
				e := entryByID(t, out, "E")
				bytes, objects, open := e.openSize()
				assert.True(t, open)
				assert.Equal(t, [2]int64{5 * gib, 1}, [2]int64{bytes, objects}, "cut to the other object: %+v", e.Closes)
			}
			held := openAt2496(out, tc.probe)
			for class, least := range tc.atLeast {
				assert.GreaterOrEqual(t, held[class], least, "%s at %s: billed low", class, tc.probe.Format(time.DateOnly))
			}

			again, rep2 := planOf(t, ReconcileRequest{Project: "p", At: snap.Add(time.Hour), Listings: listings}, out.Entries...)
			assert.NotContains(t, codesOf(rep2), ReconcileCountedTwice, "a rerun changes nothing more")
			assert.Equal(t, openAt2496(out, tc.probe), openAt2496(again, tc.probe))
		})
	}
}
