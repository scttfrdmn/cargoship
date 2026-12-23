package cmd

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// strayBesideV is how reconcile warns of upload V, under x//y, whose root
// under the prefix cleaned holds key beside its files/ directory, which its
// manifest doesn't record, in no upload root that holds a manifest (#2696),
// and more objects beside files/ its manifest doesn't record, more ("" for
// none), which reconcile doesn't check (the #2764 review, finding 3); and
// inFiles more under files/, neither files the manifest records nor copies
// of them (#2160), "" for none.
func strayBesideV(key, more, inFiles string) string {
	what := "it"
	if more != "" {
		more, what = ", and "+more+" beside files/ that the manifest doesn't record", "they"
	}
	oneInFiles := inFiles == "1 more object"
	switch {
	case oneInFiles:
		inFiles = ", and 1 more object under files/ that is neither a file the manifest records nor a copy of one"
	case inFiles != "":
		inFiles = ", and " + inFiles + " under files/ that are neither files the manifest records nor copies of them"
	}
	remedy := `  Find out whose it is before you remove it: it may be one of the upload's files that its manifest doesn't ` +
		`record. Once it is removed, or the manifest records it, the next run measures the upload; until then each run ` +
		`leaves the entry as booked.` + "\n"
	switch {
	case inFiles != "":
		// The #2764 review, finding 5: the advice for each kind.
		beside := `Find out whose the object beside files/ is before you remove it, as it may be one of the upload's ` +
			`files that its manifest doesn't record.`
		if more != "" {
			beside = `Find out whose the objects beside files/ are before you remove them, as they may be files of the ` +
				`upload that its manifest doesn't record.`
		}
		stray := `If the object under files/ isn't another tool's, remove it, for example with aws s3 rm; a ghostship ` +
			`cycle keeps such an object until a role with s3:DeleteObject removes it.`
		if !oneInFiles {
			stray = `If the objects under files/ aren't another tool's, remove them, for example with aws s3 rm; a ` +
				`ghostship cycle keeps such objects until a role with s3:DeleteObject removes them.`
		}
		remedy = "  " + beside + " " + stray + ` The next run measures the upload once each is removed, or, for one ` +
			`beside files/, recorded by the manifest; until then each run leaves the entry as booked.` + "\n"
	case more != "":
		remedy = `  Find out whose they are before you remove them: they may be files of the upload that its manifest doesn't ` +
			`record. Once they are removed, or the manifest records them, the next run measures the upload; until then ` +
			`each run leaves the entry as booked.` + "\n"
	}
	return fmt.Sprintf("warning: the upload's root under the prefix cleaned holds %q beside its files/ directory, which the "+
		"manifest doesn't record, in no upload root that holds a manifest%s%s: a direct upload from v0.31.0 to v0.43.x stored "+
		"its files there, not under files/, so %s may be the upload's, and reconcile can't tell what the entry counts "+
		"(#2696)", "s3://b/"+key, more, inFiles, what) + refusedV + remedy
}

