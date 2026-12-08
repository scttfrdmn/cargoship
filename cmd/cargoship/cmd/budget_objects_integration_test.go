//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #1294: the budget gate and the recorded cost priced every upload as one
// object per 100 MB. A direct-mode upload stores one object per file, so 1,000
// files of 10 KB in STANDARD_IA are billed as 1,000 objects of the 128 KB
// minimum plus 1,000 PUTs, and were priced as one 10 MB object and one PUT.

// gatedCost is what p, the gate's projection, charges load in class for
// project: its storage to the projection's end and its requests, net. The
// gate refuses with it as AdditionalCost (#1475), which depends on the date
// for a calendar window.
func gatedCost(t *testing.T, mgr *cost.Manager, class cargoconfig.StorageClass, p cost.Projection, project string, load budgetLoad) float64 {
	t.Helper()
	got := projectedLoads(t, mgr, class, p, project, load)
	return got.New.Plus(got.NewOneTime).NetCost
}

// dearestGated is the most gatedCost charges load in any of classes.
func dearestGated(t *testing.T, mgr *cost.Manager, classes []cargoconfig.StorageClass, p cost.Projection, project string, load budgetLoad) float64 {
	t.Helper()
	var most float64
	for _, class := range classes {
		most = max(most, gatedCost(t, mgr, class, p, project, load))
	}
	return most
}

// requirePricedPerObject requires over, the gate's refusal for project, to
// price n direct objects of src in class: what its projection charges them,
// more than as one object.
func requirePricedPerObject(t *testing.T, over *cost.BudgetExceededError, project, src string, n int64, class cargoconfig.StorageClass) {
	t.Helper()
	require.NotNil(t, over.Projection)
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	gb := treeGB(t, src)
	perObject := gatedCost(t, mgr, class, *over.Projection, project, budgetLoad{sizeGB: gb, objects: n})
	assert.InDelta(t, perObject, over.AdditionalCost, 1e-12, "the gate's projection of %d direct objects of 10 KB in %s", n, class)
	assert.Greater(t, perObject, gatedCost(t, mgr, class, *over.Projection, project, budgetLoad{sizeGB: gb}), "more than one object's")
}

// smallFilesTree writes n files of 10 KB: few and small enough that an upload
// stores them directly, one object each.
func smallFilesTree(t *testing.T, n int) string {
	t.Helper()
	const prefix = "cargoship-test "
	files := make(map[string]string, n)
	for i := range n {
		files[fmt.Sprintf("f%04d.txt", i)] = prefix + strings.Repeat("x", 10*1024-len(prefix))
	}
	return writeSourceTree(t, files)
}

// uploadWithBudget runs `cargoship upload` to STANDARD_IA with the budget gate
// on (e.upload passes --ignore-budget).
func uploadWithBudget(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) error {
	t.Helper()
	var out bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix,
		"--region", testRegion, "--quiet", "--storage-class", "STANDARD_IA"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	return c.Execute()
}

func TestUpload_DirectSmallFilesArePricedPerObject(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	// The Pricing API endpoint refuses connections, so the cost manager prices
	// from the fallback table and the expected cost is known.
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	const n = 1000
	src := smallFilesTree(t, n)
	want := smallObjectsCost(n, cargoconfig.StorageClassStandardIA)

	t.Run("recorded cost", func(t *testing.T) {
		require.NoError(t, uploadWithBudget(t, e, src, "objects-rec", "--project", "objrec"))
		var stored int
		for _, k := range e.keys(t, "objects-rec") {
			if strings.Contains(k, "/files/") {
				stored++
			}
		}
		require.Equal(t, n, stored, "the upload must store each file as its own object (direct mode)")

		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		assert.InDelta(t, want, mgr.GetReporter().GetProjectCosts("objrec"), 1e-9,
			"%d direct objects of 10 KB in STANDARD_IA: %d x 128 KB plus %d PUTs", n, n, n)
	})

	t.Run("gate", func(t *testing.T) {
		// Between the one-object estimate (about $0.00013) and the real price
		// (about $0.0115).
		runBudgetCmd(t, "set", "objgate", "--cost", "0.005")
		err := uploadWithBudget(t, e, src, "objects-gate", "--project", "objgate")
		var over *cost.BudgetExceededError
		require.True(t, errors.As(err, &over), "the gate must refuse an upload over the project budget, got %v", err)
		requirePricedPerObject(t, over, "objgate", src, n, cargoconfig.StorageClassStandardIA)
		assert.Empty(t, e.keys(t, "objects-gate"), "nothing may be written over the budget")
	})

	// A first sync uploads every file, directly too.
	t.Run("sync recorded cost", func(t *testing.T) {
		require.NoError(t, runSyncCmd(t, e, src, "objects-sync", "--project", "objsync", "--storage-class", "STANDARD_IA"))
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		assert.InDelta(t, want, mgr.GetReporter().GetProjectCosts("objsync"), 1e-9,
			"a sync of %d direct objects of 10 KB in STANDARD_IA", n)
	})

	t.Run("sync gate", func(t *testing.T) {
		runBudgetCmd(t, "set", "objsyncgate", "--cost", "0.005")
		err := runSyncCmd(t, e, src, "objects-sync-gate", "--project", "objsyncgate", "--storage-class", "STANDARD_IA")
		var over *cost.BudgetExceededError
		require.True(t, errors.As(err, &over), "the gate must refuse a sync over the project budget, got %v", err)
		requirePricedPerObject(t, over, "objsyncgate", src, n, cargoconfig.StorageClassStandardIA)
		assert.Empty(t, e.keys(t, "objects-sync-gate"), "nothing may be written over the budget")
	})
}
