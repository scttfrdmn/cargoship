package cost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBudgetStore_SaveLoadRoundTrip(t *testing.T) {
	t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))

	want := map[string]config.ProjectBudget{
		"proj-a": {ProjectID: "proj-a", MaxBudget: 100, MaxVolumeGB: 50, AlertThreshold: 0.8},
		"proj-b": {ProjectID: "proj-b", MaxBudget: 250},
	}
	require.NoError(t, saveProjectBudgets(want))

	got, err := loadProjectBudgets()
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestBudgetStore_LoadMissingFileIsEmpty(t *testing.T) {
	t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "does-not-exist.json"))

	got, err := loadProjectBudgets()
	require.NoError(t, err, "a missing store must not be an error")
	assert.Empty(t, got)
}

func TestBudgetStore_SaveOverwrites(t *testing.T) {
	t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))

	require.NoError(t, saveProjectBudgets(map[string]config.ProjectBudget{
		"proj-a": {ProjectID: "proj-a", MaxBudget: 100},
	}))
	// A second save with different contents must fully replace the first.
	require.NoError(t, saveProjectBudgets(map[string]config.ProjectBudget{
		"proj-b": {ProjectID: "proj-b", MaxBudget: 200},
	}))

	got, err := loadProjectBudgets()
	require.NoError(t, err)
	_, hasA := got["proj-a"]
	assert.False(t, hasA, "proj-a should have been overwritten")
	assert.Equal(t, float64(200), got["proj-b"].MaxBudget)
}

// TestStoreExists (#1078): callers that gate writes on budgets refuse only when
// a store exists and can't be loaded, so "exists" must be exact.
func TestStoreExists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "budgets.json")
	t.Setenv(budgetStoreEnvOverride, path)

	assert.False(t, StoreExists(""), "no local file and no s3 spec: no store")
	assert.True(t, StoreExists("s3://budgets/team"), "a configured s3 store counts")
	assert.True(t, StoreExists("s3://"), "a configured but invalid s3 spec counts")

	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
	assert.True(t, StoreExists(""), "a local file counts, parseable or not")
	assert.True(t, StoreExists(path), "a local-path spec names that file")
	assert.False(t, StoreExists(filepath.Join(dir, "other.json")),
		"a local-path spec is that file, not the default one (#1317)")
	assert.True(t, StoreExists("gs://budgets/team"), "an unparseable spec counts, so its load fails loudly")
}
