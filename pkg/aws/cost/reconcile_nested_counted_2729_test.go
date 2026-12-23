package cost

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// The #2729 tests: upload A is at s3://b/nest, and upload B is stored
// inside A's root, at nest/uploads/A/nested. B's chunk, 200 B, was written
// on 02-18, and B's entry recorded on 02-20. A run with --apply on 02-19,
// while B had no entry, counted B's chunk in A's entry (300 B in 2 objects),
// and the listing record keeps that measure (ListingMeasure). This build's
// listing of A's location now leaves B's chunk out (ListedUpload.Nested).
const (
	nest2729   = "s3://b/nest"
	nested2729 = "s3://b/nest/uploads/A/nested"
)

// on2729 is day d of February 2027.
func on2729(d int) time.Time { return day(2027, 2, d) }

// chunk2729 is B's chunk as a listing finds it, written at written.
func chunk2729(written time.Time) string {
	return ObjectIdentity("nest/uploads/A/nested/uploads/B/shard-0/chunk-0.tar.zst", `"e1"`, 200, written)
}

// outer2729 is A's entry in class, recorded on 02-15 with own bytes in own
// objects, measured at at to measured in objects (a reconcile's
// correction).
func outer2729(id string, class config.StorageClass, own, ownObjects int64, at time.Time, measured, objects int64) AccrualEntry {
	a := testEntry(id, "p", class, own, ownObjects, on2729(15))
	a.UploadID, a.Location, a.StoredBytes, a.MinDays = "A", nest2729, own, pricingfallback.MinStorageDays(class)
	a.Closes = []AccrualClose{{ID: id + "-measured", At: at, RemainingBytes: measured, RemainingObjects: objects, Reason: CloseReconcile}}
	return a
}

// inner2729 is B's entry, recorded on 02-20.
func inner2729() AccrualEntry {
	ia := config.StorageClassStandardIA
	b := testEntry("B", "q", ia, 200, 1, on2729(20))
	b.UploadID, b.Location, b.StoredBytes, b.MinDays = "B", nested2729, 200, pricingfallback.MinStorageDays(ia)
	return b
}

// listings2729 is the listing of A's location, A's own data there, and
// those of B's objects in Nested, and the listing of B's location.
func listings2729(own map[string]ListedClass, nested ...ListedNested) []ReconcileListing {
	a := ListedUpload{Data: datedAt(own, on2729(15), on2729(15)), Manifest: true, Newest: on2729(15), Nested: nested}
	nest := listingAt(nest2729, map[string]ListedUpload{"A": a})
	if len(own) == 0 {
		nest = listingAt(nest2729, map[string]ListedUpload{})
		nest.Nested = map[string][]ListedNested{"A": nested}
	}
	return []ReconcileListing{nest, listingAt(nested2729, map[string]ListedUpload{"B": {
		Data: datedAt(dataIn(string(config.StorageClassStandardIA), 200, 1), on2729(18), on2729(18)), Manifest: true, Newest: on2729(20)}})}
}

// recordOf2729 is the listing record of A's location with ms.
func recordOf2729(ms ...ListingMeasure) map[string]ListingRecord {
	return map[string]ListingRecord{nest2729: {Location: nest2729, At: on2729(19),
		Uploads: []ListingUpload{{Upload: "A", FirstListedAt: on2729(16)}}, Measured: ms}}
}

// chunkOfB is B's chunk in Nested, as listed.
func chunkOfB(class string, object string) ListedNested {
	return ListedNested{Upload: "B", Location: nested2729, Class: class, Bytes: 200, Object: object}
}

// changesOfA is rep's changes of upload A.
func changesOfA(rep ReconcileReport) []ReconcileChange {
	var out []ReconcileChange
	for _, c := range rep.Changes {
		if c.UploadID == "A" {
			out = append(out, c)
		}
	}
	return out
}