// TestListReconcileLocation_HoldsWhatIsBesideTheCleanedFiles pins #2696's
// reconcile half. From v0.31.0 to v0.43.x a direct upload stored its files
// at uploads/<id>/<path>, not under files/, so one to x//y may have stored
// them at x/y/uploads/V/<path>. Reconcile judged only what is in files/
// there (sweptKept, manifest.IsCleanedLeftover), and left any other object
// out: neither counted nor held, so --apply booked one the manifest doesn't
// record deleted while it stays billed, as when a manifest stored again over
// the upload's records none of them. Such an object holds the upload now,
// its entry left as booked, with a warning that names it. One the manifest
// records there is counted, as before, and one in an upload root below the
// upload's own that holds a manifest is that upload's.
func TestListReconcileLocation_HoldsWhatIsBesideTheCleanedFiles(t *testing.T) {
	standard := func(bytes, objects int64) map[string]cost.ListedClass {
		return map[string]cost.ListedClass{"STANDARD": {Bytes: bytes, Objects: objects, Oldest: cleanedAt, Newest: cleanedAt}}
	}
	for _, tc := range []struct {
		name string
		// stored is what x/y/uploads/V/ holds, by key below it; the upload's
		// files, a.txt (10) and b.txt (20), are under x//y.
		stored   map[string]int64
		recorded string // a key below x/y/uploads/V/ the manifest records, 5 bytes
		denied   string // a prefix below x/y/uploads/V/ S3 denies listing
		slow     string // one S3 fails a listing of with SlowDown, a 503
		want     map[string]cost.ListedClass
		warns    string
	}{
		{name: "a file beside files/", stored: map[string]int64{"g.txt": 3},
			warns: strayBesideV("x/y/uploads/V/g.txt", "", "")},
		{name: "two objects beside files/", stored: map[string]int64{"g.txt": 3, "h/i.txt": 4},
			warns: strayBesideV("x/y/uploads/V/g.txt", "1 more object", "")},
		{name: "a chunk's shape beside files/", stored: map[string]int64{"shard-0/chunk-0.tar.zst": 3},
			warns: strayBesideV("x/y/uploads/V/shard-0/chunk-0.tar.zst", "", "")},
		{name: "an object beside files/, and one in files/ the sweep deletes",
			stored: map[string]int64{"files/gone.txt": 9, "g.txt": 3},
			warns:  strayBesideV("x/y/uploads/V/g.txt", "", "1 more object")},
		{name: "two objects beside files/, and two in files/ the sweep deletes",
			stored: map[string]int64{"files/gone.txt": 9, "files/left.txt": 4, "g.txt": 3, "h/i.txt": 4},
			warns:  strayBesideV("x/y/uploads/V/g.txt", "1 more object", "2 more objects")},
		{name: "a file the manifest records beside files/", recorded: "c.txt", want: standard(35, 3)},
		// A zero-byte folder marker holds no bytes, and no file has an
		// empty name, so it is passed over.
		{name: "a folder marker beside files/", stored: map[string]int64{"d/": 0}, want: standard(30, 2)},
		{name: "the folder marker of the upload's root", stored: map[string]int64{"": 0}, want: standard(30, 2)},
		{name: "a folder marker beside files/ that holds bytes", stored: map[string]int64{"d/": 3},
			warns: strayBesideV("x/y/uploads/V/d/", "", "")},
		// #2806: as in files/, an object named like a manifest there holds
		// the upload.
		{name: "an object beside files/ in an upload root below the upload's own that holds a manifest",
			stored: map[string]int64{"d/uploads/B/x.txt": 5, "d/uploads/B/manifest.json.gz": 1},
			warns:  namedV("x/y/uploads/V/d/uploads/B/manifest.json.gz", "x/y/uploads/V/d/uploads/B/", 1)},
		{name: "an object beside files/ in a root below the upload's own S3 denies checking",
			stored: map[string]int64{"d/uploads/B/x.txt": 5}, denied: "d/uploads/B/manifest.",
			warns: `warning: S3 denied a listing reconcile needs to tell whether the object ` +
				`"s3://b/x/y/uploads/V/d/uploads/B/x.txt" is another upload's, in an upload root below the upload's own ` +
				`under the prefix cleaned (list s3://b/x/y/uploads/V/d/uploads/B/manifest.: api error AccessDenied: Access Denied)` +
				refusedV},
		// The #2764 review, round 2, finding 1: a check that fails otherwise
		// stopped the run, where before #2696 no such object was checked.
		// It holds the upload now.
		{name: "an object beside files/ in a root below the upload's own whose check S3 throttles",
			stored: map[string]int64{"d/uploads/B/x.txt": 5}, slow: "d/uploads/B/manifest.",
			warns: `warning: checking whether the object "s3://b/x/y/uploads/V/d/uploads/B/x.txt", beside the upload's files/ ` +
				`directory under the prefix cleaned, which the manifest doesn't record, is another upload's, in an upload root ` +
				`below the upload's own, failed (list s3://b/x/y/uploads/V/d/uploads/B/manifest.: api error SlowDown: Please ` +
				`reduce your request rate), so reconcile can't tell whose it is: a direct upload from v0.31.0 to v0.43.x stored ` +
				`its files there, not under files/, so it may be the upload's (#2696)` + refusedV +
				`  Run reconcile again once S3 answers that listing: the next run checks the object again.` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1}
			m := resumed2149(t, f, cleanedAt, map[string]int64{"a.txt": 10, "b.txt": 20})
			if tc.recorded != "" {
				// As a release from v0.31.0 to v0.43.x stored it, under the
				// prefix as path.Join cleaned it, with no files/ directory.
				key := "x/y/uploads/V/" + tc.recorded
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + tc.recorded, S3Key: key, Size: 5})
				// #2798: of format 2.2, which those releases wrote: one of 2.3
				// recorded no file there.
				m.Version = "2.2"
				storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)
				f.put("b", key, 5, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			for k, n := range tc.stored {
				f.put("b", "x/y/uploads/V/"+k, n, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			if tc.denied != "" {
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/" + tc.denied: true}
			}
			var c reconcileClient = f
			if tc.slow != "" {
				c = slowDownAt2160{fakeBuckets: f, prefix: "x/y/uploads/V/" + tc.slow}
			}

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), c, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.False(t, missing)
			assert.Equal(t, tc.warns, warned.String())
			unmeasured := ""
			if tc.warns != "" {
				unmeasured = unmeasuredXY
			}
			assert.Equal(t, map[string]cost.ListedUpload{"V": {Manifest: true, Data: tc.want, Newest: cleanedAt, Unmeasured: unmeasured}},
				withoutSmall(t, got))
		})
	}
}

