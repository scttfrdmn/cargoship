package cmd

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestRecordUploadCost_PersistsAcrossManagers verifies the #246 upload hook:
// recordUploadCost writes a completed upload's spend to the budget store, and a
// freshly loaded cost manager sees it (durable across "processes").
func TestRecordUploadCost_PersistsAcrossManagers(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	ctx := context.Background()

	cmd := &cobra.Command{}
	result := &pipeline.Result{
		UploadID:   "20260101-abc123",
		TotalBytes: 10 * 1024 * 1024 * 1024, // 10 GB
		TotalFiles: 3,
		Success:    true,
	}
	recordUploadCost(ctx, cmd, "proj-record", "STANDARD", "us-east-1", "s3://bkt/backups/", result, result.TotalBytes, 0, nil, nil, nil)

	// A fresh cost manager must see the persisted spend.
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	spend := mgr.GetReporter().GetProjectCosts("proj-record")
	assert.Greater(t, spend, 0.0, "recorded upload spend must persist and reload")
	assert.InDelta(t, 10.0, mgr.GetReporter().GetProjectVolume("proj-record"), 1e-6)
	// And its accrual entry, where the upload is stored (#1472), in one form.
	entries := mgr.AccrualLedger().Entries
	require.Len(t, entries, 1)
	assert.Equal(t, "s3://bkt/backups", entries[0].Location)
}

// smallObjectBytes is the size of each file the small-file tests write.
const smallObjectBytes = 10 * 1024

// smallObjectsCost is what n objects of smallObjectBytes cost in class at the
// fallback prices: each is billed as S3 bills it, at least the class's minimum
// size and GLACIER's and DEEP_ARCHIVE's 40 KB, 8 KB of it at STANDARD's price
// (#1528), and each is one PUT (#1294).
func smallObjectsCost(n int, class cargoconfig.StorageClass) float64 {
	sizeGB := float64(n*smallObjectBytes) / (1 << 30)
	billed := pricingfallback.BilledStorageGB(class, n, sizeGB, smallObjectBytes/1024)
	return billed.ClassGB*pricingfallback.StoragePrice(class) +
		billed.StandardGB*pricingfallback.StoragePrice(cargoconfig.StorageClassStandard) +
		float64(n)/1000*pricingfallback.PutRequestPrice(class)
}
