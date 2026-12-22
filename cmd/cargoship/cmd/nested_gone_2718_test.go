package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// pinClock2718 pins the cost manager's clock (costManagerClock), which a
// local store's time, and so a reconcile's snapshot, is, to base, and
// returns a setter of it to base plus an offset.
func pinClock2718(t *testing.T, base time.Time) func(time.Duration) {
	t.Helper()
	now := base
	prev := costManagerClock
	t.Cleanup(func() { costManagerClock = prev })
	costManagerClock = func() time.Time { return now }
	return func(d time.Duration) { now = base.Add(d) }
}

// recordedAt2718 dates the entries of uploadID as recorded at at: a record
// is dated by the wall clock, not costManagerClock, and a test of the order
// of a record and a reconcile's measurement dates it so.
func recordedAt2718(t *testing.T, uploadID string, at time.Time) {
	t.Helper()
	ledger := filepath.Join(filepath.Dir(os.Getenv("CARGOSHIP_BUDGET_STORE")), "budgets.accrual.json")
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fileBytes(t, ledger), &doc))
	var entries []map[string]any
	require.NoError(t, json.Unmarshal(doc["entries"], &entries))
	n := 0
	for _, e := range entries {
		if e["upload_id"] == uploadID {
			e["start"], e["accrue_from"] = at.Format(time.RFC3339Nano), at.Format(time.RFC3339Nano)
			n++
		}
	}
	require.Positive(t, n, "an entry of %s", uploadID)
	raw, err := json.Marshal(entries)
	require.NoError(t, err)
	doc["entries"] = raw
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ledger, data, 0o600))
	for _, e := range accrualEntryOf(t, uploadID) {
		require.True(t, e.Start.Equal(at), "the store reads back")
	}
}

// deleteUnder2718 deletes from f every object of bucket under prefix.
func deleteUnder2718(f *fakeBuckets, bucket, prefix string) {
	kept := f.objects[bucket][:0]
	for _, o := range f.objects[bucket] {
		if !strings.HasPrefix(aws.ToString(o.Key), prefix) {
			kept = append(kept, o)
		}
	}
	f.objects[bucket] = kept
}

// TestBudgetReconcile_AnOuterUploadWithNothingOfItsOwnLeft pins the #2718
// review's first finding, round 2. The outer upload's entry counted the
// nested upload's chunk while that was storing it, before the nested
// upload's entry was recorded. Then every object of the outer upload's own
// is deleted, its manifest with them, and only the nested upload's are left
// under its root. The listing left them out, as the nested upload's, and
// dropped them, so the outer upload wasn't listed at all, and its entry was
// closed as gone: all 300 B booked deleted, with the early deletion of the
// nested upload's 200 B, which are stored. Before #2694 they kept the outer
// upload listed. Its entry now closes the nested chunk's share as a count
// that moved, with no early deletion, and its own chunk as deleted, with
// its early deletion.
func TestBudgetReconcile_AnOuterUploadWithNothingOfItsOwnLeft(t *testing.T) {
	reconcileStore(t)
	base := time.Now().UTC().Truncate(time.Second)
	at := pinClock2718(t, base)
	recordUploadAt(t, "p", outer2687, "s3://b/nest", cargoconfig.StorageClassStandardIA, 100, 1)
	recordedAt2718(t, outer2687, base)
	f := &fakeBuckets{pageSize: 1000}
	storeOuter2694(f, 1, base)
	f.put("b", nested2687+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, s3types.ObjectStorageClassStandardIa,
		base.Add(time.Hour))

	at(2 * time.Hour) // while the nested upload stores its chunk
	reconcileChanges(t, f, outer2687)
	require.Equal(t, [2]int64{300, 2}, openOuter2694(t), "the run while it was storing counted its chunk in the outer upload's entry")

	recordUploadAt(t, "p", inner2687, "s3://b/"+nested2687, cargoconfig.StorageClassStandardIA, 200, 1)
	recordedAt2718(t, inner2687, base.Add(4*time.Hour))
	// Every object of the outer upload's own, deleted outside CargoShip:
	// its chunk and its manifest.
	deleteUnder2718(f, "b", "nest/uploads/"+outer2687+"/shard-0/")
	deleteUnder2718(f, "b", "nest/uploads/"+outer2687+"/manifest.json.gz")

	at(6 * time.Hour)
	changes := reconcileChanges(t, f, outer2687)
	require.Len(t, changes, 1, "%+v", changes)
	c := changes[0]
	assert.Equal(t, cost.ReconcileReattributed, c.Code, c.Detail)
	assert.Equal(t, [4]int64{300, 2, 0, 0}, [4]int64{c.FromBytes, c.FromObjects, c.ToBytes, c.ToObjects})
	assert.Equal(t, [2]int64{100, 1}, [2]int64{c.DeletedBytes, c.DeletedObjects}, "only the outer upload's own chunk was deleted")
	assert.Positive(t, c.EarlyDeletion.ListCost, "and its early deletion is booked")
	assert.Contains(t, c.Detail, `objects upload "`+inner2687+`" stores inside its upload's root`)
	assert.Contains(t, c.Detail, "none of its upload's objects is stored under")
	assert.False(t, openOf(t, outer2687), "the outer upload's entry is closed")

	var closes []cost.AccrualClose
	for _, e := range accrualEntryOf(t, outer2687) {
		if e.Class == cargoconfig.StorageClassStandardIA {
			closes = e.Closes
		}
	}
	require.NotEmpty(t, closes)
	var dup int64
	for _, cl := range closes {
		if cl.Duplicate {
			dup += cl.StoredBytes
		}
	}
	assert.Equal(t, int64(200), dup, "the nested chunk's share closes as a count that moved")
	assert.Empty(t, reconcileChanges(t, f, inner2687), "the nested upload's entry stands")
	assert.Empty(t, reconcileChanges(t, f, outer2687), "a rerun changes nothing")
}
