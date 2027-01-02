package cmd

import (
	"context"
	"io"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// listReconcileLocation is listReconcileLocationCounting without the counts,
// for the tests of a listing, which judge what it found; the run takes the
// counts too (#2442 review, Nit 4).
func listReconcileLocation(ctx context.Context, c reconcileClient, bucket, prefix string, warn io.Writer) (map[string]cost.ListedUpload, bool, error) {
	uploads, _, _, missing, err := listReconcileLocationCounting(ctx, c, bucket, prefix, nil, nil, nil, nil, nil, warn)
	return uploads, missing, err
}

// TestLeaveCleanedCounted pins #2110, item 2's rule: what the listing of
// s3://b/x//y counted of V under x/y is taken out of the listing of
// s3://b/x/y, and only that.
func TestLeaveCleanedCounted(t *testing.T) {
	std := string(s3types.ObjectStorageClassStandard)
	ia := string(s3types.ObjectStorageClassStandardIa)
	counted := cleanedCounts{"V": {Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}}}
	// kib127 is a small object's size, just under the 128 KiB S3 bills it at.
	const kib127 = 127 * 1024
	for _, tc := range []struct {
		name string
		at   cost.ListedUpload // V's listing under x/y
		// cleanedAt is the location the listing of V is at.
		cleanedAt string
		// counts is what the listing of x//y counted of V, counted when nil.
		counts cleanedCounts
		want   *cost.ListedUpload // nil is left out
	}{
		{name: "all of it counted", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}}},
		{name: "more of its class", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 35, Objects: 3}}},
			want: &cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 5, Objects: 1}}}},
		{name: "another class", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}, ia: {Bytes: 9, Objects: 1}}},
			want: &cost.ListedUpload{Data: map[string]cost.ListedClass{ia: {Bytes: 9, Objects: 1}}}},
		{name: "a partial manifest beside it", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}, Other: 1},
			want: &cost.ListedUpload{Other: 1}},
		// With its objects' sizes (#2275): no data left, so no Small (#2442
		// review, Nit 1).
		{name: "a partial manifest beside it, its sizes listed", at: cost.ListedUpload{
			Data:  map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}},
			Small: map[string]cost.ListedSmall{std: {Objects: 2, Bytes: 30, Small: pricingfallback.SmallObjectsOf(10, 20)}}, Other: 1},
			want: &cost.ListedUpload{Other: 1}},
		// The #2442 review's round 3, Nit 1: the two files changed between
		// the listings, counted at 1 B each under x//y and listed at 127 KiB
		// each under x/y, beside one object of 5 B. Data's rest is one
		// object of 254 KiB, but what Small then says is left, one small
		// object of 254 KiB, can't be (Validate), so the class keeps no
		// Small, and is priced on its average object size.
		{name: "files that changed between the listings, their sizes listed",
			counts: cleanedCounts{"V": {Data: map[string]cost.ListedClass{std: {Bytes: 2, Objects: 2}},
				Small: map[string]cost.ListedSmall{std: {Objects: 2, Bytes: 2, Small: pricingfallback.SmallObjectsOf(1, 1)}}}},
			at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 2*kib127 + 5, Objects: 3}},
				Small: map[string]cost.ListedSmall{std: {Objects: 3, Bytes: 2*kib127 + 5, Small: pricingfallback.SmallObjectsOf(kib127, kib127, 5)}}},
			want: &cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 2*kib127 + 3, Objects: 1}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listings := []cost.ReconcileListing{
				{Location: "s3://b/x//y", Uploads: map[string]cost.ListedUpload{"V": {Manifest: true}}},
				{Location: "s3://b/x/y", Uploads: map[string]cost.ListedUpload{"V": tc.at}},
			}
			counts := counted
			if tc.counts != nil {
				counts = tc.counts
			}
			leaveCleanedCounted(listings, []cleanedCounts{counts, nil}, sameRoots2793(2, "V"), nil, nil, nil)
			got, held := listings[1].Uploads["V"]
			if tc.want == nil {
				assert.False(t, held, "V is left out of x/y's listing: %+v", got)
				return
			}
			assert.Equal(t, *tc.want, got)
		})
	}
	// Each of these is left as listed.
	for _, tc := range []struct {
		name string
		at   cost.ListedUpload
		// location is the second listing's.
		location string
	}{
		{name: "a final manifest of it there", at: cost.ListedUpload{Manifest: true,
			Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}}, location: "s3://b/x/y"},
		{name: "fewer objects than were counted, changed between the listings",
			at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 1}}}, location: "s3://b/x/y"},
		{name: "fewer bytes than were counted", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 29, Objects: 2}}},
			location: "s3://b/x/y"},
		{name: "as many objects, in other bytes", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 31, Objects: 2}}},
			location: "s3://b/x/y"},
		{name: "none of the class counted", at: cost.ListedUpload{Data: map[string]cost.ListedClass{ia: {Bytes: 30, Objects: 2}}},
			location: "s3://b/x/y"},
		{name: "another bucket's x/y", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}},
			location: "s3://c/x/y"},
		{name: "another prefix", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}}},
			location: "s3://b/x/y/z"},
		// A balance's chunk among it (#1473): a class's counts don't tell
		// which of its objects were counted, so what is left could hold none
		// of the chunks Rebalance names (#2442 review, Nit 2).
		{name: "a balance's chunk among it", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 35, Objects: 3}},
			Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 5}}}, location: "s3://b/x/y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listings := []cost.ReconcileListing{
				{Location: "s3://b/x//y", Uploads: map[string]cost.ListedUpload{"V": {Manifest: true}}},
				{Location: tc.location, Uploads: map[string]cost.ListedUpload{"V": tc.at}},
			}
			leaveCleanedCounted(listings, []cleanedCounts{counted, nil}, sameRoots2793(2, "V"), nil, nil, nil)
			assert.Equal(t, tc.at, listings[1].Uploads["V"])
		})
	}
}

