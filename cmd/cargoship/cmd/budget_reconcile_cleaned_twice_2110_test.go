package cmd

import (
	"context"
	"encoding/json"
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
	uploads, _, _, missing, err := listReconcileLocationCounting(ctx, c, bucket, prefix, nil, nil, nil, nil, warn)
	return uploads, missing, err
}

// TestBudgetReconcile_TheCleanedPrefixLeavesOutWhatAnUploadThereCounts pins
// #2110, item 2. V, a direct upload before #2052 to s3://b/x//y, stored its
// manifest under x//y and its files under the prefix cleaned, x/y, and the
// listing of x//y counts them in V's entry (addCleanedFiles, #2095). When the
// run lists x/y too, as a --location, or because an entry is recorded there,
// its listing found V's files again, as data of an upload with no final
// manifest there, and reported them untracked (no_final_manifest), "an
// upload still running, or interrupted", while V's entry counts them. A run
// with --adopt never adopted them (it adopts no data without a final
// manifest), so they weren't counted twice, but the report and --json's
// untracked did count them twice. Now the listing of x/y leaves out what the
// listing of x//y counted, and reports only the rest.
func TestBudgetReconcile_TheCleanedPrefixLeavesOutWhatAnUploadThereCounts(t *testing.T) {
	written := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		// extra is more of V's root under x/y, by key, in bytes.
		extra map[string]int64
		adopt bool
		// untracked is what the run reports untracked of V under x/y, in
		// bytes and objects; zero is nothing.
		untracked [2]int64
		// measured is whether the listing of x//y counts V.
		measured bool
	}{
		{name: "the files of V alone", measured: true},
		{name: "the files of V alone, with --adopt", adopt: true, measured: true},
		// #2696: it may be a file of V that a direct upload from v0.31.0 to
		// v0.43.x stored there, which the manifest doesn't record, and V
		// has no entry at x/y to count it.
		{name: "an object outside files/, which refuses V", extra: map[string]int64{"x/y/uploads/V/other.bin": 5},
			untracked: [2]int64{35, 3}},
		{name: "an object in files/ that isn't a file of V, which refuses V", extra: map[string]int64{"x/y/uploads/V/files/c.txt": 7},
			untracked: [2]int64{37, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, written)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, written)
			for k, n := range tc.extra {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, written)
			}
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, "s3://b/x//y")

			for range 2 {
				out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/x/y"}, apply: true,
					adopt: tc.adopt, jsonOutput: true})
				require.NoError(t, err, out)
				var rep cost.ReconcileReport
				require.NoError(t, json.Unmarshal([]byte(out), &rep), out)
				var got [2]int64
				for _, x := range rep.Untracked {
					require.Equal(t, "V", x.UploadID, out)
					require.Equal(t, "s3://b/x/y", x.Location, "nothing of V is untracked under x//y: %s", out)
					assert.Equal(t, cost.ReconcileNoFinalManifest, x.Code, out)
					got = [2]int64{got[0] + x.Bytes, got[1] + x.Objects}
				}
				assert.Equal(t, tc.untracked, got, "what the run reports untracked of V under x/y: %s", out)
				var listed int64
				for _, l := range rep.Listed {
					if l.Location == "s3://b/x/y" {
						listed = int64(l.Uploads)
					}
				}
				var holds int64 // V, when anything of it under x/y is untracked
				if tc.untracked[1] > 0 {
					holds = 1
				}
				assert.Equal(t, holds, listed, "the uploads the listing of x/y holds: %s", out)
			}
			es := accrualEntryOf(t, "V")
			require.Len(t, es, 1, "no run opens a second entry of V's files")
			assert.Equal(t, "s3://b/x//y", es[0].Location)
			if tc.measured {
				assert.Empty(t, es[0].Closes, "V's entry counts its files under x/y as recorded")
			}
		})
	}
}

// TestBudgetReconcile_ReportsWhatTheCleanedPrefixHoldsOnceInText pins
// #2110, item 2, in the report's words: V's files under x/y aren't named as
// an interrupted upload's there.
func TestBudgetReconcile_ReportsWhatTheCleanedPrefixHoldsOnceInText(t *testing.T) {
	reconcileStore(t)
	written := time.Now().Add(-time.Hour)
	f := &fakeBuckets{pageSize: 1000}
	f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, written)
	f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, written)
	storeManifest2095(t, f, ownV2136, manifestV2136())
	recordV2136(t, "s3://b/x//y")

	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/x//y", "s3://b/x/y"}})
	require.NoError(t, err, out)
	assert.NotContains(t, out, "no_final_manifest", out)
	assert.NotContains(t, out, "Untracked", out)
	assert.Contains(t, out, `"s3://b/x/y": 0 uploads`, out)
}

