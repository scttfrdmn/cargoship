package cmd

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDeletionRecord_CountsWhatIsUnderARootedRoot pins #2141 (a). Upload V,
// held rooted, has its manifest at p/uploads/V/, recording "/p", and its
// data under /p/uploads/V/, where a v0.44.0–v0.51.1 resume of a rooted state
// stored it (or, for s3://b/x//y, its files under /x/y/uploads/V/ too).
// delete deletes the objects there (#2141 section 2), but the budget store's
// record listed only V's roots under p, so it counted none of them. A delete
// S3 refused a chunk of there, which keeps the manifest, found nothing of V
// deleted and recorded nothing, which errs high; and one that kept a chunk
// there another version names, deleting the manifest, found nothing of V
// left and closed its entry whole while S3 bills that chunk, which errs low.
// The record lists V's rooted roots now (manifest.RootedUploadRoots), before
// the deletion and after it, and counts what is under them as V's.
//
// The #2583 review, I1: in the layout a release before v0.44.0 left itself,
// V's manifest is under /p/uploads/V/ too, so the record found nothing of V
// under p before the deletion, and recorded nothing even of a delete of all
// of it. N2: there a direct upload's files are at /p/uploads/V/<path>, so
// one at the top of its tree named manifest.json is at a key a final
// manifest has; it is V's file, a data object, as delete takes it
// (ownFileKeys, the #2472 review, I2).
func TestDeletionRecord_CountsWhatIsUnderARootedRoot(t *testing.T) {
	const (
		chunk0 = "/p/uploads/V/shard-0/chunk-0.tar.zst"
		chunk1 = "/p/uploads/V/shard-0/chunk-1.tar.zst"
		own    = "p/uploads/V/manifest.json.gz"
		rooted = "/p/uploads/V/manifest.json.gz"
		file   = "/x/y/uploads/V/files/a.txt"
		ownXY  = "x//y/uploads/V/manifest.json.gz"
		named  = "/p/uploads/V/manifest.json" // a source file of V's, named like a manifest
		data   = "/p/uploads/V/d/b.txt"
	)
	for _, tc := range []struct {
		name             string
		prefix, recorded string   // where V is read, and the prefix its manifest records
		stored           []string // V's objects
		files            []string // the keys V's manifest names its files at (ownFileKeys)
		deletes, deleted []string // what the delete asks to delete, and what S3 deletes
		whole            bool     // the record closes V's entry whole
		leftObjects      int64    // what V's entry is left open on, when not whole
	}{
		{name: "a delete S3 refused a chunk of under the rooted root", prefix: "p", recorded: "/p",
			stored: []string{chunk0, chunk1, own}, deletes: []string{chunk0, chunk1}, deleted: []string{chunk0}, leftObjects: 1},
		{name: "a chunk under the rooted root kept, as another version names it", prefix: "p", recorded: "/p",
			stored: []string{chunk0, chunk1, own}, deletes: []string{chunk0, own}, deleted: []string{chunk0, own}, leftObjects: 1},
		{name: "the whole upload", prefix: "p", recorded: "/p",
			stored: []string{chunk0, chunk1, own}, deletes: []string{chunk0, chunk1, own}, deleted: []string{chunk0, chunk1, own},
			whole: true},
		{name: "a direct upload's file kept under /x/y/uploads/V/", prefix: "x//y", recorded: "/x//y",
			stored: []string{"/x//y/uploads/V/files/b.txt", file, ownXY}, deletes: []string{"/x//y/uploads/V/files/b.txt", ownXY},
			deleted: []string{"/x//y/uploads/V/files/b.txt", ownXY}, leftObjects: 1},
		{name: "the whole upload, its manifest under the rooted root, as v0.43.1 stored it", prefix: "p", recorded: "/p",
			stored: []string{chunk0, chunk1, rooted}, deletes: []string{chunk0, chunk1, rooted},
			deleted: []string{chunk0, chunk1, rooted}, whole: true},
		{name: "a file named like a manifest S3 refused, its manifest under the rooted root", prefix: "p", recorded: "/p",
			stored: []string{named, data, rooted}, files: []string{named, data}, deletes: []string{named, data},
			deleted: []string{data}, leftObjects: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			reconcileStore(t)
			at := time.Now().Add(-time.Hour)
			f := &fakeBuckets{pageSize: 1}
			for _, k := range tc.stored {
				f.put("b", k, 15, s3types.ObjectStorageClassStandard, at)
			}
			mgr, err := loadCostManager(ctx)
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(ctx, "V", []cost.ClassUsage{{StorageClass: "STANDARD", SizeBytes: 30,
				StoredBytes: 30, Objects: 2, Location: cost.UploadLocation("b", tc.prefix)}}, "us-east-1", "V", "p", nil))

			u := uploadAt{prefix: tc.prefix, id: "V"}
			roots := manifest.RootedUploadRoots(&manifest.Manifest{UploadID: "V", Prefix: tc.recorded})
			require.NotEmpty(t, roots)
			var errW bytes.Buffer
			files := map[string]bool{}
			for _, k := range tc.files {
				files[k] = true
			}
			rec := listBeforeDeletionRooted(ctx, &errW, f, "b", cost.CloseDelete, []uploadAt{u}, tc.deletes, nil,
				map[uploadAt]heldRooted{u: {roots: roots, files: files}})
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", tc.deleted)
			var out bytes.Buffer
			rec.record(ctx, &out, &errW, tc.deleted)
			t.Log(out.String(), errW.String())

			e := entryV2136(t)
			require.NotEmpty(t, e.Closes, "the record closes what was deleted of V: %s", errW.String())
			last := e.Closes[len(e.Closes)-1]
			_, closed := e.ClosedAt()
			assert.Equal(t, tc.whole, closed)
			if !tc.whole {
				assert.False(t, last.Whole, "V's entry stays open on what is left under its rooted root")
				assert.Equal(t, tc.leftObjects, last.RemainingObjects)
				assert.Equal(t, 15*tc.leftObjects, last.RemainingBytes)
			}
		})
	}
}

// TestDeletionRecord_ListsNoRootedRootOfAnUploadNotHeldRooted: the delete of
// an upload that isn't held rooted, as every one this build stores, gives
// its record no rooted roots, and the record lists nothing outside its
// roots under p, so a role whose s3:ListBucket covers only p/* records it as
// before.
func TestDeletionRecord_ListsNoRootedRootOfAnUploadNotHeldRooted(t *testing.T) {
	ctx := context.Background()
	reconcileStore(t)
	f := &fakeBuckets{pageSize: 1}
	keys := []string{"p/uploads/V/shard-0/chunk-0.tar.zst", "p/uploads/V/manifest.json.gz"}
	for _, k := range keys {
		f.put("b", k, 15, s3types.ObjectStorageClassStandard, time.Now().Add(-time.Hour))
	}
	recordV2136(t, "s3://b/p")
	u := uploadAt{prefix: "p", id: "V"}
	rec := listBeforeDeletionRooted(ctx, io.Discard, f, "b", cost.CloseDelete, []uploadAt{u}, keys, nil, nil)
	require.NotNil(t, rec)
	removeObjects(f, "b", keys)
	rec.record(ctx, io.Discard, io.Discard, keys)
	assert.False(t, slices.ContainsFunc(f.listed, func(p string) bool { return strings.HasPrefix(p, "b//") }),
		"nothing under /p/ is listed: %v", f.listed)
	e := entryV2136(t)
	_, closed := e.ClosedAt()
	assert.True(t, closed)
}
