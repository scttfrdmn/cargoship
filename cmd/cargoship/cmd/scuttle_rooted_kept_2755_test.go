package cmd

import (
	"bytes"
	"context"
	"maps"
	"strconv"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseRootedSweep_KeepsARootAnotherUploadsManifestClears pins #2755.
// Upload V's manifest records p, and a chunk of V is under its rooted root
// /p/uploads/V/. A manifest of another upload, A, stored there names it at
// the size the listing shows, which anyone who may list the root and store
// objects under p can store. The sweep doesn't refuse, and gives the root
// back, the chunk credited to A at its listed size, so that the scuttle
// names it as not deleted and its record counts it on V's entries
// (heldRootedOf). A root such a manifest doesn't clear is refused as
// before, and gives nothing back.
func TestRefuseRootedSweep_KeepsARootAnotherUploadsManifestClears(t *testing.T) {
	const (
		root  = "/p/uploads/V/"
		chunk = root + "shard-0/chunk-9.tar.zst"
	)
	for _, tc := range []struct {
		name string
		size int64 // what A's manifest records of the chunk
		kept bool
	}{
		{name: "naming the chunk at its listed size", size: 8, kept: true},
		{name: "naming it at another size", size: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1000, bodies: map[string]map[string][]byte{"b": {}}}
			putBody := func(key string, data []byte) {
				f.bodies["b"][key] = data
				f.put("b", key, int64(len(data)), s3types.ObjectStorageClassStandard, time.Now().Add(-time.Hour))
			}
			at := time.Now().Add(-time.Hour)
			f.put("b", "p/uploads/V/shard-0/chunk-0.tar.zst", 1, s3types.ObjectStorageClassStandard, at)
			f.put("b", chunk, 8, s3types.ObjectStorageClassStandard, at)
			mv, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "p", SourcePath: "/src",
				TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "p/uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 1}}}).ToJSON()
			require.NoError(t, err)
			ma, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: "b", Prefix: "/p", SourcePath: "/src",
				TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/A/shard-0/chunk-9.tar.zst", CompressedSize: tc.size}}}).ToJSON()
			require.NoError(t, err)
			putBody("p/uploads/V/manifest.json", mv)
			putBody(root+manifest.ManifestFileName, ma)
			before := map[string]bool{"p/uploads/V/manifest.json": true, "p/uploads/V/shard-0/chunk-0.tar.zst": true}

			kept, err := refuseRootedSweep(context.Background(), f, fakeSweepManifests(f), "b", "p/", maps.Keys(before))
			if !tc.kept {
				require.Error(t, err)
				assert.Nil(t, kept)
				return
			}
			require.NoError(t, err)
			require.Len(t, kept, 1)
			assert.Equal(t, uploadAt{prefix: "p", id: "V"}, kept[0].upload)
			assert.Equal(t, root, kept[0].root)
			assert.Equal(t, map[string]int64{chunk: 8}, kept[0].objects, "the chunk, credited at its listed size, and not A's manifest")
			assert.Equal(t, map[uploadAt]heldRooted{{prefix: "p", id: "V"}: {roots: []string{root}, files: map[string]bool{chunk: true}}},
				heldRootedOf(kept), "what the record counts as V's")

			var out bytes.Buffer
			printKeptRooted(&out, "b", kept, true)
			for _, s := range []string{
				"Not deleted, outside the prefix",
				`upload "V" ("s3://b/p"): 1 object (8 B) under "s3://b//p/uploads/V/", which "s3://b//p/uploads/V/manifest.json", ` +
					`of upload "A" names:`,
				strconv.Quote("s3://b/" + chunk),
				`Not deleted, so upload "V"'s budget entry stays open on them until they are gone.`,
			} {
				assert.Contains(t, out.String(), s)
			}
			assert.NotContains(t, out.String(), "cargoship ", "no command deletes anything there")
			out.Reset()
			printKeptRooted(&out, "b", kept, false)
			assert.NotContains(t, out.String(), "budget entry", "with no budget store, no entry is named")
			assert.Equal(t, "1 object (8 B) of 1 upload, in rooted roots another upload's manifest names them in (see above)",
				leftStoredLine(nil, kept...))
		})
	}
}

