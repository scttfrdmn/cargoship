package cmd

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetStoreFlag_LocalPath pins #1317: `budget --store /path/b.json` was
// silently ignored. Any spec that wasn't s3:// selected the local store, which
// reads only CARGOSHIP_BUDGET_STORE or the default path, so the budget went to
// the default store (or the env var's file) and the named file was never
// written.
func TestBudgetStoreFlag_LocalPath(t *testing.T) {
	run := func(t *testing.T, args ...string) string {
		t.Helper()
		var err error
		out := captureStdout(t, func() {
			b := NewBudgetCmd()
			b.SetOut(io.Discard)
			b.SetErr(io.Discard)
			b.SetArgs(args)
			err = b.Execute()
		})
		require.NoError(t, err, "budget %v", args)
		return out
	}

	for _, tc := range []struct {
		name string
		env  bool // CARGOSHIP_BUDGET_STORE names another local file
	}{
		{"default store", false},
		{"env var names another file", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "xdg"))
			other := filepath.Join(dir, "xdg", "cargoship", "budgets.json") // the default store
			t.Setenv("CARGOSHIP_BUDGET_STORE", "")
			require.NoError(t, os.Unsetenv("CARGOSHIP_BUDGET_STORE"))
			if tc.env {
				other = filepath.Join(dir, "env-budgets.json")
				t.Setenv("CARGOSHIP_BUDGET_STORE", other)
			}
			flagStore := filepath.Join(dir, "team", "b.json")

			run(t, "--store", flagStore, "set", "p1", "--cost", "25", "--volume", "3")

			data, err := os.ReadFile(flagStore) //nolint:gosec // test-owned temp path
			require.NoError(t, err, "--store names the file the budget is written to")
			var state cost.LedgerState
			require.NoError(t, json.Unmarshal(data, &state))
			assert.Equal(t, 25.0, state.ProjectBudgets["p1"].MaxBudget)
			assert.NoFileExists(t, other, "the store --store didn't name must not be touched")

			assert.Contains(t, run(t, "list", "--store", flagStore), "Project: p1")
			assert.Contains(t, run(t, "list"), "No project budgets configured",
				"without --store, the other store is read, and it has no budgets")
		})
	}
}

// TestBudgetStoreFlag_UnsupportedScheme: a --store URL that isn't s3:// is a
// usage error, not a local file named after the URL (#1317).
func TestBudgetStoreFlag_UnsupportedScheme(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(dir, "budgets.json"))
	for _, spec := range []string{"gs://bucket/budgets", "S3://bucket/budgets", "s3://"} {
		b := NewBudgetCmd()
		b.SetOut(io.Discard)
		b.SetErr(io.Discard)
		b.SetArgs([]string{"--store", spec, "set", "p1", "--cost", "1"})
		var err error
		captureStdout(t, func() { err = b.Execute() })
		require.Error(t, err, "--store %q", spec)
		assert.Equal(t, ExitUsage, ExitCode(err), "--store %q: %v", spec, err)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "a refused --store writes nothing")
}