// TestBudgetReconcile_AnEntryLocatedAtTheCleanedPrefixIsCountedOnce pins
// #2110, item 2, in the ledger (the #2442 review, round 2). An entry recorded
// before v0.52.0 records no location (#1867 shipped with #2052), and a
// reconcile gives it the one listed location that holds its upload: a run
// that listed s3://b/x/y but not s3://b/x//y, by --location or because
// another entry is recorded there, put V's entry at x/y, where its files
// are. A later run with both listed and --adopt then found V again under
// x//y, with its final manifest and its files counted from x/y, and opened
// a second entry of V there, which counted them twice. Now the listing of
// x/y leaves them out, so that run adopts nothing, and V keeps one entry. A
// first run that lists both places it at x//y, the one listing that holds V
// once x/y's leaves its files out.
func TestBudgetReconcile_AnEntryLocatedAtTheCleanedPrefixIsCountedOnce(t *testing.T) {
	both := []string{"s3://b/x//y", "s3://b/x/y"}
	for _, tc := range []struct {
		name   string
		first  []string // what the run that places V's entry lists
		placed string
	}{
		{name: "placed by a run that lists x/y alone", first: []string{"s3://b/x/y"}, placed: "s3://b/x/y"},
		{name: "placed by a run that lists both", first: both, placed: "s3://b/x//y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			written := time.Now().Add(-time.Hour)
			f := &fakeBuckets{pageSize: 1000}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, written)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, written)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, "") // recorded before v0.52.0, with no location

			out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: tc.first, apply: true})
			require.NoError(t, err, out)
			require.Equal(t, tc.placed, entryV2136(t).Location, "where the run places V's entry: %s", out)

			for range 2 {
				out, err = reconcileRun(t, f, reconcileOptions{project: "p", locations: both, apply: true, adopt: true})
				require.NoError(t, err, out)
			}
			es := accrualEntryOf(t, "V")
			require.Len(t, es, 1, "no run opens a second entry of V's files: %s", out)
			assert.Equal(t, tc.placed, es[0].Location)
			assert.Empty(t, es[0].Closes, "V's entry counts its files as recorded: %s", out)
			assert.Equal(t, int64(30), es[0].StoredBytes)
		})
	}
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
		// listed is the listing of x/y listing each object that of x//y
		// counted of V (the #2787 review).
		listed bool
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
		// #2772: a balance's chunk among it (#1473), which what is left
		// holds, where it lists each object counted. It was left whole, so
		// V's files were counted at both.
		{name: "a balance's chunk among it", at: cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 35, Objects: 3}},
			Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 5}}}, listed: true,
			want: &cost.ListedUpload{Data: map[string]cost.ListedClass{std: {Bytes: 5, Objects: 1}},
				Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 5}}}},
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
			leaveCleanedCounted(listings, []cleanedCounts{counts, nil}, nil, nil, func(location, id string) bool {
				return tc.listed && location == "s3://b/x//y" && id == "V"
			})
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
		// listed is the listing there listing each object that of x//y
		// counted of V (the #2787 review).
		listed bool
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
		// A balance's chunk among it (#1473) that what is left can't hold:
		// a class's counts don't tell which of its objects were counted, so
		// what is left could hold none of the chunks Rebalance names (#2442
		// review, Nit 2).
		{name: "a balance's chunk among it, more than what is left", at: cost.ListedUpload{
			Data:      map[string]cost.ListedClass{std: {Bytes: 35, Objects: 3}},
			Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 9}}}, location: "s3://b/x/y", listed: true},
		{name: "two of a balance's chunks among it, one object left", at: cost.ListedUpload{
			Data:      map[string]cost.ListedClass{std: {Bytes: 40, Objects: 3}},
			Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 5}, {ID: 1, Class: std, Bytes: 5}}}, location: "s3://b/x/y",
			listed: true},
		{name: "a balance's chunk among it, none of it left", at: cost.ListedUpload{
			Data:      map[string]cost.ListedClass{std: {Bytes: 30, Objects: 2}},
			Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 5}}}, location: "s3://b/x/y", listed: true},
		// The #2787 review: what is left holds the chunk by class totals,
		// but the listing there didn't list each object counted, as where a
		// file was stored between the two listings, so what is left may be
		// less than what else of V is stored there.
		{name: "a balance's chunk among it, an object counted that it didn't list", at: cost.ListedUpload{
			Data:      map[string]cost.ListedClass{std: {Bytes: 35, Objects: 3}},
			Rebalance: []cost.ListedChunk{{ID: 1, Class: std, Bytes: 5}}}, location: "s3://b/x/y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listings := []cost.ReconcileListing{
				{Location: "s3://b/x//y", Uploads: map[string]cost.ListedUpload{"V": {Manifest: true}}},
				{Location: tc.location, Uploads: map[string]cost.ListedUpload{"V": tc.at}},
			}
			leaveCleanedCounted(listings, []cleanedCounts{counted, nil}, nil, nil, func(string, string) bool { return tc.listed })
			assert.Equal(t, tc.at, listings[1].Uploads["V"])
		})
	}
}

