package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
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
	// #2980: the gate dates each projection by the manager's clock. The
	// window's projection keeps an upload to the window's end (#1475), so
	// two projections made at different instants differ, by more the nearer
	// the month's end. The clock steps an hour between the two gate calls
	// below, more than a slow runner's moves, so a comparison across them
	// fails on any date, and each projection is compared at its own instant.
	var now atomic.Int64
	now.Store(time.Now().UTC().UnixNano())
	mgr.SetAccrualClock(func() time.Time { return time.Unix(0, now.Load()).UTC() })
	require.NoError(t, mgr.SetProjectBudget("p", 0.005, 0, 0.8, 0.8))
	err := enforceAndRelease(ctx, io.Discard, mgr, "p", ia, "us-east-1", budgetLoad{sizeGB: sizeGB, objects: gateObjects(ctx, cfg, root, n)})
	var over *cost.BudgetExceededError
	require.True(t, errors.As(err, &over), "1,000 direct objects of 10 KB are over a $0.005 budget, got %v", err)
	// The window's projection keeps the upload to the window's end (#1475),
	// so its storage depends on the date; its requests and its storage as 1,000
	// objects against 1 don't.
	p := over.Projection
	require.NotNil(t, p)
	assert.InDelta(t, float64(n)/1000*pricingfallback.PutRequestPrice(ia), p.NewOneTime.NetCost, 1e-12, "1,000 PUTs")
	one := projectedLoads(t, mgr, ia, *p, "p", budgetLoad{sizeGB: sizeGB})
	billed := pricingfallback.BilledStorageGB(ia, n, sizeGB, smallObjectBytes/1024)
	assert.InDelta(t, billed.ClassGB/sizeGB, p.New.NetCost/one.New.NetCost, 1e-9, "1,000 x 128 KB against one 10 MB object")
	assert.Greater(t, want, one.New.Plus(one.NewOneTime).NetCost)
	assert.NoError(t, enforceAndRelease(ctx, io.Discard, mgr, "p", ia, "us-east-1", budgetLoad{sizeGB: sizeGB}),
		"as one 10 MB object the same bytes are under it")

	// Several uploads are priced one by one, so a large one doesn't average
	// away the small one's per-object minimums.
	require.NoError(t, mgr.SetProjectBudget("p", 1e6, 0, 0.8, 0.8))
	require.NoError(t, mgr.SetProjectBudget("q", 0.0001, 0, 0.8, 0.8))
	now.Add(int64(time.Hour))
	err = enforceAndRelease(ctx, io.Discard, mgr, "q", ia, "us-east-1",
		budgetLoad{sizeGB: sizeGB, objects: n}, budgetLoad{sizeGB: 1})
	require.True(t, errors.As(err, &over), "got %v", err)
	both := projectedLoads(t, mgr, ia, *over.Projection, "q", budgetLoad{sizeGB: sizeGB, objects: n}, budgetLoad{sizeGB: 1})
	assert.InDelta(t, both.New.Plus(both.NewOneTime).NetCost, over.AdditionalCost, 1e-12)
	// #2980: priced at p's instant, as p was, not at the later call's.
	small := projectedLoads(t, mgr, ia, *p, "q", budgetLoad{sizeGB: sizeGB, objects: n})
	assert.InDelta(t, p.New.NetCost, small.New.NetCost, 1e-6*p.New.NetCost, "the small upload's minimums count in full beside the large one")

	// The recorder prices what the upload stored.
	recordUploadCost(ctx, &cobra.Command{}, "rec", string(ia), "us-east-1", "s3://bkt/rec",
		&pipeline.Result{UploadID: "u", DirectUpload: true, TotalFiles: n, TotalChunks: 1, TotalBytes: int64(n * len(body))}, int64(n*len(body)), 0, nil, nil, nil)
	recorded, err := loadCostManager(ctx)
	require.NoError(t, err)
	assert.InDelta(t, want, recorded.GetReporter().GetProjectCosts("rec"), 1e-9)
}

// projectedLoads is what p's window projects at p.At for project with loads
// in class, each priced on its own as the gate prices it (NewUploadOf), and
// a resume's stored part from when it was stored (#2199).
func projectedLoads(t *testing.T, mgr *cost.Manager, class cargoconfig.StorageClass, p cost.Projection, project string, loads ...budgetLoad) cost.Projection {
	t.Helper()
	var uploads []cost.NewUpload
	var price func(l budgetLoad)
	price = func(l budgetLoad) {
		bytes := l.pricedBytes() // #1970: with the archive's allowance, as the gate prices it
		est, err := mgr.EstimateOperationCost(context.Background(), "upload", float64(bytes)/(1<<30), l.objects, class, "us-east-1")
		require.NoError(t, err)
		u, err := cost.NewUploadOf(class, bytes, est)
		require.NoError(t, err)
		u.StoredSince = l.since
		u.Small = l.smallObjects(bytes) // #2198
		uploads = append(uploads, u)
		if l.stored != nil {
			price(*l.stored)
		}
	}
	for _, l := range loads {
		price(l)
	}
	got, err := mgr.AccrualLedger().ProjectWindow(p.Window, project, false, p.At, uploads...)
	require.NoError(t, err)
	return got
}
