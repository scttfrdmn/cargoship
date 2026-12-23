package cmd

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestScuttleRecord_CountsAllACleanedRootHoldsWhateverIsNamedThere pins
// #2799. A scuttle of x//y leaves V's root under the prefix cleaned,
// x/y/uploads/V/, where a direct upload of a release from v0.31.0 to v0.51.1
// stored its files. It took an object there named like a manifest of the
// upload stored at x/y for that upload's, by its name alone, and left the
// root out, so a planted "{}" named manifest.json.gz let it close V's entry
// whole while V's files there stay billed. And it counted only what is in
// files/ there, by the sweep's rule, so the files the v0.31.0–v0.43.x layout
// stored in the root itself counted as nothing left. Every object left in the
// root counts on V's entry now, files/ or not, whatever is named there: that
// errs high where they are another upload's, never low.
func TestScuttleRecord_CountsAllACleanedRootHoldsWhateverIsNamedThere(t *testing.T) {
	const (
		own     = "x//y/uploads/V/manifest.json.gz"
		chunk   = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
		planted = "x/y/uploads/V/manifest.json.gz"
		a       = "x/y/uploads/V/files/a.txt"
		b       = "x/y/uploads/V/files/b.txt"
	)
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		// direct is whether V's manifest records a and b; else it is a
		// chunked one, its one chunk, 40 B, under x//y.
		direct bool
		root   map[string]int64 // what V's root under x/y holds
		// open is whether V's entry stays open whole, the scuttle deleting
		// none of its data; else it is closed in part, left open on
		// remaining bytes in objects objects.
		open      bool
		remaining int64
		objects   int64
	}{
		{name: "a planted manifest over a chunked manifest's files", root: map[string]int64{a: 10, b: 20, planted: 2},
			remaining: 32, objects: 3},
		{name: "a planted manifest over a direct manifest's files", direct: true, root: map[string]int64{a: 10, b: 20, planted: 2},
			open: true},
		{name: "a partial manifest named there", root: map[string]int64{a: 10, "x/y/uploads/V/manifest.partial.json.gz": 2},
			remaining: 12, objects: 2},
		{name: "the v0.31.0 to v0.43.x layout, files in the root itself",
			root: map[string]int64{"x/y/uploads/V/a.txt": 10, "x/y/uploads/V/d/b.txt": 20}, remaining: 30, objects: 2},
		{name: "files in files/ and beside it", root: map[string]int64{a: 10, "x/y/uploads/V/b.txt": 20},
			remaining: 30, objects: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1}
			for k, n := range tc.root {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src"}
			if tc.direct {
				m.Files = []manifest.FileEntry{{Path: "/src/a.txt", S3Key: a, Size: 10}, {Path: "/src/b.txt", S3Key: b, Size: 20}}
				record2135(t, "V", 30, 2)
			} else {
				m.Chunks = []manifest.ChunkEntry{{S3Key: "uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 40}}
				f.put("b", chunk, 40, s3types.ObjectStorageClassStandard, at)
				record2135(t, "V", 70, 3)
			}
			storeManifest2095(t, f, own, m)

			out, errOut := scuttle2135(t, f, "x//y/")
			t.Log(out, errOut)
			assert.NotContains(t, errOut, "doesn't record", "the deletion is recorded")
			for k := range tc.root {
				assert.Contains(t, keysIn(f), k, "nothing under x/y is deleted")
			}

			vs := accrualEntryOf(t, "V")
			require.Len(t, vs, 1)
			if tc.open {
				assert.Empty(t, vs[0].Closes, "V's entry stays open whole: none of its data is deleted")
				return
			}
			require.Len(t, vs[0].Closes, 1, "V's chunk is deleted")
			c := vs[0].Closes[0]
			assert.False(t, c.Whole, "V's entry isn't closed whole: what V's root under x/y holds is stored")
			assert.Equal(t, tc.remaining, c.RemainingBytes, "V's entry stays open on all its root there holds")
			assert.Equal(t, tc.objects, c.RemainingObjects)
		})
	}
}

