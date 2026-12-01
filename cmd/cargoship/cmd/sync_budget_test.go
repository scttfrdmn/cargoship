package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecordCompletedCost covers #991's recording rule: a loaded manager always
// records; without one, only a named project is recorded, so an unbudgeted
// sync never creates a budget store.
func TestRecordCompletedCost(t *testing.T) {
	ctx := context.Background()
	store := filepath.Join(t.TempDir(), "budgets.json")
	t.Setenv("CARGOSHIP_BUDGET_STORE", store)
	c := completedCost{storageClass: "STANDARD", region: "us-east-1", uploadID: "20261130-00000001", bytes: 64 << 20}

	var warn bytes.Buffer
	recordCompletedCost(ctx, &warn, nil, c)
	_, err := os.Stat(store)
	assert.True(t, os.IsNotExist(err), "an unbudgeted sync must not create a budget store")
	assert.Empty(t, warn.String())
	// Not even with the manager the gate loads when there is no store.
	gate, err := loadBudgetGate(ctx, &warn, "sync")
	require.NoError(t, err)
	recordCompletedCost(ctx, &warn, gate, c)
	_, err = os.Stat(store)
	assert.True(t, os.IsNotExist(err), "an unbudgeted sync must not create a budget store")

	b := NewBudgetCmd()
	b.SetOut(io.Discard)
	b.SetErr(io.Discard)
	b.SetArgs([]string{"set", "p1", "--volume", "10"})
	require.NoError(t, b.Execute())

	c.projectID = "p1"
	recordCompletedCost(ctx, &warn, nil, c)
	assert.Empty(t, warn.String())
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	st, err := mgr.GetProjectBudgetStatus("p1")
	require.NoError(t, err)
	assert.InDelta(t, 64.0/1024, st.CurrentVolumeGB, 1e-6, "the sync's bytes count against p1")

	// With the gate's manager, it records into that one.
	c.uploadID = "20261130-00000002"
	recordCompletedCost(ctx, &warn, mgr, c)
	st, err = mgr.GetProjectBudgetStatus("p1")
	require.NoError(t, err)
	assert.InDelta(t, 2*64.0/1024, st.CurrentVolumeGB, 1e-6)
}

func TestSyncAndResumeTakeBudgetFlags(t *testing.T) {
	s := NewSyncCmd()
	for _, f := range []string{"project", "ignore-budget"} {
		assert.NotNil(t, s.Flags().Lookup(f), "sync --%s", f)
	}
	assert.NotNil(t, NewResumeCmd().Flags().Lookup("ignore-budget"), "resume --ignore-budget")
}