// TestBudgetReconcile_AnObjectBesideTheCleanedFilesIsntBookedDeleted pins
// #2696 at the run. V, a direct upload to x//y before v0.52.0, booked 35
// bytes: its files a.txt and b.txt under x/y/uploads/V/files/, which its
// manifest records, and c.txt beside them, which it doesn't, as a direct
// upload from v0.31.0 to v0.43.x stored a file there and a manifest stored
// again over it records none. A run with --apply counted V at 30 and booked
// c.txt deleted, while it stays billed. V is held now, its entry left as
// booked, with a warning naming c.txt. When the run lists x/y too, where V
// has an entry, that entry counts c.txt, and V is measured at both (#2480).
func TestBudgetReconcile_AnObjectBesideTheCleanedFilesIsntBookedDeleted(t *testing.T) {
	const beside = "x/y/uploads/V/c.txt"
	for _, tc := range []struct {
		name string
		atXY bool // V has an entry of c.txt at x/y, which the run lists
		want map[string]int64
	}{
		{name: "no entry of V at x/y", want: map[string]int64{"s3://b/x//y STANDARD": 35}},
		{name: "an entry of V at x/y, which counts it", atXY: true,
			want: map[string]int64{"s3://b/x/y STANDARD": 5, "s3://b/x//y STANDARD": 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", beside, 5, s3types.ObjectStorageClassStandard, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			locations := []string{"s3://b/x//y"}
			if tc.atXY {
				recordV2480(t, "s3://b/x/y", cargoconfig.StorageClassStandard, 5)
				recordV2480(t, "s3://b/x//y", cargoconfig.StorageClassStandard, 30)
				locations = append(locations, "s3://b/x/y")
			} else {
				recordV2480(t, "s3://b/x//y", cargoconfig.StorageClassStandard, 35)
			}
			require.Equal(t, tc.want, openSizes2480(t))

			var warned bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: locations, stderr: &warned})
			require.NoError(t, err, out)
			assert.Equal(t, tc.want, openSizes2480(t), "nothing of V is booked deleted: %s%s", out, warned.String())
			for _, s := range []string{"object deleted", "objects deleted", "gone"} {
				assert.NotContains(t, out, s)
			}
			if tc.atXY {
				assert.NotContains(t, warned.String(), "(#2696)")
				return
			}
			assert.Contains(t, warned.String(), `the upload's root under the prefix cleaned holds "s3://b/`+beside+
				`" beside its files/ directory`)
			assert.Contains(t, warned.String(), "Find out whose it is before you remove it")
		})
	}
}