// TestPrintKeptCleaned_NamesNoScuttleOfARootThatMayBeAnotherUploads pins
// #2799's notice. A root under the prefix cleaned that holds an object named
// like a manifest of the upload stored at that prefix may hold that upload's
// objects, so nothing says to delete it: it says what is there, that it may
// be another upload's, and, with a budget store, that the upload's entry
// stays open on it, until it is gone or a reconcile that lists that prefix
// finds a copy of the upload stored there. A root that holds no such object
// is named for the scuttle that deletes it first, as before (#2150 review,
// M1).
func TestPrintKeptCleaned_NamesNoScuttleOfARootThatMayBeAnotherUploads(t *testing.T) {
	kept := []keptCleaned{
		{upload: uploadAt{prefix: "x//y", id: "V"}, root: "x/y/uploads/V/", named: true, objects: map[string]listedObject{
			"x/y/uploads/V/files/a.txt": {size: 10}, "x/y/uploads/V/manifest.json.gz": {size: 2}}},
		{upload: uploadAt{prefix: "x//y", id: "W"}, root: "x/y/uploads/W/", objects: map[string]listedObject{
			"x/y/uploads/W/files/c.txt": {size: 5}}},
	}
	for _, budget := range []bool{false, true} {
		var out bytes.Buffer
		printKeptCleaned(&out, "b", kept, budget)
		got := out.String()
		t.Log(got)
		assert.Contains(t, got, `upload "V" (s3://b/x//y): 2 objects (12 B) under s3://b/x/y/uploads/V/`)
		assert.Contains(t, got, `It holds an object named like a manifest of upload "V" stored at s3://b/x/y, so they may be `+
			`that upload's: nothing here says to delete them.`)
		assert.NotContains(t, got, "--prefix x/y/uploads/V/", "no command deletes what may be another upload's")
		assert.Contains(t, got, "To delete them, before this scuttle: cargoship scuttle --bucket b --prefix x/y/uploads/W/\n")
		// The #2804 review, round 1, finding 3: a reconcile that lists x/y
		// closes it as a replica where a copy of V is stored there (#2801).
		const open = `This scuttle doesn't delete them, so upload "V"'s budget entry stays open on them until they are ` +
			`gone, or until a reconcile that lists s3://b/x/y finds a copy of the upload stored there.`
		if budget {
			assert.Contains(t, got, open)
		} else {
			assert.NotContains(t, got, open)
		}
	}
}