// TestLeaveCleanedCounted_KeepsSmallPerClass pins the #2442 review's Nit 1:
// with each object's size listed (Small, #2275), what is left of V under x/y
// keeps Small for exactly its Data, class by class, as withoutSmall checks.
// Taking the counted files out of Data alone left Small counting them: 35 B
// in 3 objects of STANDARD beside 5 B in 1 object of Data, a class Data
// lacks, or Small with no Data at all.
func TestLeaveCleanedCounted_KeepsSmallPerClass(t *testing.T) {
	written := time.Now().Add(-time.Hour)
	std, ia := s3types.ObjectStorageClassStandard, s3types.ObjectStorageClassStandardIa
	type object struct {
		key   string
		size  int64
		class s3types.ObjectStorageClass
	}
	for _, tc := range []struct {
		name  string
		extra []object                    // more of V's root under x/y
		want  map[string]cost.ListedClass // what is left of V's data there, by class
		// small is, by class, the objects under 128 KB of what is left
		// (Small[class].Small), which the 128 KB minimum bills: the #2442
		// review's round 3, Nit 2, as withoutSmall checks only Objects and
		// Bytes, and a rest whose small objects were zeroed passed.
		small map[string]pricingfallback.SmallObjects
	}{
		{name: "an object beside its files, in their class", extra: []object{{"x/y/uploads/V/other.bin", 5, std}},
			want:  map[string]cost.ListedClass{string(std): {Bytes: 5, Objects: 1}},
			small: map[string]pricingfallback.SmallObjects{string(std): pricingfallback.SmallObjectsOf(5)}},
		{name: "an object in another class", extra: []object{{"x/y/uploads/V/other.bin", 5, ia}},
			want:  map[string]cost.ListedClass{string(ia): {Bytes: 5, Objects: 1}},
			small: map[string]pricingfallback.SmallObjects{string(ia): pricingfallback.SmallObjectsOf(5)}},
		{name: "one in their class and one in another", extra: []object{{"x/y/uploads/V/other.bin", 5, std}, {"x/y/uploads/V/more.bin", 9, ia}},
			want: map[string]cost.ListedClass{string(std): {Bytes: 5, Objects: 1}, string(ia): {Bytes: 9, Objects: 1}},
			small: map[string]pricingfallback.SmallObjects{string(std): pricingfallback.SmallObjectsOf(5),
				string(ia): pricingfallback.SmallObjectsOf(9)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1000}
			f.put("b", fileA2136, 10, std, written)
			f.put("b", fileB2136, 20, std, written)
			for _, o := range tc.extra {
				f.put("b", o.key, o.size, o.class, written)
			}
			storeManifest2095(t, f, ownV2136, manifestV2136())
			var listings []cost.ReconcileListing
			var counted []cleanedCounts
			// #2696: as a run that lists x/y with an entry of V open there,
			// which counts V's objects there beside its files/ when it
			// measures V (holdOwed); with none, they hold V.
			atXY := &besideCleaned{at: "s3://b/x/y", cleaned: "x/y", open: map[string]bool{"V": true}, owed: map[string]cleanedHold{}}
			keys := &listedKeys{ids: atXY.open, keys: map[string]map[string]bool{}}
			for _, prefix := range []string{"x//y", "x/y"} {
				beside, noted := atXY, (*listedKeys)(nil)
				if prefix == "x/y" {
					beside, noted = nil, keys
				}
				uploads, _, counts, missing, err := listReconcileLocationCounting(context.Background(), f, "b", prefix, nil, nil, beside,
					noted, nil)
				require.NoError(t, err)
				require.False(t, missing)
				listings = append(listings, cost.ReconcileListing{Location: cost.UploadLocation("b", prefix), Uploads: uploads})
				counted = append(counted, counts)
			}
			holdOwed(listings[0].Uploads, counted[0], atXY, &listings[1], keys, nil, nil)
			require.NotEmpty(t, counted[0], "the listing of x//y counts V's files under x/y, or the test tests nothing")
			leaveCleanedCounted(listings, counted, nil, nil, nil)
			left, held := withoutSmall(t, listings[1].Uploads)["V"]
			require.True(t, held, "V's other objects there are left")
			got := map[string]cost.ListedClass{}
			for class, d := range left.Data {
				got[class] = cost.ListedClass{Bytes: d.Bytes, Objects: d.Objects}
			}
			assert.Equal(t, tc.want, got, "what is left of V's data under x/y")
			small := map[string]pricingfallback.SmallObjects{}
			for class, s := range listings[1].Uploads["V"].Small {
				small[class] = s.Small
			}
			assert.Equal(t, tc.small, small, "the small objects of what is left of V's data under x/y")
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
