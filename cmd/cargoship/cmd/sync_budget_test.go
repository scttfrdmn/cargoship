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

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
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

// TestRecordCompletedCost_RecordsTheLocation: each class's accrual entry
// records where the upload is stored (#1472, #1444 PR 4), whether c gives
// its classes or not, so a delete there closes it and reconcile checks it
// unasked. The caller's usage is left as it was.
func TestRecordCompletedCost_RecordsTheLocation(t *testing.T) {
	ctx := context.Background()
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	loc := cost.UploadLocation("bkt", "/backups/")
	usage := []cost.ClassUsage{
		{StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 64 << 20, Objects: 2},
		{StorageClass: cargoconfig.StorageClassGlacierIR, SizeBytes: 32 << 20, Objects: 1},
	}
	var warn bytes.Buffer
	recordCompletedCost(ctx, &warn, nil, completedCost{projectID: "p1", storageClass: "STANDARD", region: "us-east-1",
		uploadID: "20261207-00000001", bytes: 64 << 20, objects: 2, location: loc})
	recordCompletedCost(ctx, &warn, nil, completedCost{projectID: "p1", storageClass: "STANDARD", region: "us-east-1",
		uploadID: "20261207-00000002", bytes: 96 << 20, objects: 3, usage: usage, location: loc})
	assert.Empty(t, warn.String())
	for _, u := range usage {
		assert.Empty(t, u.Location, "the caller's usage is its own")
	}

	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	got := map[string][]string{}
	for _, e := range mgr.AccrualLedger().Entries {
		got[e.UploadID] = append(got[e.UploadID], e.Location)
	}
	assert.Equal(t, map[string][]string{
		"20261207-00000001": {"s3://bkt/backups"},
		"20261207-00000002": {"s3://bkt/backups", "s3://bkt/backups"},
	}, got)
}

func TestSyncAndResumeTakeBudgetFlags(t *testing.T) {
	s := NewSyncCmd()
	for _, f := range []string{"project", "ignore-budget"} {
		assert.NotNil(t, s.Flags().Lookup(f), "sync --%s", f)
	}
	assert.NotNil(t, NewResumeCmd().Flags().Lookup("ignore-budget"), "resume --ignore-budget")
}