// TestDeletionRecord_AKeptRootedRootListedApart pins the #2797 review,
// round 2. A scuttle of p deletes uploads V and W, and leaves V's rooted
// root /p/uploads/V/, which another upload's manifest there names the chunk
// of (rootedKept). The record listed that root with the prefix, in one
// listing, so one that failed after the deletion recorded nothing, and W's
// entry accrued on deleted data. It is listed on its own now, as the roots
// outside the prefix are (listOutside): listed, V's entry stays open on the
// chunk; refused, V alone is left out of the record, warned of, and W's
// entry closes.
func TestDeletionRecord_AKeptRootedRootListedApart(t *testing.T) {
	const (
		root   = "/p/uploads/V/"
		chunk9 = root + "shard-0/chunk-9.tar.zst"
	)
	gone := []string{"p/uploads/V/manifest.json", "p/uploads/V/shard-0/chunk-0.tar.zst", "p/uploads/W/manifest.json",
		"p/uploads/W/shard-0/chunk-0.tar.zst"}
	at := time.Now().Add(-48 * time.Hour)
	for _, tc := range []struct {
		name   string
		denied bool // S3 refuses the listing of V's rooted root after the deletion
	}{
		{name: "V's rooted root listed"},
		{name: "V's rooted root refused", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			for _, k := range gone {
				f.put("b", k, 10, s3types.ObjectStorageClassStandard, at)
			}
			f.put("b", chunk9, 8, s3types.ObjectStorageClassStandard, at)
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			for _, id := range []string{"V", "W"} {
				require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), id, []cost.ClassUsage{{
					StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 10, StoredBytes: 10, Objects: 1,
					Location: "s3://b/p"}}, "us-east-1", id, "p", nil))
			}
			kept := []rootedKept{{upload: uploadAt{prefix: "p", id: "V"}, root: root, objects: map[string]int64{chunk9: 8}}}

			var out, errW bytes.Buffer
			rec := listBeforeSweep(context.Background(), &errW, f, "b", "p/", cost.CloseScuttle, nil,
				sweptCleaned{rooted: heldRootedOf(kept)})
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", gone)
			if tc.denied {
				f.deniedPrefixes["b/"+root] = true
			}
			rec.record(context.Background(), &out, &errW, gone)

			w := accrualEntryOf(t, "W")
			require.Len(t, w, 1)
			_, closed := w[0].ClosedAt()
			assert.True(t, closed, "W's entry closes, whatever V's root answers:\n%s%s", out.String(), errW.String())
			v := accrualEntryOf(t, "V")
			require.Len(t, v, 1)
			if tc.denied {
				assert.Empty(t, v[0].Closes, "what is left of V can't be told, so nothing of it is closed")
				assert.Contains(t, errW.String(), `The budget store doesn't record this deletion of upload "V": listing what is left of it `+
					`under s3://b//p/uploads/V/`)
				assert.NotContains(t, errW.String(), "The budget store doesn't record this deletion:", "the rest is recorded")
				return
			}
			assert.Empty(t, errW.String())
			require.Len(t, v[0].Closes, 1, out.String())
			assert.False(t, v[0].Closes[0].Whole, "the chunk in its rooted root is still stored")
			assert.EqualValues(t, 8, v[0].Closes[0].RemainingBytes)
			assert.EqualValues(t, 1, v[0].Closes[0].RemainingObjects)
		})
	}
}

// TestDeletionRecord_ANestedKeptRootedRootIsItsOwnUploads pins the #2797
// review, round 3. V's kept rooted root is /p/uploads/V/, and W's, an upload
// stored inside V's root, /p/uploads/V/x/uploads/W/. uploadOwners.of took a
// key under W's root for the first upload of a map whose root holds it, V's
// or W's by chance, so one entry stayed open on the other's bytes while the
// other closed short. The innermost root holds it now, on every run.
func TestDeletionRecord_ANestedKeptRootedRootIsItsOwnUploads(t *testing.T) {
	const (
		vRoot = "/p/uploads/V/"
		wRoot = "/p/uploads/V/x/uploads/W/"
		v9    = vRoot + "shard-0/chunk-9.tar.zst"
		w9    = wRoot + "shard-0/chunk-9.tar.zst"
	)
	gone := []string{"p/uploads/V/manifest.json", "p/uploads/V/shard-0/chunk-0.tar.zst",
		"p/uploads/V/x/uploads/W/manifest.json", "p/uploads/V/x/uploads/W/shard-0/chunk-0.tar.zst"}
	kept := []rootedKept{
		{upload: uploadAt{prefix: "p", id: "V"}, root: vRoot, objects: map[string]int64{v9: 8}},
		{upload: uploadAt{prefix: "p/uploads/V/x", id: "W"}, root: wRoot, objects: map[string]int64{w9: 6}},
	}
	o := uploadOwners{rooted: normalizedRooted(heldRootedOf(kept))}
	for range 200 {
		u, ok := o.of(w9)
		require.True(t, ok)
		require.Equal(t, uploadAt{prefix: "p/uploads/V/x", id: "W"}, u, "W's chunk is W's")
	}
	at := time.Now().Add(-48 * time.Hour)
	for run := range 16 {
		reconcileStore(t)
		f := &fakeBuckets{pageSize: 1}
		for _, k := range gone {
			f.put("b", k, 10, s3types.ObjectStorageClassStandard, at)
		}
		f.put("b", v9, 8, s3types.ObjectStorageClassStandard, at)
		f.put("b", w9, 6, s3types.ObjectStorageClassStandard, at)
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		for id, location := range map[string]string{"V": "s3://b/p", "W": "s3://b/p/uploads/V/x"} {
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), id, []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 10, StoredBytes: 10, Objects: 1,
				Location: location}}, "us-east-1", id, "p", nil))
		}

		var out, errW bytes.Buffer
		rec := listBeforeSweep(context.Background(), &errW, f, "b", "p/", cost.CloseScuttle, nil, sweptCleaned{rooted: heldRootedOf(kept)})
		require.NotNil(t, rec, errW.String())
		removeObjects(f, "b", gone)
		rec.record(context.Background(), &out, &errW, gone)
		for id, want := range map[string]int64{"V": 8, "W": 6} {
			es := accrualEntryOf(t, id)
			require.Len(t, es, 1, "run %d", run)
			require.Len(t, es[0].Closes, 1, "run %d, %s:\n%s%s", run, id, out.String(), errW.String())
			assert.EqualValues(t, want, es[0].Closes[0].RemainingBytes, "run %d: %s's entry stays open on its own chunk", run, id)
			assert.EqualValues(t, 1, es[0].Closes[0].RemainingObjects, "run %d, %s", run, id)
		}
	}
}
