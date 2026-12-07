package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// gateTestManager is a cost manager over a fresh budget store that prices from
// the fallback table: the Pricing API endpoint refuses connections.
func gateTestManager(t *testing.T) *cost.Manager {
	t.Helper()
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	return mgr
}

// TestBudgetGate_CountsDirectUploadObjects is #1294 without the emulator: the
// gate asks the pipeline whether an upload will store its files directly, and
// prices one object per file when it will; the recorder prices the objects the
// upload stored.
func TestBudgetGate_CountsDirectUploadObjects(t *testing.T) {
	ctx := context.Background()
	const n = 1000
	root := t.TempDir()
	body := []byte("cargoship-test " + strings.Repeat("x", 10*1024-len("cargoship-test ")))
	for i := range n {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("f%04d.txt", i)), body, 0o600))
	}
	ia := cargoconfig.StorageClassStandardIA
	sizeGB := float64(n*len(body)) / (1 << 30)
	want := smallObjectsCost(n, ia)

	cfg := pipeline.DefaultUploadConfig()
	assert.EqualValues(t, n, gateObjects(ctx, cfg, root, n), "an automatic upload of 1,000 small files stores them directly")
	chunked := pipeline.DefaultUploadConfig()
	pipeline.RequireChunkedUpload(chunked)
	assert.Zero(t, gateObjects(ctx, chunked, root, n), "a chunked upload is priced by the 100 MB model")

	mgr := gateTestManager(t)
	require.NoError(t, mgr.SetProjectBudget("p", 0.005, 0, 0.8, 0.8))
	err := enforceBudgetCaps(ctx, mgr, "p", ia, "us-east-1", budgetLoad{sizeGB: sizeGB, objects: gateObjects(ctx, cfg, root, n)})
	var over *cost.BudgetExceededError
	require.True(t, errors.As(err, &over), "1,000 direct objects of 10 KB are over a $0.005 budget, got %v", err)
	assert.InDelta(t, want, over.AdditionalCost, 1e-9, "1,000 x 128 KB plus 1,000 PUTs")
	assert.NoError(t, enforceBudgetCaps(ctx, mgr, "p", ia, "us-east-1", budgetLoad{sizeGB: sizeGB}),
		"as one 10 MB object the same bytes are under it")

	// Several uploads are priced one by one, so a large one doesn't average
	// away the small one's per-object minimums.
	require.NoError(t, mgr.SetProjectBudget("p", 1e6, 0, 0.8, 0.8))
	require.NoError(t, mgr.SetProjectBudget("q", 0.0001, 0, 0.8, 0.8))
	big, err := mgr.EstimateOperationCost(ctx, "upload", 1, 0, ia, "us-east-1")
	require.NoError(t, err)
	err = enforceBudgetCaps(ctx, mgr, "q", ia, "us-east-1",
		budgetLoad{sizeGB: sizeGB, objects: n}, budgetLoad{sizeGB: 1})
	require.True(t, errors.As(err, &over), "got %v", err)
	assert.InDelta(t, want+big.TotalCost, over.AdditionalCost, 1e-9)

	// The recorder prices what the upload stored.
	recordUploadCost(ctx, &cobra.Command{}, "rec", string(ia), "us-east-1", "s3://bkt/rec",
		&pipeline.Result{UploadID: "u", DirectUpload: true, TotalFiles: n, TotalChunks: 1, TotalBytes: int64(n * len(body))}, int64(n*len(body)), nil)
	recorded, err := loadCostManager(ctx)
	require.NoError(t, err)
	assert.InDelta(t, want, recorded.GetReporter().GetProjectCosts("rec"), 1e-9)
}