// TestPlanReconcile_ANestedUploadsObjectsARecordedMeasureCountedAreACountMadeTwice
// pins #2729: where the listing record proves A's entry counted B's chunk,
// the cut by it is a count made twice, closed as a duplicate's, with no
// early deletion, and nothing deleted.
func TestPlanReconcile_ANestedUploadsObjectsARecordedMeasureCountedAreACountMadeTwice(t *testing.T) {
	ia := config.StorageClassStandardIA
	a := outer2729("a", ia, 100, 1, on2729(19), 300, 2)
	req := ReconcileRequest{Project: "p", At: day(2027, 3, 1),
		Listings: listings2729(dataIn(string(ia), 100, 1), chunkOfB(string(ia), chunk2729(on2729(18))))}
	req.listed = recordOf2729(ListingMeasure{Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 1,
		Nested: []string{chunk2729(on2729(18))}})
	out, rep := planOf(t, req, a, inner2729())
	require.NoError(t, out.Validate())
	changes := changesOfA(rep)
	require.Len(t, changes, 1, "%v", codesOf(rep))
	c := changes[0]
	assert.Equal(t, ReconcileNestedCounted, c.Code, c.Detail)
	assert.Equal(t, [4]int64{300, 2, 100, 1}, [4]int64{c.FromBytes, c.FromObjects, c.ToBytes, c.ToObjects})
	assert.Zero(t, c.DeletedBytes, "nothing was deleted")
	assert.Zero(t, c.DeletedObjects)
	assert.Zero(t, c.EarlyDeletion.ListCost, "no early deletion")
	assert.Contains(t, c.Detail, `upload "B" stores 1 objects (200 B) in its class inside its upload's root, which their entries count`)
	assert.Contains(t, c.Detail, `the listing of "s3://b/nest" by a run with --apply at 2027-02-19T00:00:00Z counted them in this entry`)
	closes := out.Entries[0].Closes
	require.Len(t, closes, 2)
	assert.True(t, closes[1].Duplicate, "closed as a duplicate's")
	assert.Equal(t, [4]int64{200, 1, 100, 1}, [4]int64{closes[1].StoredBytes, closes[1].Objects, closes[1].RemainingBytes, closes[1].RemainingObjects})
	_, charges := out.Entries[0].timeline()
	assert.Empty(t, charges, "no early deletion is booked")
}

// TestPlanReconcile_ANestedCutTheRecordDoesntProveIsBookedDeleted pins that
// the cut is a count made twice only where the record proves it (#2729):
// otherwise it is booked as deleted, with its early deletion, once, which
// errs high, as before.
func TestPlanReconcile_ANestedCutTheRecordDoesntProveIsBookedDeleted(t *testing.T) {
	ia := string(config.StorageClassStandardIA)
	chunk := chunk2729(on2729(18))
	measure := ListingMeasure{Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}}
	for _, tc := range []struct {
		name   string
		record map[string]ListingRecord
		object string
		at     time.Time // the entry's correction
	}{
		{name: "no listing record", object: chunk, at: on2729(19)},
		{name: "a record of another location", object: chunk, at: on2729(19), record: map[string]ListingRecord{nested2729: {
			Location: nested2729, At: on2729(19), Measured: []ListingMeasure{measure}}}},
		{name: "a measure of another entry", object: chunk, at: on2729(19), record: recordOf2729(ListingMeasure{Entry: "other",
			At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}})},
		{name: "a measure of another size", object: chunk, at: on2729(19), record: recordOf2729(ListingMeasure{Entry: "a",
			At: on2729(19), Bytes: 250, Objects: 2, Closes: 1, Nested: []string{chunk}})},
		{name: "a close dated after the measure", object: chunk, at: on2729(19), record: recordOf2729(ListingMeasure{Entry: "a",
			At: on2729(17), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}})},
		{name: "a close since the measure, dated before it", object: chunk, at: on2729(19), record: recordOf2729(ListingMeasure{
			Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 0, Nested: []string{chunk}})},
		{name: "the chunk written again since", object: chunk2729(on2729(21)), at: on2729(19), record: recordOf2729(measure)},
		{name: "a measure of other objects", object: chunk, at: on2729(19), record: recordOf2729(ListingMeasure{Entry: "a",
			At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk2729(on2729(17))}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := outer2729("a", config.StorageClassStandardIA, 100, 1, tc.at, 300, 2)
			req := ReconcileRequest{Project: "p", At: day(2027, 3, 1), Listings: listings2729(dataIn(ia, 100, 1), chunkOfB(ia, tc.object))}
			req.listed = tc.record
			out, rep := planOf(t, req, a, inner2729())
			require.NoError(t, out.Validate())
			changes := changesOfA(rep)
			require.Len(t, changes, 1, "%v", codesOf(rep))
			c := changes[0]
			assert.Equal(t, ReconcileResized, c.Code, c.Detail)
			assert.Equal(t, [2]int64{200, 1}, [2]int64{c.DeletedBytes, c.DeletedObjects}, "booked as deleted")
			assert.Positive(t, c.EarlyDeletion.ListCost, "with its early deletion, which errs high where A's entry counted it")
			assert.Contains(t, c.Detail, "the cut by them is booked as deleted, with its early deletion, once, which errs high")
		})
	}
}

