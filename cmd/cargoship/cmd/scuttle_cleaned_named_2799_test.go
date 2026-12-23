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
// stays open on it until it is gone, and the reconcile that names the run
// that closes it where it is a copy of the upload
// (TestBudgetReconcile_NamesTheRunThatClosesTheEntryOfAKeptCopy). A root
// that holds no such object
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
		// The #2804 review, round 3, finding 6: where a copy of V is stored
		// there, the reconcile that finds it, and names the run that closes
		// V's entry.
		// Round 5: and that where an open entry of V at x/y counts the
		// copy already, both bill it until that reconcile closes V's
		// (TestScuttleRecord_AKeptCopyWithItsOwnEntryIsBilledOnBothUntilAReconcile),
		// or a close by hand.
		const open = `This scuttle doesn't delete them, so upload "V"'s budget entry stays open on them until they are ` +
			`gone. If they are a copy of the upload, cargoship budget reconcile --location s3://b/x/y --apply finds it ` +
			`there. Where an open entry of the upload there counts it already, as one budget reconcile --adopt opened ` +
			`does, both entries bill it until that run, which closes this one; otherwise it names the run with --adopt ` +
			`that closes this one and opens one for the copy, as S3 bills a move. Or close this one by hand: cargoship ` +
			`budget entry close PROJECT --upload V --location s3://b/x//y --class CLASS --at TIME --note "WHY" --apply.`
		if budget {
			assert.Contains(t, got, open)
		} else {
			assert.NotContains(t, got, open)
		}
	}
}

// TestBudgetReconcile_NamesTheRunThatClosesTheEntryOfAKeptCopy pins what
// scuttle's notice says of a kept root that holds a copy of the upload (the
// #2804 review, round 3, finding 6). After a scuttle of x//y, V's entry is
// open at s3://b/x//y on what x/y/uploads/V/ holds, here a copy of V: its
// manifest at x/y and its files. `budget reconcile --location s3://b/x/y
// --apply` finds V there, moved, or a replica where the copy is no newer
// than V's entry, keeps the entry open, and names the run with --adopt
// (and --moved-at, for a replica) that closes it. That run closes it and
// opens one at x/y for the copy.
func TestBudgetReconcile_NamesTheRunThatClosesTheEntryOfAKeptCopy(t *testing.T) {
	const copyManifest = "x/y/uploads/V/manifest.json.gz"
	for _, tc := range []struct {
		name    string
		replica bool // the copy is no newer than V's entry, as S3 Replication keeps LastModified
		named   string
	}{
		{name: "moved", named: `budget reconcile "p" --adopt closes it`},
		{name: "a replica", replica: true, named: `budget reconcile "p" --adopt --moved-at V=TIME`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-time.Hour)
			recordV2136(t, "s3://b/x//y")
			time.Sleep(20 * time.Millisecond) // the copy, and --moved-at, are after V's entry
			if !tc.replica {
				at = time.Now()
			}
			movedAt := time.Now()
			time.Sleep(20 * time.Millisecond)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			body, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x/y",
				SourcePath: "/src", Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: fileA2136, Size: 10},
					{Path: "/src/b.txt", S3Key: fileB2136, Size: 20}}}).ToJSONCompressed()
			require.NoError(t, err)
			f.put("b", copyManifest, int64(len(body)), s3types.ObjectStorageClassStandard, at)
			f.bodies = map[string]map[string][]byte{"b": {copyManifest: body}}

			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}, minAge: time.Nanosecond})
			require.NoError(t, err, out)
			assert.Contains(t, out, tc.named, "the run the notice names names the run that closes V's entry")
			assert.Empty(t, entryV2136(t).Closes, "and keeps it open")

			o := reconcileOptions{project: "p", adopt: true, apply: true, locations: []string{"s3://b/x/y"}, minAge: time.Nanosecond}
			if tc.replica {
				o.movedAt = []string{"V=" + movedAt.UTC().Format(time.RFC3339Nano)}
			}
			out, err = reconcileRun(t, f, o)
			require.NoError(t, err, out)
			es := accrualEntryOf(t, "V")
			require.Len(t, es, 2, out)
			for _, e := range es {
				switch e.Location {
				case "s3://b/x//y":
					require.Len(t, e.Closes, 1, out)
					assert.True(t, e.Closes[0].Whole, "V's entry at x//y is closed")
				case "s3://b/x/y":
					assert.Empty(t, e.Closes, "and one is open for the copy at x/y")
					assert.Equal(t, int64(30), e.StoredBytes)
				default:
					t.Fatalf("an entry at %s", e.Location)
				}
			}
		})
	}
}

