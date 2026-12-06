package cost

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestRecordCompletedUpload_PricesStorageOnStoredBytes pins #1702's cost
// half: a chunked upload's record was priced on its raw size, the sum of its
// files, while S3 bills the compressed chunks it stores. A record is now
// priced on ClassUsage.StoredBytes when it is measured, and on the raw size
// when it isn't (0). SizeBytes and SizeGB stay raw, and so does the volume
// quota, which counts the data protected.
func TestRecordCompletedUpload_PricesStorageOnStoredBytes(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 100, 1000, 0.8, 0.8))

	usage := []ClassUsage{
		{StorageClass: config.StorageClassStandard, SizeBytes: 10 * gib, StoredBytes: 2 * gib, Objects: 20},
		{StorageClass: config.StorageClassDeepArchive, SizeBytes: 4 * gib, StoredBytes: 3 * gib, Objects: 30},
		{StorageClass: config.StorageClassGlacier, SizeBytes: 5 * gib, Objects: 50}, // not measured
	}
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u", usage, "us-east-1", "u", "p", nil))

	// As another process reads it back from the store.
	again, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	got := map[string]CostRecord{}
	for _, r := range again.GetReporter().SnapshotRecords() {
		got[r.StorageClass] = r
	}
	require.Len(t, got, len(usage))

	var rawGB float64
	for _, u := range usage {
		r := got[string(u.StorageClass)]
		priced := u.StoredBytes
		if priced == 0 {
			priced = u.SizeBytes
		}
		est, err := m.EstimateOperationCost(ctx, "upload", float64(priced)/float64(gib), u.Objects, u.StorageClass, "us-east-1")
		require.NoError(t, err)
		assert.InDelta(t, est.TotalCost, r.Cost, 1e-12, "%s: priced on what S3 stores", u.StorageClass)
		assert.Equal(t, u.SizeBytes, r.SizeBytes, "%s: the raw size stays", u.StorageClass)
		assert.InDelta(t, float64(u.SizeBytes)/float64(gib), r.SizeGB, 1e-12, "%s", u.StorageClass)
		assert.Equal(t, u.StoredBytes, r.StoredBytes, "%s: the stored size is kept beside it", u.StorageClass)
		rawGB += float64(u.SizeBytes) / float64(gib)
	}

	raw, err := m.EstimateOperationCost(ctx, "upload", 10, 20, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.Less(t, got[string(config.StorageClassStandard)].Cost, raw.TotalCost,
		"2 GiB stored for 10 GiB of data costs less than 10 GiB")
	assert.InDelta(t, rawGB, again.GetReporter().GetProjectVolume("p"), 1e-9, "the volume quota counts raw bytes")
}

// TestCostRecord_StoredBytesIsOmittedWhenNotMeasured: a record with no
// stored size, and every record written before the field, round-trips
// through the budget store unchanged.
func TestCostRecord_StoredBytesIsOmittedWhenNotMeasured(t *testing.T) {
	data, err := json.Marshal(CostRecord{SizeBytes: 5})
	require.NoError(t, err)
	assert.NotContains(t, string(data), "stored_bytes")

	data, err = json.Marshal(CostRecord{SizeBytes: 5, StoredBytes: 2})
	require.NoError(t, err)
	assert.Contains(t, string(data), `"stored_bytes":2`)
}
