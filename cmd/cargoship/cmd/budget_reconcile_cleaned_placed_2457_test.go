package cmd

import (
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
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
// listing of x//y holds V's manifest alone. An entry recorded at x//y, as
// one from v0.52.0 on is, still counts them there.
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
			assert.NotContains(t, out, "untracked", "V's entry stands for its files")
			assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
			e := entryV2136(t)
			assert.Equal(t, tc.at, e.Location)
			assert.Empty(t, e.Closes)
		})
	}
}

// TestLeaveCleanedCounted_WhereTheEntryIs pins which listing keeps what the
// listing of x//y counted of V under x/y (#2457): x/y's, when an open entry
// of V is recorded there and none at x//y, and otherwise x//y's (#2110).
func TestLeaveCleanedCounted_WhereTheEntryIs(t *testing.T) {
	std := string(s3types.ObjectStorageClassStandard)
	files := map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}
	counted := cleanedCounts{"V": {Data: files}}
	for _, tc := range []struct {
		name        string
		open        map[string]map[string]bool
		atXY, atXXY *cost.ListedUpload // what each listing holds of V after, nil for none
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			listings := []cost.ReconcileListing{
				{Location: "s3://b/x//y", Uploads: map[string]cost.ListedUpload{"V": {Manifest: true, Data: files}}},
				{Location: "s3://b/x/y", Uploads: map[string]cost.ListedUpload{"V": {Data: files}}},
			}
			leaveCleanedCounted(listings, []cleanedCounts{counted, nil}, tc.open)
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