// TestScuttleRecord_AKeptCopyWithItsOwnEntryIsBilledOnBothUntilAReconcile
// pins the residual the #2804 review, round 5, accepts. V was copied from
// x//y to x/y, and a `budget reconcile --adopt` opened an entry of V there
// for the copy, while V's entry at x//y stayed open on the original. A
// scuttle of x//y counts what V's root under the prefix cleaned holds, the
// copy, on V's x//y entry, as on every entry whose root holds it: the x/y
// entry's isn't proof that it bills all of it. Both entries bill the copy,
// which errs high, until the reconcile the notice names lists x/y, measures
// the x/y entry against what is stored there, and closes the x//y entry as
// gone.
func TestScuttleRecord_AKeptCopyWithItsOwnEntryIsBilledOnBothUntilAReconcile(t *testing.T) {
	const (
		own   = "x//y/uploads/V/manifest.json.gz"
		chunk = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
		copyM = "x/y/uploads/V/manifest.json.gz"
		a     = "x/y/uploads/V/files/a.txt"
		b     = "x/y/uploads/V/files/b.txt"
	)
	at := time.Now().Add(-time.Hour)
	reconcileStore(t)
	f := &fakeBuckets{pageSize: 1}
	f.put("b", chunk, 40, s3types.ObjectStorageClassStandard, at)
	storeManifest2095(t, f, own, &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y",
		SourcePath: "/src", Chunks: []manifest.ChunkEntry{{S3Key: "uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 40}}})
	f.put("b", a, 10, s3types.ObjectStorageClassStandard, at)
	f.put("b", b, 20, s3types.ObjectStorageClassStandard, at)
	storeManifest2095(t, f, copyM, &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x/y",
		SourcePath: "/src", Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: a, Size: 10}, {Path: "/src/b.txt", S3Key: b, Size: 20}}})
	record2135(t, "V", 40, 1)
	recordEntry2804(t, "V", "s3://b/x/y", 30, 2) // as the adoption of the copy opened it

	out, errOut := scuttle2135(t, f, "x//y/")
	t.Log(out, errOut)
	entries := func() map[string]cost.AccrualEntry {
		t.Helper()
		es := map[string]cost.AccrualEntry{}
		for _, e := range accrualEntryOf(t, "V") {
			es[e.Location] = e
		}
		require.Len(t, es, 2)
		return es
	}
	es := entries()
	assert.Empty(t, es["s3://b/x//y"].Closes, "V's x//y entry stays open on the copy its root holds")
	assert.Empty(t, es["s3://b/x/y"].Closes, "and so does its x/y entry, which errs high")

	rout, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}, minAge: time.Nanosecond})
	require.NoError(t, err, rout)
	t.Log(rout)
	es = entries()
	require.Len(t, es["s3://b/x//y"].Closes, 1, "the reconcile the notice names closes V's x//y entry")
	assert.True(t, es["s3://b/x//y"].Closes[0].Whole)
	assert.Regexp(t, `gone\s+"V"`, rout)
	assert.Empty(t, es["s3://b/x/y"].Closes, "and leaves the x/y entry, which agrees with what is stored there")
	assert.Equal(t, int64(30), es["s3://b/x/y"].StoredBytes)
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

// recordEntry2804 records upload id's one entry, in project "p" at
// location, n bytes in objects objects, in STANDARD.
func recordEntry2804(t *testing.T, id, location string, n, objects int64) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), id, []cost.ClassUsage{{
		StorageClass: cargoconfig.StorageClassStandard, SizeBytes: n, StoredBytes: n, Objects: objects,
		Location: location}}, "us-east-1", id, "p", nil))
}

