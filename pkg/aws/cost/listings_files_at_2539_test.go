package cost

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestListingRecord_SaysWhereAnUploadsFilesAreCounted pins #2539: the
// listing record keeps where a run counted an upload's files under the
// prefix cleaned (ListingUpload.FilesAt), each run's own, in a format 2
// document, which a release that reads format 1 alone refuses; a record
// that holds none is still format 1. An upload with it is recorded though
// nothing else of it is stored there, so the decision holds while an entry
// of it there stays open. The record read as a run starts says it
// (ReconcileStart.FilesAt).
func TestListingRecord_SaysWhereAnUploadsFilesAreCounted(t *testing.T) {
	t1 := reconcileAt.Add(-48 * time.Hour)
	t2 := reconcileAt.Add(-24 * time.Hour)
	format := func(t *testing.T, records map[string]ListingRecord) int {
		t.Helper()
		data, err := encodeListings(records)
		require.NoError(t, err)
		var d listingsDoc
		require.NoError(t, json.Unmarshal(data, &d))
		back, err := decodeListings(data)
		require.NoError(t, err)
		assert.Equal(t, records, back, "reads back")
		return d.Format
	}

	req := ReconcileRequest{At: t1, Listings: []ReconcileListing{
		listingAt(xxy2496, map[string]ListedUpload{
			"V": {Manifest: true, FilesAt: xy2496},                        // its own data deleted, its files counted at x/y
			"W": {Data: dataIn("STANDARD", 5, 1), FilesAt: "s3://b/x//y"}, // not another location
			"X": {Manifest: true},                                         // nothing stored
			"Y": {Data: dataIn("STANDARD", 5, 1), Manifest: true},
		}),
		listingAt(xy2496, map[string]ListedUpload{"V": {Data: dataIn("STANDARD", 30, 2)}}),
	}}
	seen := listingsOf(req, ReconcileReport{})
	require.Len(t, seen, 2)
	assert.Equal(t, listingSeen{location: xxy2496, at: t1, uploads: []string{"V", "W", "Y"}, filesAt: map[string]string{"V": xy2496}}, seen[0])
	assert.Equal(t, listingSeen{location: xy2496, at: t1, uploads: []string{"V"}}, seen[1])

	first, n := mergeListings(nil, seen)
	require.Equal(t, 2, n)
	assert.Equal(t, []ListingUpload{{Upload: "V", FirstListedAt: t1, FilesAt: xy2496}, {Upload: "W", FirstListedAt: t1},
		{Upload: "Y", FirstListedAt: t1}}, first[xxy2496].Uploads)
	assert.Equal(t, 2, format(t, first))
	assert.Equal(t, xy2496, ReconcileStart{listed: first}.FilesAt(xxy2496, "V"))
	assert.Empty(t, ReconcileStart{listed: first}.FilesAt(xxy2496, "Y"))
	assert.Empty(t, ReconcileStart{listed: first}.FilesAt(xy2496, "V"))
	assert.Empty(t, ReconcileStart{}.FilesAt(xxy2496, "V"), "no record")

	// The next run decides again: it keeps V's times, and drops FilesAt
	// where it counts the files at x//y now.
	req.At, req.Listings[0].Uploads["V"] = t2, ListedUpload{Manifest: true, Data: dataIn("STANDARD", 30, 2)}
	second, n := mergeListings(first, listingsOf(req, ReconcileReport{}))
	require.Equal(t, 2, n)
	assert.Equal(t, ListingUpload{Upload: "V", FirstListedAt: t1}, second[xxy2496].Uploads[0])
	assert.Equal(t, 1, format(t, second), "a record with no FilesAt is format 1, which v0.53.0 reads")

	for name, doc := range map[string]string{
		"format 1":            `{"format": 1, "listings": [{"location": "s3://b/x//y", "at": "2027-01-01T00:00:00Z", "uploads": [{"upload": "V", "first_listed_at": "2027-01-01T00:00:00Z", "files_at": "s3://b/x/y"}]}]}`,
		"not in form":         `{"format": 2, "listings": [{"location": "s3://b/x//y", "at": "2027-01-01T00:00:00Z", "uploads": [{"upload": "V", "first_listed_at": "2027-01-01T00:00:00Z", "files_at": "s3://b/x/y/"}]}]}`,
		"not a location":      `{"format": 2, "listings": [{"location": "s3://b/x//y", "at": "2027-01-01T00:00:00Z", "uploads": [{"upload": "V", "first_listed_at": "2027-01-01T00:00:00Z", "files_at": "x/y"}]}]}`,
		"the location itself": `{"format": 2, "listings": [{"location": "s3://b/x//y", "at": "2027-01-01T00:00:00Z", "uploads": [{"upload": "V", "first_listed_at": "2027-01-01T00:00:00Z", "files_at": "s3://b/x//y"}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeListings([]byte(doc))
			require.Error(t, err)
			assert.NotErrorIs(t, err, errAccrualNewerFormat)
		})
	}
}

// TestPlanReconcile_AnUploadsOwnDataAtXXYDeletedIsGone pins #2539 in the
// planner: x//y's listing holds V's manifest alone, as its files under x/y
// are counted there (ListedUpload.FilesAt), so V's entry at x//y, of its own
// data there, is closed as gone, with its early deletion, not left as
// manifest_only, whose manifest says its data may be elsewhere. A listing
// that can't count V is still manifest_only.
func TestPlanReconcile_AnUploadsOwnDataAtXXYDeletedIsGone(t *testing.T) {
	snap := reconcileAt
	g := entry2496("G", xxy2496, config.StorageClassStandardIA, 30*gib, 2, snap.AddDate(0, 0, -20), false)
	g.Origin, g.RawBytes = AccrualReconciled, 0 // --adopt opened it, for copies of the files
	for _, tc := range []struct {
		name string
		u    ListedUpload
		want ReconcileCode
	}{
		{"its files counted at x/y", ListedUpload{Manifest: true, FilesAt: xy2496}, ReconcileGone},
		{"its files counted at x/y, with a partial manifest", ListedUpload{Manifest: true, Other: 1, FilesAt: xy2496}, ReconcileGone},
		{"nothing says where its files are", ListedUpload{Manifest: true}, ReconcileManifestOnly},
		{"unmeasured", ListedUpload{Manifest: true, FilesAt: xy2496, Unmeasured: "it can't be counted"}, ReconcileManifestOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, rep := planOf(t, ReconcileRequest{Project: "p", At: snap, Listings: []ReconcileListing{
				listingAt(xxy2496, map[string]ListedUpload{"V": tc.u})}}, g)
			require.NoError(t, out.Validate())
			if tc.want == ReconcileManifestOnly {
				assert.Empty(t, rep.Changes)
				assert.Equal(t, []ReconcileCode{ReconcileManifestOnly}, skipCodes(rep))
				return
			}
			require.Equal(t, []ReconcileCode{tc.want}, codesOf(rep))
			c := rep.Changes[0]
			assert.Contains(t, c.Detail, `its files under "s3://b/x/y" are counted by its entry there`)
			e := entryByID(t, out, "G")
			end, closed := e.ClosedAt()
			require.True(t, closed)
			assert.Equal(t, snap, end.UTC())
			want := earlyDeletion(g, 30*gib, 2, snap).ListCost
			assert.Positive(t, want)
			assert.InDelta(t, want, e.earlyDeletionBooked().ListCost, 1e-9, "the copies were deleted 20 days into STANDARD_IA's 30")
		})
	}
}
