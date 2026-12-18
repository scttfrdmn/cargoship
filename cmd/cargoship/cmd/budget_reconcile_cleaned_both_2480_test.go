package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

const (
	// ownXXY2480 is data of V's own under s3://b/x//y, which no CargoShip
	// from v0.52.0 on wrote there.
	ownXXY2480 = "x//y/uploads/V/files/own.txt"
	// extraXY2480 is another object of V's under s3://b/x/y, outside its
	// files/, which its manifest doesn't name (one in files/ there leaves
	// V unmeasured, #2136).
	extraXY2480 = "x/y/uploads/V/extra.bin"
)

// openSizes2480 is the open size of each of V's entries, by location and
// class: the size its last close left, or the size it was recorded at.
func openSizes2480(t *testing.T) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, e := range accrualEntryOf(t, "V") {
		if _, closed := e.ClosedAt(); closed {
			continue
		}
		size := e.PricedBytes()
		if n := len(e.Closes); n > 0 {
			size = e.Closes[n-1].RemainingBytes
		}
		out[e.Location+" "+string(e.Class)] = size
	}
	return out
}

// TestBudgetReconcile_APlacedEntryKeepsItsFilesBesideTheUploadsDataAtXXY
// pins #2480. V's entry is placed at s3://b/x/y, where its files are, and V
// has data of its own under s3://b/x//y, where its manifest is. A run that
// lists both with --adopt adopts that data there (#2457). The next run
// found an open entry of V at x//y, so it counted the files there: it
// closed the entry at x/y as gone, "none of its upload's objects is stored
// under s3://b/x/y", which is false, and opened, or grew, one at x//y for
// them, which restarts an IA class's minimum. The entry at x//y stands for
// V's own data there, not the files, so they stay counted at x/y: nothing
// changes, and the totals hold.
func TestBudgetReconcile_APlacedEntryKeepsItsFilesBesideTheUploadsDataAtXXY(t *testing.T) {
	both := []string{"s3://b/x/y", "s3://b/x//y"}
	for _, tc := range []struct {
		name  string
		class s3types.ObjectStorageClass // of V's own data at x//y
		own   int64                      // the size of each of 2 objects; 5 B in 1 unless set
		adopt bool                       // the second run's
	}{
		{name: "its own data in STANDARD", class: s3types.ObjectStorageClassStandard, adopt: true},
		{name: "its own data in STANDARD_IA", class: s3types.ObjectStorageClassStandardIa, adopt: true},
		{name: "its own data in STANDARD_IA, the next run without --adopt", class: s3types.ObjectStorageClassStandardIa},
		// #2496 review, nit 1: the entry at x//y counts more than the files
		// do, in bytes and in objects, but not them as well.
		{name: "its own data larger than the files", class: s3types.ObjectStorageClassStandard, own: 20, adopt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			own := cmp.Or(tc.own, 5)
			f.put("b", ownXXY2480, own, tc.class, at)
			if tc.own > 0 {
				f.put("b", "x//y/uploads/V/files/own2.txt", own, tc.class, at) // as many objects as the files
				own *= 2
			}
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, "")
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
			require.NoError(t, err, out)
			require.Equal(t, "s3://b/x/y", entryV2136(t).Location, out)
			out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: true, project: "p", locations: both})
			require.NoError(t, err, out)
			want := map[string]int64{"s3://b/x/y STANDARD": 30, "s3://b/x//y " + string(tc.class): own}
			require.Equal(t, want, openSizes2480(t), "V's own data at x//y is adopted there: %s", out)

			out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: tc.adopt, project: "p", locations: both})
			require.NoError(t, err, out)
			assert.NotContains(t, out, "gone", "the entry at x/y is where V's files are")
			assert.NotContains(t, out, "none of its upload's objects")
			assert.Contains(t, out, "Unchanged: 2 entries agree with the listing")
			assert.Equal(t, want, openSizes2480(t), "the totals are unchanged")
			for _, e := range accrualEntryOf(t, "V") {
				assert.Empty(t, e.Closes, "nothing of V is closed at %s", e.Location)
			}
		})
	}
}