// sweep2804 runs a scuttle's record of a sweep of x//y/ in f, with cleaned
// the roots it keeps under the prefix cleaned, bound whole: it lists x//y/,
// deletes all of it, and records the deletion.
func sweep2804(t *testing.T, f *fakeBuckets, cleaned map[uploadAt]cleanedFiles) (out, errOut string) {
	t.Helper()
	ctx := context.Background()
	before, err := listObjectsUnder(ctx, f, "b", []string{"x//y/"})
	require.NoError(t, err)
	var o, e bytes.Buffer
	rec := listBeforeSweep(ctx, &e, f, "b", "x//y/", cost.CloseScuttle, before, sweptCleaned{cleaned: cleaned})
	deleted := slices.Sorted(maps.Keys(before))
	removeObjects(f, "b", deleted)
	rec.record(ctx, &o, &e, deleted)
	return o.String(), e.String()
}

// requireLeftOpenOn requires that upload id's one entry is closed in part,
// once, and left open on left bytes in objects objects.
func requireLeftOpenOn(t *testing.T, id string, left, objects int64, out string) {
	t.Helper()
	es := accrualEntryOf(t, id)
	require.Len(t, es, 1)
	require.Len(t, es[0].Closes, 1, "%s's chunk is deleted: %s", id, out)
	c := es[0].Closes[0]
	require.False(t, c.Whole, "%s's entry isn't closed whole: what its root under the prefix cleaned holds is stored", id)
	require.Equal(t, []int64{left, objects}, []int64{c.RemainingBytes, c.RemainingObjects}, "%s's entry stays open on it", id)
}

// TestDeletionRecord_AKeyUnderNestedCleanedRootsCountsOnEachUpload pins
// the #2804 review, round 3. A scuttle binds each root it keeps under the
// prefix cleaned whole (bindKeptCleaned), and W's, x/y/uploads/V/x/uploads/W/,
// is inside V's, x/y/uploads/V/. Round 1 gave a key under both to the upload
// whose root is innermost, and round 2 only when the budget store tracks
// it: each decided whose the key is, and where it decided wrong the other
// upload's entry closed without an object S3 bills, which errs low. No rule
// decides now: the key counts on each upload whose root bound whole holds
// it, V's and W's, which errs high where it is one upload's, never low.
func TestDeletionRecord_AKeyUnderNestedCleanedRootsCountsOnEachUpload(t *testing.T) {
	const (
		a = "x/y/uploads/V/files/a.txt"
		b = "x/y/uploads/V/x/uploads/W/files/b.txt"
	)
	v, w := uploadAt{prefix: "x//y", id: "V"}, uploadAt{prefix: "x//y/uploads/V/x", id: "W"}
	cleaned := bindKeptCleaned([]keptCleaned{{upload: v, root: "x/y/uploads/V/"}, {upload: w, root: "x/y/uploads/V/x/uploads/W/"}}).cleaned
	listing := map[string]listedObject{a: {size: 10}, b: {size: 6}}
	o := newUploadOwners(map[string]bool{"V": true, "W": true}).withCleaned(wholeCleanedFiles(cleaned, maps.Keys(listing)))
	assert.Equal(t, map[uploadAt]map[string]bool{v: {a: true, b: true}, w: {b: true}}, o.files, "b is a file of V's and of W's")
	// Round 5: and on the upload owners.of takes each key for, V's at x/y by
	// its root there, as its ID is tracked. A scuttle of x//y deletes
	// nothing of it, so no close is recorded for it.
	assert.Equal(t, map[uploadAt]map[string]listedObject{v: {a: {size: 10}, b: {size: 6}}, w: {b: {size: 6}},
		{prefix: "x/y", id: "V"}: {a: {size: 10}, b: {size: 6}}}, byUpload(listing, o), "and is counted for each")

	at := time.Now().Add(-time.Hour)
	reconcileStore(t)
	f := &fakeBuckets{pageSize: 1}
	f.put("b", a, 10, s3types.ObjectStorageClassStandard, at)
	f.put("b", b, 6, s3types.ObjectStorageClassStandard, at)
	f.put("b", "x//y/uploads/V/shard-0/chunk-0.tar.zst", 40, s3types.ObjectStorageClassStandard, at)
	f.put("b", "x//y/uploads/V/manifest.json.gz", 1, s3types.ObjectStorageClassStandard, at)
	f.put("b", "x//y/uploads/V/x/uploads/W/shard-0/chunk-0.tar.zst", 50, s3types.ObjectStorageClassStandard, at)
	f.put("b", "x//y/uploads/V/x/uploads/W/manifest.json.gz", 1, s3types.ObjectStorageClassStandard, at)
	recordEntry2804(t, "V", "s3://b/x//y", 50, 2)
	recordEntry2804(t, "W", "s3://b/x//y/uploads/V/x", 56, 2)
	out, errOut := sweep2804(t, f, cleaned)
	t.Log(out, errOut)
	requireLeftOpenOn(t, "V", 16, 2, out+errOut)
	requireLeftOpenOn(t, "W", 6, 1, out+errOut)
}