// TestBudgetReconcile_AnObjectBesideTheCleanedFilesIsHeldUnlessTheCleanedListingMeasuresIt
// pins the #2764 review's first finding. V, a direct upload to x//y before
// v0.52.0, booked 35 bytes there: a.txt and b.txt in x/y/uploads/V/files/,
// which its manifest records, and c.txt beside them, which it doesn't. V
// has an entry at x/y too, which a listing of x/y measures c.txt in, so the
// listing of x//y leaves c.txt to it. It left c.txt to it whenever the run
// was to list x/y, even when that listing measured nothing of V: one S3
// denied (where only another project's entries are recorded, so the run
// goes on), or one that held V for another reason. --apply cut V at x//y to
// 30 and booked c.txt deleted, while it stays billed and no entry counted
// it. V is held at x//y now, with the warning that names c.txt, and each
// entry is left as booked.
func TestBudgetReconcile_AnObjectBesideTheCleanedFilesIsHeldUnlessTheCleanedListingMeasuresIt(t *testing.T) {
	const beside = "x/y/uploads/V/c.txt"
	record := func(t *testing.T, location, project string, size int64) {
		t.Helper()
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
			StorageClass: cargoconfig.StorageClassStandard, SizeBytes: size, StoredBytes: size, Objects: 1, Location: location}},
			"us-east-1", "V", project, nil))
	}
	for _, tc := range []struct {
		name      string
		setup     func(t *testing.T, f *fakeBuckets)
		besideKey string           // the object beside V's files/ the warning names, beside if ""
		heldBy    string           // why the warning holds V, where it isn't for an object beside files/
		booked    int64            // what V's entry at x//y books, 35 if 0
		before    map[string]int64 // V's entries before the run, want if nil
		want      map[string]int64
	}{
		{name: "S3 denies listing x/y, where only another project's entry of V is recorded",
			setup: func(t *testing.T, f *fakeBuckets) {
				record(t, "s3://b/x/y", "q", 5)
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/": true}
			},
			want: map[string]int64{"s3://b/x/y STANDARD": 5, "s3://b/x//y STANDARD": 35}},
		{name: "the listing of x/y holds V, for its rooted root there",
			setup: func(t *testing.T, f *fakeBuckets) {
				// V's entry at x/y is recorded rooted, as a release before
				// v0.44.0 stored s3://b//x/y, for r.bin, which is there.
				record(t, "s3://b//x/y", "p", 5)
				f.put("b", "/x/y/uploads/V/r.bin", 5, s3types.ObjectStorageClassStandard, time.Now().Add(-48*time.Hour))
			},
			want: map[string]int64{"s3://b//x/y STANDARD": 5, "s3://b/x//y STANDARD": 35}},
		// The #2764 review, round 2, finding 2: the listing of x/y measures
		// V, but the counts the run applies there don't hold c.txt.
		// The x/y listing, which leaveCounted leaves whole for a balance's
		// chunks, counts c.txt with V's files and the chunk there.
		{name: "the listing of x/y holds a balance's chunk of V",
			setup: func(t *testing.T, f *fakeBuckets) {
				record(t, "s3://b/x/y", "p", 5)
				f.put("b", "x/y/uploads/V/shard-0/chunk-rebalance-1.tar.zst", 7, s3types.ObjectStorageClassStandard,
					time.Now().Add(-48*time.Hour))
			},
			before: map[string]int64{"s3://b/x/y STANDARD": 5, "s3://b/x//y STANDARD": 35},
			want:   map[string]int64{"s3://b/x/y STANDARD": 42, "s3://b/x//y STANDARD": 35}},
		{name: "the listing of x/y holds less of V than what is beside its files/",
			setup: func(t *testing.T, f *fakeBuckets) {
				// c.txt is under the root of W, whose entry is at a location
				// inside V's root at x/y, so the listing of x/y counts it in
				// W's, not V's (#2694), while W's root holds no manifest to
				// show it W's at x//y.
				record(t, "s3://b/x/y", "p", 30)
				mgr, err := loadCostManager(context.Background())
				require.NoError(t, err)
				require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "W", []cost.ClassUsage{{
					StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 5, StoredBytes: 5, Objects: 1,
					Location: "s3://b/x/y/uploads/V/d"}}, "us-east-1", "W", "p", nil))
				f.objects["b"] = slices.DeleteFunc(f.objects["b"], func(o s3types.Object) bool { return aws.ToString(o.Key) == beside })
				f.put("b", "x/y/uploads/V/d/uploads/W/c.txt", 5, s3types.ObjectStorageClassStandard, time.Now().Add(-48*time.Hour))
			},
			besideKey: "x/y/uploads/V/d/uploads/W/c.txt",
			// The #2764 review, round 3, finding 2: the hold at x//y left
			// x/y's listing to count a.txt and b.txt as well, which V's entry
			// at x//y still books, so V booked 65 for 30 stored. They are
			// taken out of it, as when V is measured at x//y.
			before: map[string]int64{"s3://b/x/y STANDARD": 30, "s3://b/x//y STANDARD": 35},
			want:   map[string]int64{"s3://b/x//y STANDARD": 35}},
		// ... but only while V's entry at x//y books them: one that books
		// less doesn't stand for them, and x/y's counts them, as before.
		{name: "the entry at x//y books less than the files the listing there counts",
			setup: func(t *testing.T, f *fakeBuckets) {
				record(t, "s3://b/x/y", "p", 30)
				mgr, err := loadCostManager(context.Background())
				require.NoError(t, err)
				require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "W", []cost.ClassUsage{{
					StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 5, StoredBytes: 5, Objects: 1,
					Location: "s3://b/x/y/uploads/V/d"}}, "us-east-1", "W", "p", nil))
				f.objects["b"] = slices.DeleteFunc(f.objects["b"], func(o s3types.Object) bool { return aws.ToString(o.Key) == beside })
				f.put("b", "x/y/uploads/V/d/uploads/W/c.txt", 5, s3types.ObjectStorageClassStandard, time.Now().Add(-48*time.Hour))
			},
			besideKey: "x/y/uploads/V/d/uploads/W/c.txt",
			booked:    5,
			want:      map[string]int64{"s3://b/x/y STANDARD": 30, "s3://b/x//y STANDARD": 5}},
		// The #2764 review, round 3, finding 1: the listing of x/y counts
		// other data of V's there, x.txt and B's manifest in the root of B
		// below V's, which the check at x//y passes over, as that root holds
		// a manifest (B's root sorts first: after the first object beside
		// files/ that holds V, the rest are counted with no check). Their 6
		// bytes covered c.txt's 5 by class, so V was measured at x//y at 30
		// and c.txt booked deleted, while the listing of x/y counted c.txt in
		// W's entry.
		{name: "the listing of x/y counts other data of V's, but c.txt in an upload nested in V's root",
			setup: func(t *testing.T, f *fakeBuckets) {
				record(t, "s3://b/x/y", "p", 36)
				mgr, err := loadCostManager(context.Background())
				require.NoError(t, err)
				require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "W", []cost.ClassUsage{{
					StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 5, StoredBytes: 5, Objects: 1,
					Location: "s3://b/x/y/uploads/V/d"}}, "us-east-1", "W", "p", nil))
				f.objects["b"] = slices.DeleteFunc(f.objects["b"], func(o s3types.Object) bool { return aws.ToString(o.Key) == beside })
				at := time.Now().Add(-48 * time.Hour)
				f.put("b", "x/y/uploads/V/d/uploads/W/c.txt", 5, s3types.ObjectStorageClassStandard, at)
				f.put("b", "x/y/uploads/V/a/uploads/B/x.txt", 5, s3types.ObjectStorageClassStandard, at)
				f.put("b", "x/y/uploads/V/a/uploads/B/manifest.json.gz", 1, s3types.ObjectStorageClassStandard, at)
			},
			// #2806: B's root holds an object named like a manifest, so it
			// holds V too, and the hold, owed as one beside files/ is,
			// names it first.
			heldBy: namedHeld2806("x/y/uploads/V/a/uploads/B/manifest.json.gz", "x/y/uploads/V/a/uploads/B/", 1),
			before: map[string]int64{"s3://b/x/y STANDARD": 36, "s3://b/x//y STANDARD": 35},
			want:   map[string]int64{"s3://b/x/y STANDARD": 6, "s3://b/x//y STANDARD": 35}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", beside, 5, s3types.ObjectStorageClassStandard, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2480(t, "s3://b/x//y", cargoconfig.StorageClassStandard, cmp.Or(tc.booked, 35))
			tc.setup(t, f)
			before := tc.before
			if before == nil {
				before = tc.want
			}
			require.Equal(t, before, openSizes2480(t))

			var warned bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, project: "p", stderr: &warned})
			require.NoError(t, err, out)
			assert.Equal(t, tc.want, openSizes2480(t), "nothing of V is booked deleted: %s%s", out, warned.String())
			for _, s := range []string{"object deleted", "objects deleted", "\n  gone"} {
				assert.NotContains(t, out, s)
			}
			if tc.heldBy != "" {
				assert.Contains(t, warned.String(), "warning: "+tc.heldBy)
				return
			}
			named := beside
			if tc.besideKey != "" {
				named = tc.besideKey
			}
			assert.Contains(t, warned.String(), `warning: the upload's root under the prefix cleaned holds "s3://b/`+named+
				`" beside its files/ directory`)
		})
	}
}