// TestBudgetReconcile_SaysWhyAnUploadAtAPrefixThatCleansToTheRootIsUnmeasured
// pins #2110, item 4. A direct upload before #2052 to s3://b/x/.. stored its
// manifest under x/.. and its files at the bucket root's uploads/V/files/…,
// where nothing tells them from a bucket-root upload's, so no reader takes
// them for V's, and reconcile counts none of them: V's entry is left as
// booked (manifest_only). Its reason said that a direct upload before v0.31.0
// stored its files at <prefix>/<path>, which isn't where these are. Now it
// says where they are, and why they aren't counted. The run counts V once
// either way, with the bucket root listed and --adopt.
func TestBudgetReconcile_SaysWhyAnUploadAtAPrefixThatCleansToTheRootIsUnmeasured(t *testing.T) {
	for _, prefix := range []string{"x/..", "."} {
		t.Run(prefix, func(t *testing.T) {
			reconcileStore(t)
			written := time.Now().Add(-time.Hour)
			f := &fakeBuckets{pageSize: 1000}
			f.put("b", "uploads/V/files/a.txt", 10, s3types.ObjectStorageClassStandard, written)
			f.put("b", "uploads/V/files/b.txt", 20, s3types.ObjectStorageClassStandard, written)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: prefix, SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: "uploads/V/files/a.txt", Size: 10},
					{Path: "/src/b.txt", S3Key: "uploads/V/files/b.txt", Size: 20}}}
			storeManifest2095(t, f, prefix+"/uploads/V/manifest.json.gz", m)
			location := "s3://b/" + prefix
			recordV2136(t, location)

			root := reconcileOptions{project: "p", locations: []string{"s3://b"}}
			adopt, apply := root, root
			adopt.adopt = true
			apply.apply, apply.adopt = true, true
			for _, o := range []reconcileOptions{root, adopt, apply, apply} {
				out, err := reconcileRun(t, f, o)
				require.NoError(t, err, out)
				assert.Contains(t, out, `manifest_only "V"`, out)
				assert.Contains(t, out, `its manifest is stored but nothing else is under "uploads/V/": a direct upload before `+
					`v0.52.0 to a prefix that cleans to the bucket root, as "`+prefix+`" does, stored its files at the bucket root, `+
					`under "s3://b/uploads/V/", where nothing tells them from a bucket-root upload's, so reconcile counts none `+
					`of them, and leaves the entry as booked`, out)
				assert.NotContains(t, out, "before v0.31.0", out)
				// The bucket root's listing finds V's files, with no final
				// manifest there: its reason names V's manifest, at the prefix,
				// and not an upload still running, or interrupted, whose
				// leftovers a cleanup would delete (#2442 review, Important 1).
				assert.Contains(t, out, `no_final_manifest "V" under "s3://b": 30 B in 2 objects: it has no final manifest here, `+
					`but its upload's is stored under "`+location+`/uploads/V/": a direct upload before v0.52.0 to a prefix that `+
					`cleans to the bucket root, as "`+prefix+`" does, stored its files here, under "s3://b/uploads/V/"; these may `+
					`be its only copies, and reconcile neither counts nor adopts them`, out)
				assert.NotContains(t, out, "still running, or interrupted", out)
			}
			es := accrualEntryOf(t, "V")
			require.Len(t, es, 1, "no run opens a second entry of V's files")
			assert.Equal(t, location, es[0].Location)
			assert.Empty(t, es[0].Closes)
			assert.Equal(t, int64(30), es[0].StoredBytes)
		})
	}
}