// TestScuttleRecord_CountsWhatLandsInACleanedRootAfterItIsListed pins the
// #2804 review, round 1, finding 1. The scuttle lists V's root under the
// prefix cleaned, x/y/uploads/V/, before it asks to confirm, and the record
// counted the keys of that listing alone as V's. An object stored there
// after it, as a v0.52.0 resume of V writes files/c.txt while the user sits
// at a confirmation, was taken for the upload stored at x/y's, and V's
// entry closed without it while it stays billed, which errs low. Every key
// the record's own listing finds under that root is V's now.
func TestScuttleRecord_CountsWhatLandsInACleanedRootAfterItIsListed(t *testing.T) {
	const (
		own   = "x//y/uploads/V/manifest.json.gz"
		chunk = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
		a     = "x/y/uploads/V/files/a.txt"
		c     = "x/y/uploads/V/files/c.txt"
	)
	at := time.Now().Add(-time.Hour)
	reconcileStore(t)
	f := &fakeBuckets{pageSize: 1}
	f.put("b", a, 10, s3types.ObjectStorageClassStandard, at)
	f.put("b", chunk, 40, s3types.ObjectStorageClassStandard, at)
	storeManifest2095(t, f, own, &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y",
		SourcePath: "/src", Chunks: []manifest.ChunkEntry{{S3Key: "uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 40}}})
	record2135(t, "V", 57, 3)

	ctx := context.Background()
	before, err := listObjectsUnder(ctx, f, "b", []string{"x//y/"})
	require.NoError(t, err)
	kept := cleanedRootsKept(ctx, f, "b", "x//y/", maps.Keys(before))
	require.Len(t, kept, 1)
	f.put("b", c, 7, s3types.ObjectStorageClassStandard, time.Now()) // stored while the scuttle asks to confirm
	var o, e bytes.Buffer
	rec := listBeforeSweep(ctx, &e, f, "b", "x//y/", cost.CloseScuttle, before, bindKeptCleaned(kept))
	deleted := slices.Sorted(maps.Keys(before))
	removeObjects(f, "b", deleted)
	rec.record(ctx, &o, &e, deleted)
	t.Log(o.String(), e.String())

	vs := accrualEntryOf(t, "V")
	require.Len(t, vs, 1)
	require.Len(t, vs[0].Closes, 1, "V's chunk is deleted")
	got := vs[0].Closes[0]
	assert.False(t, got.Whole, "a.txt and c.txt are stored")
	assert.Equal(t, []int64{17, 2}, []int64{got.RemainingBytes, got.RemainingObjects}, "V's entry stays open on both")
}

// TestDeletionRecord_ANestedCleanedRootIsItsOwnUploads pins the #2804
// review, round 1, finding 2. A scuttle binds each kept root under the
// prefix cleaned whole (bindKeptCleaned), and W's, x/y/uploads/V/x/uploads/W/,
// is inside V's, x/y/uploads/V/. withCleaned gave each key to an upload as
// it walked a map, so a key under W's root went to V or W by chance: W's
// entry closed whole on some runs while its object stays billed, which errs
// low. A key goes to the upload whose root is innermost now, and of two as
// deep to the first upload in order, on every run: W's entry is tracked
// (TestDeletionRecord_ANestedCleanedRootOfNoTrackedUploadIsTheOuterUploads).
func TestDeletionRecord_ANestedCleanedRootIsItsOwnUploads(t *testing.T) {
	const (
		a = "x/y/uploads/V/files/a.txt"
		b = "x/y/uploads/V/x/uploads/W/files/b.txt"
	)
	v, w := uploadAt{prefix: "x//y", id: "V"}, uploadAt{prefix: "x//y/uploads/V/x", id: "W"}
	cleaned := bindKeptCleaned([]keptCleaned{{upload: v, root: "x/y/uploads/V/"}, {upload: w, root: "x/y/uploads/V/x/uploads/W/"}}).cleaned
	listing := map[string]listedObject{a: {size: 10}, b: {size: 6}}
	for range 200 {
		o := newUploadOwners(map[string]bool{"V": true, "W": true}).withCleaned(cleaned, maps.Keys(listing))
		got, ok := o.of(b)
		require.True(t, ok)
		require.Equal(t, w, got, "W's key is W's")
		got, ok = o.of(a)
		require.True(t, ok)
		require.Equal(t, v, got, "V's key is V's")
		require.Equal(t, map[uploadAt]map[string]bool{v: {a: true}, w: {b: true}}, o.files, "and each upload's files are its own")
	}

	at := time.Now().Add(-time.Hour)
	for range 16 {
		reconcileStore(t)
		f := &fakeBuckets{pageSize: 1}
		f.put("b", a, 10, s3types.ObjectStorageClassStandard, at)
		f.put("b", b, 6, s3types.ObjectStorageClassStandard, at)
		f.put("b", "x//y/uploads/V/shard-0/chunk-0.tar.zst", 40, s3types.ObjectStorageClassStandard, at)
		f.put("b", "x//y/uploads/V/manifest.json.gz", 1, s3types.ObjectStorageClassStandard, at)
		f.put("b", "x//y/uploads/V/x/uploads/W/shard-0/chunk-0.tar.zst", 50, s3types.ObjectStorageClassStandard, at)
		f.put("b", "x//y/uploads/V/x/uploads/W/manifest.json.gz", 1, s3types.ObjectStorageClassStandard, at)
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		for _, e := range []struct {
			id, location string
			bytes        int64
		}{{"V", "s3://b/x//y", 50}, {"W", "s3://b/x//y/uploads/V/x", 56}} {
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), e.id, []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: e.bytes, StoredBytes: e.bytes, Objects: 2,
				Location: e.location}}, "us-east-1", e.id, "p", nil))
		}
		ctx := context.Background()
		before, err := listObjectsUnder(ctx, f, "b", []string{"x//y/"})
		require.NoError(t, err)
		var out, errOut bytes.Buffer
		rec := listBeforeSweep(ctx, &errOut, f, "b", "x//y/", cost.CloseScuttle, before, sweptCleaned{cleaned: cleaned})
		deleted := slices.Sorted(maps.Keys(before))
		removeObjects(f, "b", deleted)
		rec.record(ctx, &out, &errOut, deleted)
		for id, left := range map[string]int64{"V": 10, "W": 6} {
			es := accrualEntryOf(t, id)
			require.Len(t, es, 1)
			require.Len(t, es[0].Closes, 1, "%s's chunk is deleted: %s%s", id, out.String(), errOut.String())
			c := es[0].Closes[0]
			require.False(t, c.Whole, "%s's file under the prefix cleaned is stored", id)
			require.Equal(t, []int64{left, 1}, []int64{c.RemainingBytes, c.RemainingObjects}, "%s's entry stays open on its own file", id)
		}
	}
}