// TestListReconcileLocation_ChecksOneObjectBesideTheCleanedFiles pins the
// #2764 review's third finding. Each object beside an upload's files/ under
// the prefix cleaned was checked for an upload root that holds a manifest,
// one LIST for each root it is in that no check had listed, so a root with
// many such objects, each in an upload root below the upload's own, cost a
// LIST per object. The first in no root that holds a manifest holds the
// upload, so the rest are counted from the listing alone now: 40 cost no
// more requests than 1.
func TestListReconcileLocation_ChecksOneObjectBesideTheCleanedFiles(t *testing.T) {
	requests := func(t *testing.T, n int) (int, string) {
		t.Helper()
		f := &fakeBuckets{pageSize: 1000}
		resumed2149(t, f, cleanedAt, map[string]int64{"a.txt": 10, "b.txt": 20})
		for i := 1; i <= n; i++ {
			f.put("b", fmt.Sprintf("x/y/uploads/V/d/uploads/B%02d/x.txt", i), 3, s3types.ObjectStorageClassStandard, cleanedAt)
		}
		f.listed = nil
		var warned bytes.Buffer
		got, missing, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
		require.NoError(t, err)
		require.False(t, missing)
		require.Equal(t, unmeasuredXY, got["V"].Unmeasured)
		return len(f.listed), warned.String()
	}
	one, warned := requests(t, 1)
	assert.Equal(t, strayBesideV("x/y/uploads/V/d/uploads/B01/x.txt", "", ""), warned)
	many, warned := requests(t, 40)
	assert.Equal(t, strayBesideV("x/y/uploads/V/d/uploads/B01/x.txt", "39 more objects", ""), warned)
	assert.Equal(t, one, many, "the requests for 40 objects beside files/, against 1")
}