// TestPlanReconcile_ANestedCountMadeTwiceOnEveryPath pins that a share the
// record proves A's entry counted is closed as a duplicate's on each path
// that cuts or closes it (#2729), and the rest is judged as before: a
// deletion of A's own beside it is booked deleted, with its early deletion;
// an entry with none of A's own left is closed as gone; one whose class
// holds none of A's own now is closed as class_closed; and one that counts
// only B's objects is closed whole, as a duplicate's.
func TestPlanReconcile_ANestedCountMadeTwiceOnEveryPath(t *testing.T) {
	ia, gir, std := string(config.StorageClassStandardIA), string(config.StorageClassGlacierIR), string(config.StorageClassStandard)
	chunk := chunk2729(on2729(18))
	manifest := ObjectIdentity("nest/uploads/A/nested/uploads/B/manifest.json.gz", `"e2"`, 20, on2729(18))
	for _, tc := range []struct {
		name    string
		entry   AccrualEntry
		measure ListingMeasure
		own     map[string]ListedClass
		nested  []ListedNested
		codes   []ReconcileCode
		from    [2]int64 // what the second change finds the entry counts
		deleted [2]int64 // what it books deleted, where it is resized
	}{
		{
			name:    "a deletion of A's own beside it",
			entry:   outer2729("a", config.StorageClassStandardIA, 200, 2, on2729(19), 400, 3),
			measure: ListingMeasure{Entry: "a", At: on2729(19), Bytes: 400, Objects: 3, Closes: 1, Nested: []string{chunk}},
			own:     dataIn(ia, 100, 1), nested: []ListedNested{chunkOfB(ia, chunk)},
			codes: []ReconcileCode{ReconcileNestedCounted, ReconcileResized}, from: [2]int64{200, 2}, deleted: [2]int64{100, 1},
		},
		{
			name:    "none of A's own left",
			entry:   outer2729("a", config.StorageClassStandardIA, 100, 1, on2729(19), 300, 2),
			measure: ListingMeasure{Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}},
			nested:  []ListedNested{chunkOfB(ia, chunk)},
			codes:   []ReconcileCode{ReconcileNestedCounted, ReconcileGone}, from: [2]int64{100, 1},
		},
		{
			name:    "A's own moved to another class",
			entry:   outer2729("a", config.StorageClassStandardIA, 100, 1, on2729(19), 300, 2),
			measure: ListingMeasure{Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}},
			own:     dataIn(gir, 100, 1), nested: []ListedNested{chunkOfB(ia, chunk)},
			codes: []ReconcileCode{ReconcileNestedCounted, ReconcileClassClosed, ReconcileClassOpened}, from: [2]int64{100, 1},
		},
		{
			name:    "an entry of only B's manifest",
			entry:   outer2729("s", config.StorageClassStandard, 20, 1, on2729(19), 20, 1),
			measure: ListingMeasure{Entry: "s", At: on2729(19), Bytes: 20, Objects: 1, Closes: 1, Nested: []string{manifest}},
			own:     dataIn(gir, 100, 1),
			nested:  []ListedNested{{Upload: "B", Location: nested2729, Class: std, Bytes: 20, Object: manifest}},
			codes:   []ReconcileCode{ReconcileNestedCounted, ReconcileClassOpened},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := ReconcileRequest{Project: "p", At: day(2027, 3, 1), Listings: listings2729(tc.own, tc.nested...)}
			req.listed = recordOf2729(tc.measure)
			out, rep := planOf(t, req, tc.entry, inner2729())
			require.NoError(t, out.Validate())
			changes := changesOfA(rep)
			var codes []ReconcileCode
			for _, c := range changes {
				codes = append(codes, c.Code)
			}
			require.Equal(t, tc.codes, codes, "%+v", changes)
			dup := changes[0]
			assert.Zero(t, dup.DeletedBytes, dup.Detail)
			assert.Zero(t, dup.EarlyDeletion.ListCost, "no early deletion for B's share")
			e := out.Entries[0]
			assert.True(t, e.Closes[1].Duplicate)
			if len(changes) > 1 && changes[1].Code != ReconcileClassOpened {
				rest := changes[1]
				if rest.Code == ReconcileResized {
					assert.Equal(t, tc.deleted, [2]int64{rest.DeletedBytes, rest.DeletedObjects}, rest.Detail)
				}
				assert.Equal(t, tc.from, [2]int64{rest.FromBytes, rest.FromObjects}, "the rest, past B's share: %s", rest.Detail)
				assert.Positive(t, rest.EarlyDeletion.ListCost, "A's own share books its early deletion: %s", rest.Detail)
				assert.NotContains(t, rest.Detail, `upload "B" stores`, "B's share isn't the rest's to name")
			}
			if tc.entry.ID == "s" {
				_, closed := e.ClosedAt()
				assert.True(t, closed, "closed whole, as a duplicate's")
				assert.True(t, e.Closes[1].Whole)
			}
		})
	}
}

