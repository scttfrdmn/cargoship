package cmd

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// reconcileChanges runs `budget reconcile` of project p with --apply and
// --json, listing f, and returns its changes of uploadID.
func reconcileChanges(t *testing.T, f *fakeBuckets, uploadID string) []cost.ReconcileChange {
	t.Helper()
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true, jsonOutput: true})
	require.NoError(t, err, out)
	var rep cost.ReconcileReport
	require.NoError(t, json.Unmarshal([]byte(out), &rep), out)
	var changes []cost.ReconcileChange
	for _, c := range rep.Changes {
		if c.UploadID == uploadID {
			changes = append(changes, c)
		}
	}
	return changes
}

// openOuter2694 is what the outer upload's open STANDARD_IA entry counts:
// bytes and objects.
func openOuter2694(t *testing.T) [2]int64 {
	t.Helper()
	for _, e := range accrualEntryOf(t, outer2687) {
		if _, closed := e.ClosedAt(); closed || e.Class != cargoconfig.StorageClassStandardIA {
			continue
		}
		if n := len(e.Closes); n > 0 {
			return [2]int64{e.Closes[n-1].RemainingBytes, e.Closes[n-1].RemainingObjects}
		}
		return [2]int64{e.StoredBytes, e.Objects}
	}
	t.Fatalf("no open STANDARD_IA entry of %s", outer2687)
	return [2]int64{}
}

// storeOuter2694 stores the outer upload under s3://b/nest: chunks of 100
// bytes in STANDARD_IA, and its manifest, written at at.
func storeOuter2694(f *fakeBuckets, chunks int, at time.Time) {
	for i := range chunks {
		f.put("b", "nest/uploads/"+outer2687+"/shard-0/chunk-"+strconv.Itoa(i)+".tar.zst", 100, s3types.ObjectStorageClassStandardIa, at)
	}
	f.put("b", "nest/uploads/"+outer2687+"/manifest.json.gz", 10, s3types.ObjectStorageClassStandard, at)
}

// TestBudgetReconcile_ANestedUploadCountedWhileItWasStoringIsReattributed
// pins the #2718 review's third finding. A reconcile that runs while an
// upload stored inside another's root is still storing its objects, before
// its entry is recorded, counts them in the outer upload's entry: nothing
// else stands for them yet. Once the nested upload records its entry, the
// next reconcile counts them in it, and cut them from the outer upload's
// entry as deleted, booking an early deletion that didn't happen. The
// outer entry's measurement was taken after they were written and before
// the nested upload's entry was recorded, so it counted them: the cut is a
// count that moved (reattributed), with no early deletion.
func TestBudgetReconcile_ANestedUploadCountedWhileItWasStoringIsReattributed(t *testing.T) {
	reconcileStore(t)
	// #2718 review, round 2: each time is an hour from the next, well past
	// the margin for the skew of the clocks that date them
	// (reattributeMargin).
	base := time.Now().UTC().Truncate(time.Second)
	at := pinClock2718(t, base)
	recordUploadAt(t, "p", outer2687, "s3://b/nest", cargoconfig.StorageClassStandardIA, 100, 1)
	recordedAt2718(t, outer2687, base)
	written := base.Add(-time.Hour)
	f := &fakeBuckets{pageSize: 1000}
	storeOuter2694(f, 1, written)
	// The nested upload has stored its chunk, and recorded no entry yet.
	f.put("b", nested2687+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, s3types.ObjectStorageClassStandardIa, written)

	at(time.Hour)
	reconcileChanges(t, f, outer2687)
	require.Equal(t, [2]int64{300, 2}, openOuter2694(t), "the run while it was storing counted its chunk in the outer upload's entry")

	recordUploadAt(t, "p", inner2687, "s3://b/"+nested2687, cargoconfig.StorageClassStandardIA, 200, 1)
	recordedAt2718(t, inner2687, base.Add(2*time.Hour))
	at(3 * time.Hour)
	changes := reconcileChanges(t, f, outer2687)
	require.Len(t, changes, 1, "%+v", changes)
	c := changes[0]
	assert.Equal(t, cost.ReconcileReattributed, c.Code, c.Detail)
	assert.Equal(t, [4]int64{300, 2, 100, 1}, [4]int64{c.FromBytes, c.FromObjects, c.ToBytes, c.ToObjects})
	assert.Zero(t, c.DeletedBytes, "nothing was deleted")
	assert.Zero(t, c.EarlyDeletion.ListCost, "and no early deletion is booked")
	assert.Contains(t, c.Detail, `objects upload "`+inner2687+`" stores inside its upload's root`)
	assert.Contains(t, c.Detail, "none of them was deleted")
	assert.Equal(t, [2]int64{100, 1}, openOuter2694(t))

	assert.Empty(t, reconcileChanges(t, f, outer2687), "a rerun changes nothing")
}

