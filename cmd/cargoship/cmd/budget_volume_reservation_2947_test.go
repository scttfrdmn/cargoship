package cmd

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// #2947 at the gate the commands call: a volume quota alone reserves the
// upload, at its files' size before compression, the measure the quota
// records, priced or not, and a later gate counts it.

// volumeQuotaStore is a budget store whose project p has a 100 GB volume
// quota and no cost budget.
func volumeQuotaStore(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "budgets.json")
	require.NoError(t, gateManager(t, store).SetProjectBudget("p", 0, 100, 0.8, 0.8))
	return store
}

// reservedVolume is the volume of the one reservation p's quota counts in
// store.
func reservedVolume(t *testing.T, store string) float64 {
	t.Helper()
	held, err := gateManager(t, store).GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, held, 1)
	return held[0].VolumeGB
}

// requireOverVolume asserts err is a volume quota's refusal.
func requireOverVolume(t *testing.T, err error) {
	t.Helper()
	var over *cost.VolumeQuotaExceededError
	require.True(t, errors.As(err, &over), "a volume quota's refusal: %v", err)
}

func TestEnforceBudgetCaps_AVolumeQuotaCountsTheUploadsInFlight(t *testing.T) {
	store := volumeQuotaStore(t)
	ctx := context.Background()
	// A chunked upload's 60 GiB: its cost is priced with the archive's
	// allowance, and the volume quota counts its files alone.
	load := budgetLoad{sizeGB: 60, objects: 1000, members: pipeline.ArchiveMembers{Files: 1000, LongestName: 40}}
	require.Greater(t, load.pricedBytes(), int64(60<<30), "its cost is priced on more than its files")

	hold, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "p", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	require.NotNil(t, hold, "a volume quota alone reserves the upload")
	defer endBudgetHold(io.Discard, hold)
	assert.Equal(t, 60.0, reservedVolume(t, store), "its files' size, as the quota records it, not what its cost is priced on")

	_, err = enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "p", "STANDARD", "us-east-1", load)
	requireOverVolume(t, err)
	assert.Contains(t, err.Error(), "current_volume=0.00 GB, reserved_volume=60.00 GB, additional_volume=60.00 GB")

	stdout, stderr, err := runSplit(t, "budget", "status", "p", "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "Reserved:          60.00 GB, by 1 of the budget gate's reservations, counted beside the volume recorded "+
		"until their records count them")
}

// An upload the gate can't price has no load to reserve for a cost budget,
// as before; its size is reserved for the volume quotas all the same.
func TestEnforceBudgetCaps_AnUnpricedUploadIsReservedForTheVolumeQuota(t *testing.T) {
	store := volumeQuotaStore(t)
	ctx := context.Background()
	bad := budgetLoad{sizeGB: 60, objects: 1, classes: []cargoconfig.StorageClass{unpriceable}}
	hold, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "p", "STANDARD", "us-east-1", bad)
	require.NoError(t, err)
	require.NotNil(t, hold)
	defer endBudgetHold(io.Discard, hold)
	assert.Equal(t, 60.0, reservedVolume(t, store), "its size, though nothing of it was priced")

	_, err = enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "p", "STANDARD", "us-east-1", bad)
	requireOverVolume(t, err)
}