// TestBudgetReconcile_AFailedCheckBesideTheCleanedFilesDoesntStopTheRun
// pins the #2764 review's second round, finding 1. A check of an object
// beside V's files/ under x/y for an upload root that holds a manifest
// that S3 failed with a 503 stopped the whole run, where before #2696 no
// such object was checked. The run completes now. With an entry of V at
// x/y that the run lists, which counts the object, V is measured at both,
// as when the check succeeds; with none, V is held at x//y. Nothing of V is
// booked deleted either way.
func TestBudgetReconcile_AFailedCheckBesideTheCleanedFilesDoesntStopTheRun(t *testing.T) {
	const beside = "x/y/uploads/V/d/uploads/B/c.txt"
	for _, tc := range []struct {
		name string
		atXY bool // V has an entry of c.txt at x/y, which the run lists
		want map[string]int64
	}{
		{name: "no entry of V at x/y", want: map[string]int64{"s3://b/x//y STANDARD": 35}},
		{name: "an entry of V at x/y, which counts it", atXY: true,
			want: map[string]int64{"s3://b/x/y STANDARD": 5, "s3://b/x//y STANDARD": 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", beside, 5, s3types.ObjectStorageClassStandard, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			locations := []string{"s3://b/x//y"}
			if tc.atXY {
				recordV2480(t, "s3://b/x/y", cargoconfig.StorageClassStandard, 5)
				recordV2480(t, "s3://b/x//y", cargoconfig.StorageClassStandard, 30)
				locations = append(locations, "s3://b/x/y")
			} else {
				recordV2480(t, "s3://b/x//y", cargoconfig.StorageClassStandard, 35)
			}
			require.Equal(t, tc.want, openSizes2480(t))
			slow := slowDownAt2160{fakeBuckets: f, prefix: "x/y/uploads/V/d/uploads/B/manifest."}
			lister := func(context.Context, string) (reconcileClient, func() string, error) {
				return slow, func() string { return "us-east-1" }, nil
			}

			var out, warned bytes.Buffer
			err := runBudgetReconcile(context.Background(), &out, "", reconcileOptions{apply: true, locations: locations,
				stderr: &warned}, lister)
			require.NoError(t, err, "%s%s", out.String(), warned.String())
			assert.Equal(t, tc.want, openSizes2480(t), "nothing of V is booked deleted: %s%s", out.String(), warned.String())
			for _, s := range []string{"object deleted", "objects deleted", "\n  gone"} {
				assert.NotContains(t, out.String(), s)
			}
			if tc.atXY {
				assert.NotContains(t, warned.String(), "(#2696)")
				return
			}
			assert.Contains(t, warned.String(), `warning: checking whether the object "s3://b/`+beside+`", beside the upload's `+
				`files/ directory under the prefix cleaned, which the manifest doesn't record, is another upload's`)
		})
	}
}