// TestBudgetReconcile_EntriesAtBothCountTheFilesOnceAndSaySo pins the
// entries-at-both case of #2480: V's entry placed at x/y, beside another
// object of V's there, and a second entry of V at x//y that stands for the
// files too, as --adopt opened one before v0.54.0. The files are counted at
// x//y, and the entry at x/y was cut to the other object, "30 B in 2
// objects deleted", or, with it in another class, closed as "none of its
// upload is in STANDARD now": both false, as the files are stored, and
// counted there. It is cut, or closed, as counted twice, naming x//y.
func TestBudgetReconcile_EntriesAtBothCountTheFilesOnceAndSaySo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		class s3types.ObjectStorageClass // of the other object at x/y
		// before and after are V's open sizes, before the run that lists
		// both and after it.
		before, after map[string]int64
	}{
		{name: "the other object in STANDARD", class: s3types.ObjectStorageClassStandard,
			before: map[string]int64{"s3://b/x/y STANDARD": 35, "s3://b/x//y STANDARD": 30},
			after:  map[string]int64{"s3://b/x/y STANDARD": 5, "s3://b/x//y STANDARD": 30}},
		{name: "the other object in STANDARD_IA", class: s3types.ObjectStorageClassStandardIa,
			before: map[string]int64{"s3://b/x/y STANDARD": 30, "s3://b/x/y STANDARD_IA": 5, "s3://b/x//y STANDARD": 30},
			after:  map[string]int64{"s3://b/x/y STANDARD_IA": 5, "s3://b/x//y STANDARD": 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", extraXY2480, 5, tc.class, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, "")
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
			require.NoError(t, err, out)
			recordV2136(t, "s3://b/x//y")
			require.Equal(t, tc.before, openSizes2480(t), out)

			out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y", "s3://b/x//y"}})
			require.NoError(t, err, out)
			assert.Equal(t, tc.after, openSizes2480(t), "the files are counted once, at x//y: %s", out)
			for _, s := range []string{"objects deleted", "gone", "none of its upload", "It left at some time"} {
				assert.NotContains(t, out, s, "nothing of V's left x/y")
			}
			assert.Contains(t, out, `its upload's files under "s3://b/x/y" are counted by its entry at "s3://b/x//y"`)
			assert.Contains(t, out, "none of them was deleted")
			assert.Contains(t, out, "counted_twice", "the code, for --json too")
		})
	}
}

// recordV2480 records upload V in the budget store, size bytes in 2 objects
// of class at location, as recordV2136 does in STANDARD.
func recordV2480(t *testing.T, location string, class cargoconfig.StorageClass, size int64) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
		StorageClass: class, SizeBytes: size, StoredBytes: size, Objects: 2, Location: location}}, "us-east-1", "V", "p", nil))
}

// reclass2480 moves key, in f's bucket b, into class, as a lifecycle rule
// moves an object.
func reclass2480(t *testing.T, f *fakeBuckets, key string, class s3types.ObjectStorageClass) {
	t.Helper()
	for i := range f.objects["b"] {
		if aws.ToString(f.objects["b"][i].Key) == key {
			f.objects["b"][i].StorageClass = class
			return
		}
	}
	t.Fatalf("no object %s", key)
}

// entriesAt2480 is V's open entries recorded at location.
func entriesAt2480(t *testing.T, location string) []cost.AccrualEntry {
	t.Helper()
	var out []cost.AccrualEntry
	for _, e := range accrualEntryOf(t, "V") {
		if _, closed := e.ClosedAt(); !closed && e.Location == location {
			out = append(out, e)
		}
	}
	return out
}

// linesNaming2480 is each line of out that names one of entries, by the
// short id the report gives (shortID).
func linesNaming2480(out string, entries []cost.AccrualEntry) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		for _, e := range entries {
			if strings.Contains(l, "entry "+shortID(e.ID)+")") {
				lines = append(lines, l)
			}
		}
	}
	return lines
}

