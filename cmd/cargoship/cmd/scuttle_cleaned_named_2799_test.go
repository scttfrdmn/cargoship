package cmd

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
// stays open on it. A root that holds no such object is named for the
// scuttle that deletes it first, as before (#2150 review, M1).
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
		const open = `This scuttle doesn't delete them, so upload "V"'s budget entry stays open on them until they are gone.`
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
