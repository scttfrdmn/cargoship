package cost

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestRecordCompletedUploadByClass: an upload stored in several classes
// (--auto-tier) is one record per class, each priced at its class's rate for
// its own bytes and objects (#1497), and the budget store keeps every one.
func TestRecordCompletedUploadByClass(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 100, 0, 0.8, 0.8))

	usage := []ClassUsage{
		{StorageClass: config.StorageClassDeepArchive, SizeBytes: 3 * gib, Objects: 30},
		{StorageClass: config.StorageClassGlacier, SizeBytes: 2 * gib, Objects: 20},
		{StorageClass: config.StorageClassStandard, SizeBytes: gib, Objects: 10},
	}
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u", usage, "us-east-1", "u", "p", nil))

	var want float64
	for _, u := range usage {
		est, err := m.EstimateOperationCost(ctx, "upload", float64(u.SizeBytes)/float64(gib), u.Objects, u.StorageClass, "us-east-1")
		require.NoError(t, err)
		want += est.TotalCost
	}

	// Saved and read back by another process: all three survive the store's
	// dedupe, which tells records apart by job, name and time.
	again, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	got := map[string]CostRecord{}
	for _, r := range again.GetReporter().SnapshotRecords() {
		got[r.StorageClass] = r
	}
	require.Len(t, got, 3, "one record per class")
	for _, u := range usage {
		r := got[string(u.StorageClass)]
		est, err := m.EstimateOperationCost(ctx, "upload", float64(u.SizeBytes)/float64(gib), u.Objects, u.StorageClass, "us-east-1")
		require.NoError(t, err)
		assert.Equal(t, u.SizeBytes, r.SizeBytes, "%s", u.StorageClass)
		assert.InDelta(t, est.TotalCost, r.Cost, 1e-12, "%s at its own rate", u.StorageClass)
		assert.Equal(t, "u", r.JobID)
		assert.Equal(t, "p", r.ProjectID)
	}
	assert.InDelta(t, want, again.GetReporter().GetProjectCosts("p"), 1e-12)

	// The one-class form is the same record.
	require.NoError(t, m.RecordCompletedUpload(ctx, "v", gib, 10, config.StorageClassStandard, "us-east-1", "v", "q", nil))
	var one []CostRecord
	for _, r := range m.GetReporter().SnapshotRecords() {
		if r.ProjectID == "q" {
			one = append(one, r)
		}
	}
	require.Len(t, one, 1)
	assert.InDelta(t, got[string(config.StorageClassStandard)].Cost, one[0].Cost, 1e-12)

	// Nothing to record is an error, not a silent no-op.
	before := len(m.GetReporter().SnapshotRecords())
	assert.Error(t, m.RecordCompletedUploadByClass(ctx, "w", nil, "us-east-1", "w", "p", nil))
	assert.Len(t, m.GetReporter().SnapshotRecords(), before)
}
