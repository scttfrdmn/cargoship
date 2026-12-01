package cmd

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// recordSpend records one 1 GiB upload for project in the store the budget
// gates enforce from, as an upload would.
func recordSpend(t *testing.T, project string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f1347", 1<<30, 0,
		cargoconfig.StorageClassStandard, "us-east-1", "job-"+project, project, nil))
}

// runCost runs `cargoship cost ARGS...` and returns what it printed on stdout,
// and its error.
func runCost(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		c := NewCostCmd()
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		c.SetArgs(args)
		err = c.Execute()
	})
	return out, err
}

// TestCostCommands_ReadTheConfiguredStore pins #1347: the cost subcommands
// built their manager with cost.NewManager, which reads only the local default
// store (or a local-path CARGOSHIP_BUDGET_STORE). With the store named by
// cost_control.budget_store_location, as the budget gates use since #1330, they
// reported from a different store than the one budgets are enforced from: a
// project with recorded spend was missing.
func TestCostCommands_ReadTheConfiguredStore(t *testing.T) {
	team := filepath.Join(t.TempDir(), "team", "budgets.json")
	budgetStoreHome(t, team)
	recordSpend(t, "p1347")
	require.FileExists(t, team, "the spend is recorded in the configured store")

	for _, args := range [][]string{
		{"projects", "--json"},
		{"project", "p1347", "--json"},
		// Text, not --json: one record gives a NaN that --json can't encode (#1364).
		{"burnrate", "p1347"},
	} {
		out, err := runCost(t, append(args, "--region", "us-east-1")...)
		if assert.NoError(t, err, "cost %v must find the project's spend", args) {
			assert.Contains(t, out, "p1347", "cost %v must read the store the gates enforce from", args)
		}
	}
}

// TestCostCommands_InvalidStoreIsAUsageError: a store location the cost
// commands can't use is the same usage error the gates give (#1347), not a
// fall back to the default store.
func TestCostCommands_InvalidStoreIsAUsageError(t *testing.T) {
	budgetStoreHome(t, "relative/budgets.json")
	for _, args := range [][]string{{"projects"}, {"burnrate"}} {
		_, err := runCost(t, append(args, "--region", "us-east-1")...)
		require.Error(t, err, "cost %v", args)
		assert.Equal(t, ExitUsage, ExitCode(err), "cost %v: %v", args, err)
		assert.Contains(t, err.Error(), "cost_control.budget_store_location")
	}
}