// TestDeletionRecord_AKeyUnderAMirrorsCleanedRootCountsOnTheOuterUpload
// pins the #2804 review, rounds 2 and 3. V, a direct upload to x//y, stored
// a mirror tree: its own file x//y/uploads/V/files/uploads/Y/
// manifest.json.gz, which is named like a manifest of an upload Y stored at
// x//y/uploads/V/files, and x/y/uploads/V/files/uploads/Y/f.txt under the
// prefix cleaned. Bound whole beside V's, Y's root there took f.txt, as the
// innermost root, though the budget store tracks no Y, so the record counted
// it for no one and V's entry closed whole while f.txt stays billed. Round 2
// left it V's then, but gave it to Y where the budget store tracks Y, and
// V's entry closed whole all the same. f.txt counts on V's entry either way
// now, and on Y's too where the store tracks it. (A scuttle's sweep doesn't
// keep Y while V's manifest is listed, sweptUploads; this pins the record's
// rule for any two such roots.)
func TestDeletionRecord_AKeyUnderAMirrorsCleanedRootCountsOnTheOuterUpload(t *testing.T) {
	const (
		mirror = "x//y/uploads/V/files/uploads/Y/manifest.json.gz"
		chunkY = "x//y/uploads/V/files/uploads/Y/shard-0/chunk-0.tar.zst"
		f      = "x/y/uploads/V/files/uploads/Y/f.txt"
	)
	v, y := uploadAt{prefix: "x//y", id: "V"}, uploadAt{prefix: "x//y/uploads/V/files", id: "Y"}
	cleaned := bindKeptCleaned([]keptCleaned{{upload: v, root: "x/y/uploads/V/"},
		{upload: y, root: "x/y/uploads/V/files/uploads/Y/"}}).cleaned
	for _, tracked := range []bool{false, true} {
		t.Run(fmt.Sprintf("Y tracked %v", tracked), func(t *testing.T) {
			ids := map[string]bool{"V": true, "Y": tracked}
			o := newUploadOwners(ids).withCleaned(wholeCleanedFiles(cleaned, slices.Values([]string{f})))
			got := byUpload(map[string]listedObject{f: {size: 7}}, o)
			assert.Contains(t, got, v, "f.txt counts on V's entry")
			assert.Contains(t, got, y, "and on Y's")

			at := time.Now().Add(-time.Hour)
			reconcileStore(t)
			fb := &fakeBuckets{pageSize: 1}
			fb.put("b", "x//y/uploads/V/manifest.json.gz", 1, s3types.ObjectStorageClassStandard, at)
			fb.put("b", "x//y/uploads/V/shard-0/chunk-0.tar.zst", 40, s3types.ObjectStorageClassStandard, at)
			fb.put("b", mirror, 3, s3types.ObjectStorageClassStandard, at)
			fb.put("b", f, 7, s3types.ObjectStorageClassStandard, at)
			record2135(t, "V", 50, 3)
			if tracked {
				fb.put("b", chunkY, 5, s3types.ObjectStorageClassStandard, at)
				recordEntry2804(t, "Y", "s3://b/x//y/uploads/V/files", 12, 2)
			}
			out, errOut := sweep2804(t, fb, cleaned)
			t.Log(out, errOut)
			requireLeftOpenOn(t, "V", 7, 1, out+errOut)
			if tracked {
				requireLeftOpenOn(t, "Y", 7, 1, out+errOut)
			}
		})
	}
}