// entriesAtBoth2480 is the shape #2496 is for: V's entry placed at
// s3://b/x/y, where its files are, and a second entry of V at s3://b/x//y,
// of the files in xxy, as a reconcile --adopt before v0.54.0 opened one.
func entriesAtBoth2480(t *testing.T, f *fakeBuckets, files s3types.ObjectStorageClass, xxy cargoconfig.StorageClass) {
	t.Helper()
	at := time.Now().Add(-48 * time.Hour)
	f.put("b", fileA2136, 10, files, at)
	f.put("b", fileB2136, 20, files, at)
	storeManifest2095(t, f, ownV2136, manifestV2136())
	recordV2480(t, "", cargoconfig.StorageClass(files), 30)
	out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
	require.NoError(t, err, out)
	require.Equal(t, "s3://b/x/y", entryV2136(t).Location, out)
	recordV2480(t, "s3://b/x//y", xxy, 30)
}

// TestBudgetReconcile_EmptyFilesStayCountedWhereTheirEntryIs pins #2496
// review, Important 1: V's entry is placed at s3://b/x/y, its files there
// are empty, and no entry of V is at s3://b/x//y. Whether the entries at
// x//y stand for the files was asked of their bytes alone, and none at all
// count 0 B, as the files hold, so a run that listed both closed the entry
// at x/y as counted twice, by an entry at x//y that isn't there. Nothing
// counted the files from then on, and a run with --adopt called them a
// replica of what the entry closed had stood for. No entries stand for
// nothing: the entry at x/y stays open, as it did before #2496.
func TestBudgetReconcile_EmptyFilesStayCountedWhereTheirEntryIs(t *testing.T) {
	both := []string{"s3://b/x/y", "s3://b/x//y"}
	for _, tc := range []struct {
		name  string
		class s3types.ObjectStorageClass
		own   bool // 5 B of V's own data at x//y, adopted there
	}{
		{"STANDARD", s3types.ObjectStorageClassStandard, false},
		{"STANDARD_IA", s3types.ObjectStorageClassStandardIa, false},
		// #2496 review, round 2, nit 3 (bytesonly): the entry adopted at
		// x//y counts 5 B, as much as is listed there with the files, but
		// in 1 object, not 3, so it doesn't stand for them.
		{"beside own data adopted at x//y", s3types.ObjectStorageClassStandard, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := tc.class
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 0, class, at)
			f.put("b", fileB2136, 0, class, at)
			if tc.own {
				f.put("b", ownXXY2480, 5, class, at)
			}
			m := manifestV2136()
			m.Files[0].Size, m.Files[1].Size = 0, 0
			storeManifest2095(t, f, ownV2136, m)
			recordV2480(t, "", cargoconfig.StorageClass(class), 0)
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
			require.NoError(t, err, out)
			want := map[string]int64{"s3://b/x/y " + string(class): 0}
			require.Equal(t, want, openSizes2480(t), out)
			adopts := []bool{false, true}
			if tc.own {
				out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: true, project: "p", locations: both})
				require.NoError(t, err, out)
				want["s3://b/x//y "+string(class)] = 5
				require.Equal(t, want, openSizes2480(t), "V's own data at x//y is adopted there: %s", out)
				adopts = []bool{true, false}
			}

			for _, adopt := range adopts {
				out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: adopt, project: "p", locations: both})
				require.NoError(t, err, out)
				assert.NotContains(t, out, "counted_twice", "no entry at x//y counts them")
				assert.NotContains(t, out, "untracked")
				assert.NotContains(t, out, "replica")
				assert.NotContains(t, out, "early deletion")
				assert.Equal(t, want, openSizes2480(t), "the files stay counted at x/y, adopt %v: %s", adopt, out)
				if tc.own {
					assert.Contains(t, out, "Unchanged: 2 entries agree with the listing")
				}
			}
		})
	}
}

