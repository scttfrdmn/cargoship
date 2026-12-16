package cmd

import (
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestBudgetReconcile_AnEntryPlacedAtTheCleanedPrefixIsTheUploadsOwn pins
// #2457. V, a direct upload before #2052 to s3://b/x//y, stored its manifest
// there and its files under x/y, and its entry, recorded before v0.52.0,
// has no location. A run that lists x/y but not x//y places the entry at
// x/y, where its files are. A later run lists both. The listing of x//y
// counts V's files under x/y, and #2442 took them out of x/y's listing so
// they were counted once. The entry at x/y then found none of V there, and
// the report called it a replica stored under x//y, "not under x/y", though
// its files are there. The files are now left counted where the entry is
// recorded, so it agrees with the listing, as V's own entry, and the
// listing of x//y holds V's manifest and whatever else it counted there.
// An entry recorded at x//y, as one from v0.52.0 on is, still counts them
// there. Nothing is untracked: no Untracked section, which on main listed
// V's files under x//y as a replica's data (the #2474 review, Nit 3).
func TestBudgetReconcile_AnEntryPlacedAtTheCleanedPrefixIsTheUploadsOwn(t *testing.T) {
	both := []string{"s3://b/x/y", "s3://b/x//y"}
	for _, tc := range []struct {
		name     string
		recorded string // V's entry's location, "" for one recorded before v0.52.0
		first    []string
		adopt    bool
		at       string // where V's entry is once the runs are done
	}{
		{name: "placed at x/y", first: []string{"s3://b/x/y"}, at: "s3://b/x/y"},
		{name: "placed at x/y, with --adopt", first: []string{"s3://b/x/y"}, adopt: true, at: "s3://b/x/y"},
		{name: "placed by a run that lists both", first: both, at: "s3://b/x//y"},
		{name: "recorded at x//y", recorded: "s3://b/x//y", first: both, adopt: true, at: "s3://b/x//y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, tc.recorded)

			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: tc.first})
			require.NoError(t, err, out)
			out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: tc.adopt, project: "p", locations: both})
			require.NoError(t, err, out)
			assert.NotContains(t, out, "replica", "V's entry is where its files are")
			assert.NotRegexp(t, `(?i)untracked`, out, "V's entry stands for its files: no Untracked section, nor an untracked line")
			assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
			e := entryV2136(t)
			assert.Equal(t, tc.at, e.Location)
			assert.Empty(t, e.Closes)
		})
	}
}

// TestBudgetReconcile_EntriesAtBothCountTheFilesOnce pins the entries-at-both
// case of #2457's rule end to end (the #2474 review, Nit 3): V's entry placed
// at x/y by a run that listed it alone, and a second entry of V at x//y, as
// main's --adopt opened before #2442. With an open entry at x//y, the files
// are counted there, as #2442 counts them, and the entry at x/y, which then
// holds none of V, is closed as gone: one entry counts them. Left counted
// at x/y too, both entries stayed open, and counted them twice.
func TestBudgetReconcile_EntriesAtBothCountTheFilesOnce(t *testing.T) {
	reconcileStore(t)
	at := time.Now().Add(-48 * time.Hour)
	f := &fakeBuckets{pageSize: 1}
	f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
	f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
	storeManifest2095(t, f, ownV2136, manifestV2136())
	recordV2136(t, "")
	out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
	require.NoError(t, err, out)
	require.Equal(t, "s3://b/x/y", entryV2136(t).Location, out)
	recordV2136(t, "s3://b/x//y")
	require.Len(t, accrualEntryOf(t, "V"), 2, "V has an entry at each location")

	out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y", "s3://b/x//y"}})
	require.NoError(t, err, out)
	var open []string
	for _, e := range accrualEntryOf(t, "V") {
		if _, closed := e.ClosedAt(); !closed {
			open = append(open, e.Location)
		}
	}
	assert.Equal(t, []string{"s3://b/x//y"}, open, "one open entry counts V's files: %s", out)
}