// TestListingsOf_AMeasureOfANestedUploadsObjectsIsRecordedAndCarried pins
// what a run records of #2729's measures: one for each entry whose open size
// is what its listing measured of its class, where that counted objects
// under a nested upload's root (Within), with them; the record's measure
// carried by a run that leaves the entry so; and none once a run measures
// the entry with none of them.
func TestListingsOf_AMeasureOfANestedUploadsObjectsIsRecordedAndCarried(t *testing.T) {
	ia := config.StorageClassStandardIA
	chunk := chunk2729(on2729(18))
	within := []ListedNested{chunkOfB(string(ia), chunk)}
	listedA := func(u ListedUpload) []ReconcileListing {
		return []ReconcileListing{listingAt(nest2729, map[string]ListedUpload{"A": u})}
	}
	measuredAt := func(t *testing.T, req ReconcileRequest, entries ...AccrualEntry) (AccrualLedger, []ListingMeasure) {
		t.Helper()
		out, rep := planOf(t, req, entries...)
		require.NoError(t, out.Validate())
		seen := listingsOf(req, rep)
		require.Len(t, seen, 1)
		merged, n := mergeListings(req.listed, seen)
		require.Equal(t, 1, n)
		return out, merged[nest2729].Measured
	}

	// 02-19: B has no entry; A's entry is raised to count B's chunk.
	a := testEntry("a", "p", ia, 100, 1, on2729(15))
	a.UploadID, a.Location, a.StoredBytes, a.MinDays = "A", nest2729, 100, pricingfallback.MinStorageDays(ia)
	counted := ListedUpload{Data: datedAt(dataIn(string(ia), 300, 2), on2729(15), on2729(18)), Manifest: true, Newest: on2729(18),
		Within: within}
	req := ReconcileRequest{Project: "p", At: on2729(19), Listings: listedA(counted)}
	out, ms := measuredAt(t, req, a)
	want := []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}}}
	require.Equal(t, want, ms)
	record := recordOf2729(ms...)

	// 02-20: S3 can't count A's data whole; A's entry is left as it is, and
	// its measure carried.
	unmeasured := ListedUpload{Manifest: true, Unmeasured: "held"}
	req = ReconcileRequest{Project: "p", At: on2729(20), Listings: listedA(unmeasured)}
	req.listed = record
	_, ms = measuredAt(t, req, out.Entries...)
	assert.Equal(t, want, ms, "carried while the entry is left so")

	// A run of another project leaves it so too.
	req = ReconcileRequest{Project: "q", At: on2729(20), Listings: listedA(counted)}
	req.listed = record
	_, ms = measuredAt(t, req, out.Entries...)
	assert.Equal(t, []ListingMeasure{{Entry: "a", At: on2729(20), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}}}, ms,
		"measured again, as listed")

	// 02-21: B's chunk is deleted, before B recorded an entry: A's entry is
	// cut, and measured with none of B's objects, so nothing is recorded.
	gone := ListedUpload{Data: datedAt(dataIn(string(ia), 100, 1), on2729(15), on2729(15)), Manifest: true, Newest: on2729(15)}
	req = ReconcileRequest{Project: "p", At: on2729(21), Listings: listedA(gone)}
	req.listed = record
	_, ms = measuredAt(t, req, out.Entries...)
	assert.Empty(t, ms, "a measure with none of them is no measure to keep")

	// A measure isn't carried once the entry's size isn't the measure's.
	cut := out.Entries[0]
	cut.Closes = append(cut.Closes, AccrualClose{ID: "cut", At: on2729(20), StoredBytes: 50, Objects: 0, RemainingBytes: 250,
		RemainingObjects: 2, Reason: CloseReconcile})
	req = ReconcileRequest{Project: "p", At: on2729(21), Listings: listedA(unmeasured)}
	req.listed = record
	_, ms = measuredAt(t, req, cut)
	assert.Empty(t, ms, "not carried for an entry that changed since")
}