// TestBudgetReconcile_ADeletionOfTheOuterUploadBesideANestedOneIsStillBooked
// pins the bound on a reattribution (#2718 review). The outer upload's
// entry counted the nested upload's chunk while that was storing it, and
// one of its own chunks is deleted too: only the nested chunk's share of
// the cut moved, and the deleted chunk is booked, with its early deletion.
// Once the outer entry is measured after the nested upload's entry was
// recorded, it no longer counts the nested chunk, though that was written
// before: a later deletion of its own chunk is booked whole.
func TestBudgetReconcile_ADeletionOfTheOuterUploadBesideANestedOneIsStillBooked(t *testing.T) {
	reconcileStore(t)
	base := time.Now().UTC().Truncate(time.Second) // each time an hour apart, as above
	at := pinClock2718(t, base)
	recordUploadAt(t, "p", outer2687, "s3://b/nest", cargoconfig.StorageClassStandardIA, 300, 3)
	recordedAt2718(t, outer2687, base)
	written := base.Add(-time.Hour)
	f := &fakeBuckets{pageSize: 1000}
	storeOuter2694(f, 3, written)
	f.put("b", nested2687+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, s3types.ObjectStorageClassStandardIa, written)
	at(time.Hour)
	reconcileChanges(t, f, outer2687)
	require.Equal(t, [2]int64{500, 4}, openOuter2694(t))
	recordUploadAt(t, "p", inner2687, "s3://b/"+nested2687, cargoconfig.StorageClassStandardIA, 200, 1)
	recordedAt2718(t, inner2687, base.Add(2*time.Hour))

	f.objects["b"] = f.objects["b"][1:] // the outer upload's chunk-0, deleted outside CargoShip
	at(3 * time.Hour)
	changes := reconcileChanges(t, f, outer2687)
	require.Len(t, changes, 1, "%+v", changes)
	c := changes[0]
	assert.Equal(t, cost.ReconcileReattributed, c.Code, c.Detail)
	assert.Equal(t, [4]int64{500, 4, 200, 2}, [4]int64{c.FromBytes, c.FromObjects, c.ToBytes, c.ToObjects})
	assert.Equal(t, [2]int64{100, 1}, [2]int64{c.DeletedBytes, c.DeletedObjects}, "the outer upload's own chunk was deleted")
	assert.Positive(t, c.EarlyDeletion.ListCost, "and its early deletion is booked")
	assert.Contains(t, c.Detail, "it counted more than those, and that may have been deleted")

	f.objects["b"] = f.objects["b"][1:] // its chunk-1
	at(4 * time.Hour)
	changes = reconcileChanges(t, f, outer2687)
	require.Len(t, changes, 1, "%+v", changes)
	c = changes[0]
	assert.Equal(t, cost.ReconcileResized, c.Code, "measured since the nested upload's entry was recorded: %s", c.Detail)
	assert.Equal(t, [2]int64{100, 1}, [2]int64{c.DeletedBytes, c.DeletedObjects})
	assert.Positive(t, c.EarlyDeletion.ListCost)
}
