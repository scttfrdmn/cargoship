package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// unpriceable is a storage class CargoShip doesn't model, so the gate can't
// price a load in it (cost.NewUploadOf refuses it).
const unpriceable = cargoconfig.StorageClass("REDUCED_REDUNDANCY")

// TestGate_AFailedEstimateKeepsThePricedLoads (#1987 review): a load whose
// cost can't be estimated is left out, the window is checked with every
// load that was priced, and the gate warns what it left out. The first
// failed estimate checked the window with no load at all, and said nothing,
// so 100 GiB of STANDARD, a month of it $2.30, passed a $1 budget beside
// 1 GiB that couldn't be priced, whichever came first. With data already
// stored over the budget, an upload that can't be priced is still refused.
// With no cost budget, nothing is checked, so nothing is warned of.
func TestGate_AFailedEstimateKeepsThePricedLoads(t *testing.T) {
	ctx := context.Background()
	lifetime := &cost.WindowSpec{Type: cost.WindowLifetime}
	big := budgetLoad{sizeGB: 100, objects: 1}
	bad := budgetLoad{sizeGB: 1, objects: 1, classes: []cargoconfig.StorageClass{unpriceable}}
	// warned is the gate's warning of bad.
	warned := func(t *testing.T, warn *bytes.Buffer) {
		t.Helper()
		assert.Contains(t, warn.String(), "budget check: part of this upload couldn't be priced, so the cost budget was checked without it, which errs low: ")
		assert.Contains(t, warn.String(), "1.00 GiB in REDUCED_REDUNDANCY (")
	}
	tests := []struct {
		name  string
		loads []budgetLoad
	}{
		{"the unpriced load last", []budgetLoad{big, bad}},
		{"the unpriced load first", []budgetLoad{bad, big}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _ := gateStore(t)
			setWindowBudget(t, store, "p", 1, lifetime)
			var warn bytes.Buffer
			err := enforceBudgetCaps(ctx, &warn, gateManager(t, store), "p", cargoconfig.StorageClassStandard, "us-east-1", tt.loads...)
			requireOver(t, err)
			warned(t, &warn)
		})
	}

	t.Run("data stored over the budget", func(t *testing.T) {
		store, _ := gateStore(t)
		setWindowBudget(t, store, "p", 1, lifetime)
		storeData(t, store, "p", "old", cargoconfig.StorageClassStandard, 100)
		var warn bytes.Buffer
		err := enforceBudgetCaps(ctx, &warn, gateManager(t, store), "p", cargoconfig.StorageClassStandard, "us-east-1", bad)
		text := requireOver(t, err)
		assert.Contains(t, text, "existing data alone reaches")
		warned(t, &warn)
	})

	t.Run("no cost budget", func(t *testing.T) {
		store, _ := gateStore(t)
		var warn bytes.Buffer
		require.NoError(t, enforceBudgetCaps(ctx, &warn, gateManager(t, store), "p", cargoconfig.StorageClassStandard, "us-east-1", big, bad))
		assert.Empty(t, warn.String())
	})
}