// TestSweptKept_NoFilesRootJudgesNothing pins the #2764 review's second
// round, finding 3. manifest.CleanedFilesRoot is "" for an upload ID no
// root's segment can be, such as ".", and every key has the prefix "", so
// each object took the path of one in files/ with an odd segment: a LIST
// of its roots each, and a warning of a stray that isn't one. With no
// files/ root, nothing is judged, as before #2696.
func TestSweptKept_NoFilesRootJudgesNothing(t *testing.T) {
	f := &fakeBuckets{pageSize: 1000}
	for _, k := range []string{"x/y/uploads/./a.txt", "x/y/uploads/./files/b.txt", "x/y/uploads/./d/uploads/B/c.txt"} {
		f.put("b", k, 3, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	k := sweptKept{stored: manifest.NewStoredUploads(f, "b"), root: manifest.CleanedFilesRoot("x//y", ".")}
	require.Empty(t, k.root, "an ID no root's segment can be")
	for _, o := range f.objects["b"] {
		assert.False(t, k.counts(context.Background(), o), "%s", aws.ToString(o.Key))
	}
	assert.Empty(t, f.listed, "no check of an object's roots")
	why, err := k.why("b")
	require.NoError(t, err)
	assert.Empty(t, why)
	assert.Empty(t, k.remedy())
}