// TestBudgetReconcile_EntriesAtBothCountTheFilesOnceWhateverTheirClassNow
// pins #2496 review, Important 2: entries at both counted V's files in the
// class they were in, and a lifecycle rule moved them since. Whether the
// entries at x//y stand for the files was asked class by class, so the
// files stayed counted at x/y, and at x//y too, where the entry was skipped
// as holding V's manifest alone, "a direct upload before v0.31.0 stored its
// files … outside it": 60 B counted for 30 B stored, on every run. With one
// file moved, the entry at x/y was cut, "10 B in 1 objects deleted", which
// is false. With the entry at x//y in the class the files are in now, the
// one at x/y was closed as gone, "none of its upload's objects is stored
// under s3://b/x/y". The entries are compared on what they count in all
// classes: the files are counted once, at x//y, and the entry at x/y is
// closed as counted twice, on the next run as on this.
func TestBudgetReconcile_EntriesAtBothCountTheFilesOnceWhateverTheirClassNow(t *testing.T) {
	both := []string{"s3://b/x/y", "s3://b/x//y"}
	ia := s3types.ObjectStorageClassStandardIa
	for _, tc := range []struct {
		name  string
		xxy   cargoconfig.StorageClass // the class of the entry at x//y
		moved []string                 // the files moved into STANDARD_IA since
		after map[string]int64
		extra bool // another object of V's at x/y, in STANDARD, so the entry there is cut to it
	}{
		{"both files moved into STANDARD_IA", cargoconfig.StorageClassStandard, []string{fileA2136, fileB2136},
			map[string]int64{"s3://b/x//y STANDARD_IA": 30}, false},
		{"one file moved into STANDARD_IA", cargoconfig.StorageClassStandard, []string{fileA2136},
			map[string]int64{"s3://b/x//y STANDARD": 20, "s3://b/x//y STANDARD_IA": 10}, false},
		{"the entry at x//y in STANDARD_IA, as the files are now", cargoconfig.StorageClassStandardIA,
			[]string{fileA2136, fileB2136}, map[string]int64{"s3://b/x//y STANDARD_IA": 30}, false},
		// #2496 review, round 2, nit 3 (classonly2): the entry at x/y is
		// cut, in a class x//y counts none of the files in.
		{"both files moved into STANDARD_IA, beside another object at x/y", cargoconfig.StorageClassStandard,
			[]string{fileA2136, fileB2136}, map[string]int64{"s3://b/x/y STANDARD": 5, "s3://b/x//y STANDARD_IA": 30}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1}
			if tc.extra {
				f.put("b", extraXY2480, 5, s3types.ObjectStorageClassStandard, time.Now().Add(-48*time.Hour))
			}
			entriesAtBoth2480(t, f, s3types.ObjectStorageClassStandard, tc.xxy)
			for _, k := range tc.moved {
				reclass2480(t, f, k, ia)
			}
			xy := entriesAt2480(t, "s3://b/x/y")
			require.Len(t, xy, 1)

			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
			require.NoError(t, err, out)
			assert.Equal(t, tc.after, openSizes2480(t), "the files are counted once, at x//y: %s", out)
			lines := linesNaming2480(out, xy)
			require.Len(t, lines, 1, "the entry at x/y: %s", out)
			assert.Contains(t, lines[0], "counted_twice", "it counted what x//y counts")
			assert.Contains(t, lines[0], "none of them was deleted")
			for _, s := range []string{"objects deleted", "gone", "none of its upload's objects", "It left at some time", "; early deletion"} {
				assert.NotContains(t, lines[0], s)
			}
			// What moved at x//y is booked there as any class change is.
			assert.NotContains(t, out, "outside it", "the entry at x//y isn't held as V's manifest alone")
			assert.NotContains(t, out, "manifest_only")

			out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
			require.NoError(t, err, out)
			assert.Equal(t, tc.after, openSizes2480(t), "the next run counts them as this did: %s", out)
			assert.NotContains(t, out, "manifest_only")
		})
	}
}