// TestDeletionRecord_ANestedCleanedRootOfNoTrackedUploadIsTheOuterUploads
// pins the #2804 review, round 2, finding 1. V, a direct upload to x//y,
// stored a mirror tree: its own file x//y/uploads/V/files/uploads/Y/
// manifest.json.gz, which is named like a manifest of an upload Y stored at
// x//y/uploads/V/files, and x/y/uploads/V/files/uploads/Y/f.txt under the
// prefix cleaned. Bound whole beside V's, Y's root there took f.txt, as the
// innermost root, though the budget store tracks no Y, so the record counted
// it for no one and V's entry closed whole while f.txt stays billed. A plant
// does the same. A key goes to a nested upload's root only when the budget
// store tracks that upload, or its entry records its location, as
// locatedWithin takes one (#1941 review, round 3); otherwise it stays the
// outer upload's. (A scuttle's sweep doesn't keep Y while V's manifest is
// listed, sweptUploads; this pins the record's rule for any two such roots.)
func TestDeletionRecord_ANestedCleanedRootOfNoTrackedUploadIsTheOuterUploads(t *testing.T) {
	const (
		mirror = "x//y/uploads/V/files/uploads/Y/manifest.json.gz"
		f      = "x/y/uploads/V/files/uploads/Y/f.txt"
	)
	v, y := uploadAt{prefix: "x//y", id: "V"}, uploadAt{prefix: "x//y/uploads/V/files", id: "Y"}
	cleaned := bindKeptCleaned([]keptCleaned{{upload: v, root: "x/y/uploads/V/"},
		{upload: y, root: "x/y/uploads/V/files/uploads/Y/"}}).cleaned
	for range 200 {
		o := newUploadOwners(map[string]bool{"V": true}).withCleaned(cleaned, slices.Values([]string{f}))
		got, ok := o.of(f)
		require.True(t, ok)
		require.Equal(t, v, got, "f.txt is V's: the budget store tracks no Y")
	}

	at := time.Now().Add(-time.Hour)
	reconcileStore(t)
	fb := &fakeBuckets{pageSize: 1}
	fb.put("b", "x//y/uploads/V/manifest.json.gz", 1, s3types.ObjectStorageClassStandard, at)
	fb.put("b", "x//y/uploads/V/shard-0/chunk-0.tar.zst", 40, s3types.ObjectStorageClassStandard, at)
	fb.put("b", mirror, 3, s3types.ObjectStorageClassStandard, at)
	fb.put("b", f, 7, s3types.ObjectStorageClassStandard, at)
	record2135(t, "V", 50, 3)
	ctx := context.Background()
	before, err := listObjectsUnder(ctx, fb, "b", []string{"x//y/"})
	require.NoError(t, err)
	var out, errOut bytes.Buffer
	rec := listBeforeSweep(ctx, &errOut, fb, "b", "x//y/", cost.CloseScuttle, before, sweptCleaned{cleaned: cleaned})
	deleted := slices.Sorted(maps.Keys(before))
	removeObjects(fb, "b", deleted)
	rec.record(ctx, &out, &errOut, deleted)
	t.Log(out.String(), errOut.String())
	vs := accrualEntryOf(t, "V")
	require.Len(t, vs, 1)
	require.Len(t, vs[0].Closes, 1, "V's chunk and file under x//y are deleted")
	c := vs[0].Closes[0]
	assert.False(t, c.Whole, "f.txt is stored")
	assert.Equal(t, []int64{7, 1}, []int64{c.RemainingBytes, c.RemainingObjects}, "V's entry stays open on f.txt")
}

// TestUploadOwners_WithCleanedVisitsEachKeyOnce pins the #2804 review,
// round 2, finding 2. withCleaned took the files of each upload bound whole
// from every key of every listing of the record, r.before's too, which
// holds none under a root under the prefix cleaned: a scan of all of them
// for each upload, 500 uploads of a scuttle over 2 million keys some 1e9
// prefix checks. It walks the record's keys once now, finding each key's
// roots by its own "/"-ended prefixes, and the files are the same.
func TestUploadOwners_WithCleanedVisitsEachKeyOnce(t *testing.T) {
	var kept []keptCleaned
	tracked := map[string]bool{}
	for i := range 20 {
		id := fmt.Sprintf("V%02d", i)
		kept = append(kept, keptCleaned{upload: uploadAt{prefix: "x//y", id: id}, root: "x/y/uploads/" + id + "/"})
		tracked[id] = true
	}
	w := uploadAt{prefix: "x//y/uploads/V00/x", id: "W"}
	kept = append(kept, keptCleaned{upload: w, root: "x/y/uploads/V00/x/uploads/W/"})
	tracked["W"] = true
	cleaned := bindKeptCleaned(kept).cleaned

	var keys []string
	want := map[uploadAt]map[string]bool{w: {"x/y/uploads/V00/x/uploads/W/f.txt": true}}
	keys = append(keys, "x/y/uploads/V00/x/uploads/W/f.txt", "x//y/uploads/V00/manifest.json.gz", "elsewhere/a.txt")
	for _, k := range kept[:20] {
		want[k.upload] = map[string]bool{}
		for j := range 5 {
			key := fmt.Sprintf("%sfiles/%d.txt", k.root, j)
			keys = append(keys, key)
			want[k.upload][key] = true
		}
	}
	visits := 0
	seq := func(yield func(string) bool) {
		for _, k := range keys {
			visits++
			if !yield(k) {
				return
			}
		}
	}
	o := newUploadOwners(tracked).withCleaned(cleaned, seq)
	assert.Equal(t, len(keys), visits, "each key is visited once, not once for each upload bound whole")
	assert.Equal(t, want, o.files, "and each upload's files are those under its root, the innermost's")
}