// TestUploadOwners_ACleanedRootTwoUploadsShareCountsOnBoth pins the #2804
// review, round 3. x//y and x/./y are cleaned to one prefix, x/y, so a
// scuttle that keeps the root there of upload V stored at each binds that
// one root, x/y/uploads/V/, to both. The first upload in order took every
// key there, and the second's entry closed without them while they stay
// billed, which errs low. Each key there counts on both entries now.
func TestUploadOwners_ACleanedRootTwoUploadsShareCountsOnBoth(t *testing.T) {
	const (
		a = "x/y/uploads/V/files/a.txt"
		b = "x/y/uploads/V/files/b.txt"
	)
	v1, v2 := uploadAt{prefix: "x//y", id: "V"}, uploadAt{prefix: "x/./y", id: "V"}
	cleaned := bindKeptCleaned([]keptCleaned{{upload: v1, root: "x/y/uploads/V/"}, {upload: v2, root: "x/y/uploads/V/"}}).cleaned
	after := map[string]listedObject{a: {size: 10, class: "STANDARD"}, b: {size: 20, class: "STANDARD"}}
	o := newUploadOwners(map[string]bool{"V": true}).withCleaned(wholeCleanedFiles(cleaned, maps.Keys(after)))
	assert.Equal(t, map[uploadAt]map[string]bool{v1: {a: true, b: true}, v2: {a: true, b: true}}, o.files,
		"a and b are files of each")
	left := byUpload(after, o)
	for _, u := range []uploadAt{v1, v2} {
		chunk := u.prefix + "/uploads/V/shard-0/chunk-0.tar.zst"
		before := map[string]listedObject{chunk: {size: 40, class: "STANDARD"}, a: after[a], b: after[b]}
		d, ok := accrualDeletionOf("b", u, cost.CloseScuttle, before, left[u], map[string]bool{chunk: true}, o.files[u])
		require.True(t, ok, "%v's chunk is deleted", u)
		assert.False(t, d.Whole, "%v's entry isn't closed whole: a and b are stored", u)
		got := d.Classes["STANDARD"]
		assert.Equal(t, []int64{30, 2}, []int64{got.RemainingBytes, got.RemainingObjects}, "%v's entry stays open on both", u)
	}
}

// TestByUpload_AKeyInAWholeBoundRootCountsOnATrackedUploadNestedThere pins
// the #2804 review, round 5. byUpload gave a key under a root bound whole
// only to the uploads bound whole there, never to a tracked upload nested
// inside it that isn't bound whole: W, stored at x/y/uploads/V/x, whose
// entry records that location, inside V's root bound whole, x/y/uploads/V/.
// W's entry then closed whole while its file stays billed, which errs low.
// The key counts on W too now, as owners.of takes it for W.
func TestByUpload_AKeyInAWholeBoundRootCountsOnATrackedUploadNestedThere(t *testing.T) {
	const (
		chunk = "x/y/uploads/V/x/uploads/W/shard-0/chunk-0.tar.zst"
		f     = "x/y/uploads/V/x/uploads/W/files/f.txt"
	)
	v, w := uploadAt{prefix: "x//y", id: "V"}, uploadAt{prefix: "x/y/uploads/V/x", id: "W"}
	before := map[string]listedObject{chunk: {size: 40, class: "STANDARD"}, f: {size: 7, class: "STANDARD"}}
	after := map[string]listedObject{f: before[f]}
	cleaned := wholeCleanedFiles(bindKeptCleaned([]keptCleaned{{upload: v, root: "x/y/uploads/V/"}}).cleaned, maps.Keys(after))
	o := newUploadOwners(map[string]bool{"V": true, "W": true}, before, after).withLocated(map[uploadAt]bool{w: true}).
		withCleaned(cleaned)
	left := byUpload(after, o)
	assert.Contains(t, left[v], f, "f.txt counts on V's entry, whose root bound whole holds it")
	assert.Contains(t, left[w], f, "and on W's, which is tracked, and whose root it is in")
	d, ok := accrualDeletionOf("b", w, cost.CloseScuttle, byUpload(before, o)[w], left[w], map[string]bool{chunk: true}, o.files[w])
	require.True(t, ok, "W's chunk is deleted")
	assert.False(t, d.Whole, "W's entry isn't closed whole: f.txt is stored")
	got := d.Classes["STANDARD"]
	assert.Equal(t, []int64{7, 1}, []int64{got.RemainingBytes, got.RemainingObjects}, "W's entry stays open on f.txt")
}