// TestBudgetReconcile_ACountedTwiceCloseBooksNoEarlyDeletion pins #2496
// review's follow-up: entries at both counted V's files, and the entry at
// x/y was closed, or cut, as counted twice, and the close booked the rest
// of STANDARD_IA's 30 days as an early deletion, though nothing was
// deleted. It ends a count, not data (AccrualClose.Duplicate), and books
// none. Round 3 dated it where the entry at x//y began; round 4 dates it at
// the snapshot, as any reconcile close is: when that entry began to count
// the files can't be told from what it holds
// (TestBudgetReconcile_ACountedTwiceCloseNeverBillsLowWhereCopiesWereDeleted).
func TestBudgetReconcile_ACountedTwiceCloseBooksNoEarlyDeletion(t *testing.T) {
	ia := s3types.ObjectStorageClassStandardIa
	for _, tc := range []struct {
		name   string
		extra  bool // another object of V's at x/y, so the entry there is cut
		closed bool
	}{
		{name: "closed", closed: true},
		{name: "cut to the other object", extra: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1}
			if tc.extra {
				f.put("b", extraXY2480, 5, ia, time.Now().Add(-48*time.Hour))
			}
			entriesAtBoth2480(t, f, ia, cargoconfig.StorageClassStandardIA)
			xxy := entriesAt2480(t, "s3://b/x//y")
			require.Len(t, xxy, 1)
			began := xxy[0].Start.UTC()

			// #2496 review, round 2: a dry run says what the run does, and
			// writes nothing.
			before := accrualEntryOf(t, "V")
			dry, err := reconcileRun(t, f, reconcileOptions{locations: []string{"s3://b/x/y", "s3://b/x//y"}})
			require.NoError(t, err, dry)
			assert.Contains(t, dry, "Dry run: nothing is written")
			assert.Contains(t, dry, "counted_twice")
			assert.NotContains(t, dry, "as of", "at the snapshot, as the run does")
			assert.Equal(t, before, accrualEntryOf(t, "V"), "a dry run writes nothing: %s", dry)

			ran := time.Now()
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y", "s3://b/x//y"}})
			require.NoError(t, err, out)
			assert.Contains(t, out, "counted_twice")
			assert.NotContains(t, out, "; early deletion", "nothing was deleted")
			var xy cost.AccrualEntry
			for _, e := range accrualEntryOf(t, "V") {
				if e.Location == "s3://b/x/y" && e.Class == cargoconfig.StorageClassStandardIA {
					xy = e
				}
			}
			require.NotEmpty(t, xy.Closes, out)
			last := xy.Closes[len(xy.Closes)-1]
			assert.True(t, last.Duplicate, "it ends a count, not data")
			assert.False(t, last.At.Before(ran.Add(-time.Minute)), "at the snapshot, not where x//y's entry began, %s: %s",
				began, last.At)
			_, closed := xy.ClosedAt()
			assert.Equal(t, tc.closed, closed)
			assert.NotContains(t, out, "as of", "the report gives no other date")
			assert.NotContains(t, out, "a count made twice's", "the report's first line says every close is at the snapshot")
		})
	}
}

