package cmd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestRecordResumeCost_AReconcileAfterItBooksNothingDeleted pins #2115
// review's Medium end to end: a resume's record and the deletion of what it
// deleted, then a reconcile that lists what is left. A class recorded on its
// raw size was closed in part at raw sizes, and any partial close makes an
// entry read as measured (AccrualEntry.measured), so it accrued on its raw
// remainder as if a listing had measured it, and the reconcile booked the
// fall to the size listed as deleted, early deletion with it: 100 B of 300 B
// raw that S3 stores as 200 B, or 8 GiB of 10 GiB raw stored as 2 GiB, though
// nothing was deleted between the resume and the reconcile. So did a
// measured class whose deletion was an estimate, which the resume recorded
// raw. A measured class now stays measured, closed in what S3 stores, and a
// raw class is closed in raw bytes, which leaves it raw (cost.DeletedClass.Raw).
func TestRecordResumeCost_AReconcileAfterItBooksNothingDeleted(t *testing.T) {
	const gib = int64(1) << 30
	for _, tc := range []struct {
		name string
		// raw, stored and objects are what the resume recorded of the
		// upload in GLACIER_IR (stored 0: not measured), as a reconcile then
		// lists it.
		raw, stored, objects int64
		listed               int64 // the bytes the reconcile lists, in objects objects
		replaced, swept      map[types.StorageClass]pipeline.ClassTotal
	}{
		{name: "a measured class, and a chunk deleted at what S3 stores", raw: 300, stored: 200, objects: 2, listed: 200,
			replaced: map[types.StorageClass]pipeline.ClassTotal{types.StorageClassGlacierIr: {Bytes: 4096, Stored: 200, Objects: 1}}},
		{name: "a measured class, and a chunk deleted at an estimate", raw: 300, stored: 200, objects: 2, listed: 200,
			replaced: map[types.StorageClass]pipeline.ClassTotal{
				types.StorageClassGlacierIr: {Bytes: 4096, Stored: 4096, Objects: 1, Estimated: true}}},
		{name: "a raw class, and a chunk deleted", raw: 300, objects: 2, listed: 200,
			replaced: map[types.StorageClass]pipeline.ClassTotal{types.StorageClassGlacierIr: {Bytes: 4096, Stored: 200, Objects: 1}}},
		{name: "a raw class, and an object swept", raw: 300, objects: 2, listed: 200,
			swept: map[types.StorageClass]pipeline.ClassTotal{types.StorageClassGlacierIr: {Bytes: 40, Stored: 40, Objects: 1}}},
		{name: "10 GiB stored as 2 GiB, measured, and a chunk deleted at an estimate", raw: 10 * gib, stored: 2 * gib, objects: 5,
			listed: 2 * gib, replaced: map[types.StorageClass]pipeline.ClassTotal{
				types.StorageClassGlacierIr: {Bytes: gib, Stored: gib, Objects: 1, Estimated: true}}},
		{name: "10 GiB stored as 2 GiB, raw, and a chunk deleted", raw: 10 * gib, objects: 5, listed: 2 * gib,
			replaced: map[types.StorageClass]pipeline.ClassTotal{types.StorageClassGlacierIr: {Bytes: gib, Stored: 200 << 20, Objects: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			var warn strings.Builder
			recordResumeCost(context.Background(), &warn, nil, completedCost{projectID: "p", storageClass: "GLACIER_IR",
				region: "us-east-1", uploadID: "up-r", bytes: tc.raw, stored: tc.stored, objects: tc.objects, location: "s3://b/p"},
				&pipeline.Result{ReplacedDeleted: tc.replaced, Swept: pipeline.SweepTotal{ByClass: tc.swept}})
			t.Log(warn.String())
			before := accrualEntryOf(t, "up-r")
			require.Len(t, before, 1)
			require.Len(t, before[0].Closes, 1, "the resume's deletion closes what it deleted")

			f := &fakeBuckets{pageSize: 1000}
			at := time.Now().Add(-time.Hour)
			for i := range tc.objects {
				size := tc.listed / tc.objects
				if i == tc.objects-1 {
					size = tc.listed - size*(tc.objects-1)
				}
				f.put("b", fmt.Sprintf("p/uploads/up-r/shard-0/chunk-%d.tar.zst", i), size, types.ObjectStorageClassGlacierIr, at)
			}
			f.put("b", "p/uploads/up-r/manifest.json.gz", 300, types.ObjectStorageClassStandard, at)
			out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotContains(t, out, "objects deleted", "nothing was deleted")
			after := accrualEntryOf(t, "up-r")
			require.Len(t, after, 1)
			for _, c := range after[0].Closes {
				if c.Reason == cost.CloseReconcile {
					assert.Zero(t, c.StoredBytes, "the reconcile books no bytes deleted")
					assert.Zero(t, c.Objects, "the reconcile books no objects deleted")
				}
			}
		})
	}
}