// TestLeaveCleanedCounted_WhereTheEntryIs pins which listing keeps what the
// listing of x//y counted of V under x/y (#2457): x/y's, when an open entry
// of V is recorded there and none at x//y, and otherwise x//y's (#2110).
func TestLeaveCleanedCounted_WhereTheEntryIs(t *testing.T) {
	std := string(s3types.ObjectStorageClassStandard)
	files := map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}
	counted := cleanedCounts{"V": {Data: files}}
	// With each object's size listed (#2275): V's two files, and one object
	// of V's own under x//y, of 7 B.
	smallFiles := map[string]cost.ListedSmall{std: {Objects: 2, Bytes: 30, Small: pricingfallback.SmallObjectsOf(10, 20)}}
	for _, tc := range []struct {
		name        string
		open        map[string]map[string]bool
		atXY, atXXY *cost.ListedUpload // what each listing holds of V after, nil for none
		// xxy and xy are V as each listing holds it before, and counts what
		// x//y's counted of it under x/y; as above when unset.
		xxy, xy *cost.ListedUpload
		counts  cleanedCounts
	}{
		{name: "an entry at x/y alone", open: map[string]map[string]bool{"s3://b/x/y": {"V": true}},
			atXY: &cost.ListedUpload{Data: files}, atXXY: &cost.ListedUpload{Manifest: true}},
		{name: "no entry recorded at either", atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		{name: "an entry at x//y", open: map[string]map[string]bool{"s3://b/x//y": {"V": true}},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		{name: "entries at both", open: map[string]map[string]bool{"s3://b/x/y": {"V": true}, "s3://b/x//y": {"V": true}},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		{name: "another upload's entry at x/y", open: map[string]map[string]bool{"s3://b/x/y": {"W": true}},
			atXXY: &cost.ListedUpload{Manifest: true, Data: files}},
		// The #2474 review, Nit 3: what is counted comes off x//y's Small
		// too, class by class, so what is left there counts its own 7 B.
		{name: "an entry at x/y alone, the sizes listed", open: map[string]map[string]bool{"s3://b/x/y": {"V": true}},
			xxy: &cost.ListedUpload{Manifest: true, Data: map[string]cost.ListedClass{std: {Bytes: 37, Objects: 3}},
				Small: map[string]cost.ListedSmall{std: {Objects: 3, Bytes: 37, Small: pricingfallback.SmallObjectsOf(10, 20, 7)}}},
			xy:     &cost.ListedUpload{Data: files, Small: smallFiles},
			counts: cleanedCounts{"V": {Data: files, Small: smallFiles}},
			atXY:   &cost.ListedUpload{Data: files, Small: smallFiles},
			atXXY: &cost.ListedUpload{Manifest: true, Data: map[string]cost.ListedClass{std: {Bytes: 7, Objects: 1}},
				Small: map[string]cost.ListedSmall{std: {Objects: 1, Bytes: 7, Small: pricingfallback.SmallObjectsOf(7)}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xxy, xy, counts := cost.ListedUpload{Manifest: true, Data: files}, cost.ListedUpload{Data: files}, counted
			if tc.xxy != nil {
				xxy, xy, counts = *tc.xxy, *tc.xy, tc.counts
			}
			listings := []cost.ReconcileListing{
				{Location: "s3://b/x//y", Uploads: map[string]cost.ListedUpload{"V": xxy}},
				{Location: "s3://b/x/y", Uploads: map[string]cost.ListedUpload{"V": xy}},
			}
			leaveCleanedCounted(listings, []cleanedCounts{counts, nil}, tc.open)
			for _, want := range []struct {
				l    int
				want *cost.ListedUpload
			}{{0, tc.atXXY}, {1, tc.atXY}} {
				got, held := listings[want.l].Uploads["V"]
				if want.want == nil {
					assert.False(t, held, "%s: %+v", listings[want.l].Location, got)
					continue
				}
				assert.Equal(t, *want.want, got, listings[want.l].Location)
			}
		})
	}
}