// TestBudgetReconcile_ACountedTwiceCloseNeverBillsLowWhereCopiesWereDeleted
// pins #2496 review, round 3, I-A, and #2539: V's files are under
// s3://b/x/y, where its entry E is placed, and the user copies them to the
// prefix as typed, s3://b/x//y, which a run with --adopt adopts there, as
// V's own data (G). Once the copies are deleted, G holds what x//y's
// listing holds, the files. Round 3 then took G to stand for them, closed
// E as counted twice, and dated that close where G began: from then the
// files were counted by neither entry, and the copies' storage was billed
// nowhere, which billed both low, for good. #2496 closed E at the
// snapshot instead, which billed the copies' storage, but booked their
// deletion nowhere (#2539). The run that adopted the copies kept the files
// at x/y, and the listing record says so, so the files stay counted there,
// and G is closed, at the snapshot, as the copies were deleted.
func TestBudgetReconcile_ACountedTwiceCloseNeverBillsLowWhereCopiesWereDeleted(t *testing.T) {
	both := []string{"s3://b/x/y", "s3://b/x//y"}
	ledger := reconcileStore(t)
	at := time.Now().Add(-48 * time.Hour)
	f := &fakeBuckets{pageSize: 1}
	f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
	f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
	storeManifest2095(t, f, ownV2136, manifestV2136())
	recordV2136(t, "")
	out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
	require.NoError(t, err, out)
	require.Equal(t, "s3://b/x/y", entryV2136(t).Location, out)
	copies := []string{"x//y/uploads/V/files/a.txt", "x//y/uploads/V/files/b.txt"}
	f.put("b", copies[0], 10, s3types.ObjectStorageClassStandard, at)
	f.put("b", copies[1], 20, s3types.ObjectStorageClassStandard, at)
	out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: true, project: "p", locations: both})
	require.NoError(t, err, out)
	require.Equal(t, map[string]int64{"s3://b/x/y STANDARD": 30, "s3://b/x//y STANDARD": 30}, openSizes2480(t),
		"the copies are adopted at x//y, beside E, which keeps the files: %s", out)
	g := entriesAt2480(t, "s3://b/x//y")
	require.Len(t, g, 1)

	now := time.Now().UTC()
	startsAt2496(t, ledger, map[string]time.Time{"s3://b/x/y": now.AddDate(0, 0, -60), "s3://b/x//y": now.AddDate(0, 0, -20)})
	f.objects["b"] = slices.DeleteFunc(f.objects["b"], func(o s3types.Object) bool {
		return slices.Contains(copies, aws.ToString(o.Key))
	})

	ran := time.Now()
	out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
	require.NoError(t, err, out)
	assert.NotContains(t, out, "counted_twice", "G stood for the copies, not the files")
	assert.NotContains(t, out, "as of")
	assert.Equal(t, map[string]int64{"s3://b/x/y STANDARD": 30}, openSizes2480(t), "E keeps the files: %s", out)
	var e, closed cost.AccrualEntry
	for _, o := range accrualEntryOf(t, "V") {
		switch {
		case o.ID == g[0].ID:
			closed = o
		case o.Location == "s3://b/x/y":
			e = o
		}
	}
	require.NotEmpty(t, e.ID, out)
	assert.Empty(t, e.Closes, "E counts the files still: %s", out)
	end, isClosed := closed.ClosedAt()
	require.True(t, isClosed, "G is closed, as the copies were deleted: %s", out)
	assert.False(t, end.Before(ran.Add(-time.Minute)), "at the snapshot, not from G's start: %s", end)
	// 15 days ago, the files and the copies were stored, 60 B: E and G
	// count them, so neither is billed low.
	probe := now.AddDate(0, 0, -15)
	var held int64
	for _, o := range accrualEntryOf(t, "V") {
		if end, closed := o.ClosedAt(); o.Start.Before(probe) && (!closed || end.After(probe)) {
			held += o.PricedBytes()
		}
	}
	assert.Equal(t, int64(60), held, "what is counted 15 days ago")

	out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
	require.NoError(t, err, out)
	assert.NotContains(t, out, "counted_twice", "a rerun changes nothing more")
	assert.Equal(t, map[string]int64{"s3://b/x/y STANDARD": 30}, openSizes2480(t), out)
}

// startsAt2496 moves the start of V's entry recorded at each location in
// starts to that time, in the local budget store's ledger file, as a store
// hand-edited to an earlier upload, so a test can tell where a close takes
// effect.
func startsAt2496(t *testing.T, ledger string, starts map[string]time.Time) {
	t.Helper()
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fileBytes(t, ledger), &doc))
	var entries []map[string]any
	require.NoError(t, json.Unmarshal(doc["entries"], &entries))
	moved := 0
	for _, e := range entries {
		loc, _ := e["location"].(string)
		at, ok := starts[loc]
		if !ok || e["upload_id"] != "V" {
			continue
		}
		e["start"], e["accrue_from"] = at.Format(time.RFC3339Nano), at.Format(time.RFC3339Nano)
		moved++
	}
	require.Equal(t, len(starts), moved, "one entry of V at each location")
	raw, err := json.Marshal(entries)
	require.NoError(t, err)
	doc["entries"] = raw
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ledger, data, 0o600))
	require.Len(t, accrualEntryOf(t, "V"), len(starts), "the store reads back")
}