// TestUploadOwners_ADeletionsCleanedFilesAreAllItsOwn pins the #2804
// review, round 3. Rounds 1 and 2 applied their rule of nested roots to the
// files a delete or a prune counts under the prefix cleaned (cleanedFilesOf)
// too, and took one an upload's manifest records from it for another's
// whose root is nested in its own, so the upload's set wasn't all of its
// files, as #2110 counts them, all or none. Those are each upload's own, as
// before: no rule of roots applies to them.
func TestUploadOwners_ADeletionsCleanedFilesAreAllItsOwn(t *testing.T) {
	const (
		a = "x/y/uploads/V/files/a.txt"
		n = "x/y/uploads/V/files/uploads/W/files/n.txt"
	)
	v, w := uploadAt{prefix: "x//y", id: "V"}, uploadAt{prefix: "x//y/uploads/V/files", id: "W"}
	cleaned := map[uploadAt]cleanedFiles{
		v: {root: "x/y/uploads/V/", at: uploadAt{prefix: "x/y", id: "V"}, files: map[string]bool{a: true, n: true}},
		w: {root: "x/y/uploads/V/files/uploads/W/", at: uploadAt{prefix: "x/y/uploads/V/files", id: "W"}, files: map[string]bool{n: true}},
	}
	for range 50 {
		o := newUploadOwners(map[string]bool{"V": true, "W": true}).withCleaned(cleaned)
		require.Equal(t, map[uploadAt]map[string]bool{v: {a: true, n: true}, w: {n: true}}, o.files,
			"each upload's files are all those it counts")
	}
}

// TestWholeCleanedFiles_VisitsEachKeyOnce pins the #2804 review, round 2,
// finding 2. withCleaned took the files of each upload bound whole from
// every key of every listing of the record, r.before's too, which holds
// none under a root under the prefix cleaned: a scan of all of them for each
// upload, 500 uploads of a scuttle over 2 million keys some 1e9 prefix
// checks. wholeCleanedFiles walks the record's keys once, finding each key's
// roots by its own "/"-ended prefixes. Round 3: it fills each binding's
// files, which every reader of them sees, and a key under two roots is a
// file of both uploads, W's f.txt of V00's too.
func TestWholeCleanedFiles_VisitsEachKeyOnce(t *testing.T) {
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

	const nested = "x/y/uploads/V00/x/uploads/W/f.txt"
	var keys []string
	want := map[uploadAt]map[string]bool{w: {nested: true}}
	keys = append(keys, nested, "x//y/uploads/V00/manifest.json.gz", "elsewhere/a.txt")
	for _, k := range kept[:20] {
		want[k.upload] = map[string]bool{}
		for j := range 5 {
			key := fmt.Sprintf("%sfiles/%d.txt", k.root, j)
			keys = append(keys, key)
			want[k.upload][key] = true
		}
	}
	want[kept[0].upload][nested] = true
	visits := 0
	seq := func(yield func(string) bool) {
		for _, k := range keys {
			visits++
			if !yield(k) {
				return
			}
		}
	}
	filled := wholeCleanedFiles(cleaned, seq)
	assert.Equal(t, len(keys), visits, "each key is visited once, not once for each upload bound whole")
	got := map[uploadAt]map[string]bool{}
	for u, c := range filled {
		got[u] = c.files
	}
	assert.Equal(t, want, got, "each upload's files are those under its root")
	for _, c := range cleaned {
		assert.Nil(t, c.files, "and the binding it is given is left as it is")
	}
	assert.Equal(t, want, newUploadOwners(tracked).withCleaned(filled).files, "as the record's owners take them")
}