// TestListingRecord_AMeasureIsReadAsWritten pins the record's document for
// #2729's measures: one round-trips, in format 1 where no upload holds
// FilesAt, since a release that drops the field errs high; and a measure
// out of form is refused, as corrupt.
func TestListingRecord_AMeasureIsReadAsWritten(t *testing.T) {
	chunk := chunk2729(on2729(18))
	ok := ListingMeasure{Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}}
	data, err := encodeListings(recordOf2729(ok))
	require.NoError(t, err)
	var probe struct {
		Format int `json:"format"`
	}
	require.NoError(t, json.Unmarshal(data, &probe))
	assert.Equal(t, 1, probe.Format, "a release before v0.55.0 reads it, and drops the measure, which errs high")
	got, err := decodeListings(data)
	require.NoError(t, err)
	assert.Equal(t, recordOf2729(ok), got)
	// The #2768 review: a measure of objects beside the upload's files/
	// under the prefix cleaned, alone or with nested ones.
	for _, m := range []ListingMeasure{
		{Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Beside: []string{chunk}},
		{Entry: "a", At: on2729(19), Bytes: 300, Objects: 2, Closes: 1, Nested: []string{chunk}, Beside: []string{chunk2729(on2729(17))}},
	} {
		data, err := encodeListings(recordOf2729(m))
		require.NoError(t, err)
		got, err := decodeListings(data)
		require.NoError(t, err)
		assert.Equal(t, recordOf2729(m), got)
	}

	for _, tc := range []struct {
		name string
		ms   []ListingMeasure
	}{
		{"no entry", []ListingMeasure{{At: on2729(19), Bytes: 1, Objects: 1, Nested: []string{chunk}}}},
		{"no time", []ListingMeasure{{Entry: "a", Bytes: 1, Objects: 1, Nested: []string{chunk}}}},
		{"after the listing", []ListingMeasure{{Entry: "a", At: on2729(20), Bytes: 1, Objects: 1, Nested: []string{chunk}}}},
		{"no objects counted", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 1, Objects: 1}}},
		{"an empty object", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 1, Objects: 1, Nested: []string{""}}}},
		{"objects unsorted", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 2, Objects: 2, Nested: []string{"b", "a"}}}},
		{"more objects than it counts", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 2, Objects: 1, Nested: []string{"a", "b"}}}},
		{"a negative size", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: -1, Objects: 1, Nested: []string{chunk}}}},
		{"a negative count of closes", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 1, Objects: 1, Closes: -1, Nested: []string{chunk}}}},
		{"an empty object beside files/", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 1, Objects: 1, Beside: []string{""}}}},
		{"objects beside files/ unsorted", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 2, Objects: 2, Beside: []string{"b", "a"}}}},
		{"more objects nested and beside files/ than it counts", []ListingMeasure{{Entry: "a", At: on2729(19), Bytes: 2, Objects: 1,
			Nested: []string{"a"}, Beside: []string{"b"}}}},
		{"entries unsorted", []ListingMeasure{{Entry: "b", At: on2729(19), Bytes: 1, Objects: 1, Nested: []string{chunk}},
			{Entry: "a", At: on2729(19), Bytes: 1, Objects: 1, Nested: []string{chunk}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := encodeListings(recordOf2729(tc.ms...))
			require.NoError(t, err)
			_, err = decodeListings(data)
			assert.Error(t, err)
		})
	}
}