// TestBudgetReconcile_ACountedTwiceCloseOfMoreThanIsCountedIsBookedAtTheSnapshot
// pins the other side of #2496 review's back-dating: entries at both, and
// one of the files deleted since. The entry at x/y counted the two files,
// and the entry at x//y counts the one left, so the entry at x/y counted
// more than is counted there, which was deleted. Round 2: of its close,
// what x//y counts is a duplicate's, which books no early deletion, and
// the rest an ordinary close, which does, both at the snapshot; before, the
// whole was one ordinary close, which booked the early deletion of the
// file still stored too. The report says why.
func TestBudgetReconcile_ACountedTwiceCloseOfMoreThanIsCountedIsBookedAtTheSnapshot(t *testing.T) {
	reconcileStore(t)
	ia := s3types.ObjectStorageClassStandardIa
	f := &fakeBuckets{pageSize: 1}
	entriesAtBoth2480(t, f, ia, cargoconfig.StorageClassStandardIA)
	f.objects["b"] = slices.DeleteFunc(f.objects["b"], func(o s3types.Object) bool { return aws.ToString(o.Key) == fileB2136 })

	out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y", "s3://b/x//y"}})
	require.NoError(t, err, out)
	assert.Equal(t, map[string]int64{"s3://b/x//y STANDARD_IA": 10}, openSizes2480(t), "the file left, counted once: %s", out)
	var xy cost.AccrualEntry
	for _, e := range accrualEntryOf(t, "V") {
		if e.Location == "s3://b/x/y" {
			xy = e
		}
	}
	require.Len(t, xy.Closes, 2, out)
	dup, rest := xy.Closes[0], xy.Closes[1]
	if rest.Duplicate {
		dup, rest = rest, dup
	}
	assert.True(t, dup.Duplicate, "what x//y counts is a count made twice: %s", out)
	assert.False(t, dup.Whole)
	assert.Equal(t, [2]int64{10, 1}, [2]int64{dup.StoredBytes, dup.Objects}, "a.txt, which x//y counts")
	assert.False(t, rest.Duplicate, "the rest may have been deleted")
	assert.True(t, rest.Whole)
	assert.True(t, dup.At.Equal(rest.At), "both at the snapshot")
	lines := linesNaming2480(out, []cost.AccrualEntry{xy})
	require.Len(t, lines, 1, out)
	assert.Contains(t, lines[0], "counted_twice")
	assert.Contains(t, lines[0], "closed at the snapshot")
	assert.Contains(t, lines[0], "but it counted more than is counted there, and that may have been deleted: the count made "+
		"twice books no early deletion, and the rest's close is booked as any reconcile close is")
	assert.NotContains(t, lines[0], "none of them was deleted")
	assert.Contains(t, lines[0], "; 20 B in 1 objects of it deleted", "b.txt")
	assert.Contains(t, lines[0], "; early deletion", "the rest of STANDARD_IA's minimum, as for any close")
	assert.NotContains(t, out, "a count made twice's", "nothing is dated but at the snapshot")
}

// TestBudgetReconcile_NewOwnDataAtXXYBesideEntriesAtBoth pins what #2496
// review's nit 2 found, and this PR leaves: entries at both, and data of V's
// own at x//y that appeared since the second entry was opened. The entries
// at x//y count less than what is listed there, so they don't stand for
// the files, which stay counted at x/y, and the entry at x//y is cut to the
// new data. Its cut is reported as deleted, which it isn't, but the files
// are counted once, and the totals hold.
func TestBudgetReconcile_NewOwnDataAtXXYBesideEntriesAtBoth(t *testing.T) {
	reconcileStore(t)
	f := &fakeBuckets{pageSize: 1}
	entriesAtBoth2480(t, f, s3types.ObjectStorageClassStandard, cargoconfig.StorageClassStandard)
	f.put("b", ownXXY2480, 5, s3types.ObjectStorageClassStandard, time.Now())
	out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y", "s3://b/x//y"}})
	require.NoError(t, err, out)
	assert.Equal(t, map[string]int64{"s3://b/x/y STANDARD": 30, "s3://b/x//y STANDARD": 5}, openSizes2480(t),
		"35 B counted for 35 B stored: %s", out)
}
