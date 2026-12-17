package cmd

import (
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		adopt bool                       // the second run's
	}{
		{name: "its own data in STANDARD", class: s3types.ObjectStorageClassStandard, adopt: true},
		{name: "its own data in STANDARD_IA", class: s3types.ObjectStorageClassStandardIa, adopt: true},
		{name: "its own data in STANDARD_IA, the next run without --adopt", class: s3types.ObjectStorageClassStandardIa},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", ownXXY2480, 5, tc.class, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, "")
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
			require.NoError(t, err, out)
			require.Equal(t, "s3://b/x/y", entryV2136(t).Location, out)
			out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: true, project: "p", locations: both})
			require.NoError(t, err, out)
			want := map[string]int64{"s3://b/x/y STANDARD": 30, "s3://b/x//y " + string(tc.class): 5}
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
