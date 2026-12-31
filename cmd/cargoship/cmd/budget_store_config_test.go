package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// budgetStoreHome isolates HOME, the working directory, the default budget
// store and CARGOSHIP_BUDGET_STORE for a test of where budgets are read from
// (#1330). With store set, it writes ~/.cargoship.yaml naming that store in
// cost_control.budget_store_location. It returns the default store's file.
func budgetStoreHome(t *testing.T, store string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("CARGOSHIP_BUDGET_STORE", "")
	require.NoError(t, os.Unsetenv("CARGOSHIP_BUDGET_STORE"))
	t.Chdir(t.TempDir())
	if store != "" {
		yaml := fmt.Sprintf("cost_control:\n  budget_store_location: '%s'\n", store)
		require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"), []byte(floored(yaml)), 0o600))
	}
	return filepath.Join(home, "data", "cargoship", "budgets.json")
}

// runBudgetStore runs `cargoship budget ARGS...` and returns what it wrote to
// stderr; stdout is discarded.
func runBudgetStore(t *testing.T, args ...string) string {
	t.Helper()
	var stderr bytes.Buffer
	var err error
	captureStdout(t, func() {
		b := NewBudgetCmd()
		b.SetOut(io.Discard)
		b.SetErr(&stderr)
		b.SetArgs(args)
		err = b.Execute()
	})
	require.NoError(t, err, "budget %v: %s", args, stderr.String())
	return stderr.String()
}

// TestBudgetGate_EnforcesTheConfiguredStore pins #1330: the pre-write gates of
// upload, sync, ghostship run, create upload and migrate read only
// CARGOSHIP_BUDGET_STORE or the default store. A budget set with
// `budget --store X` was never enforced unless the env var named X too.
// cost_control.budget_store_location in the config file now names the store
// they enforce from.
func TestBudgetGate_EnforcesTheConfiguredStore(t *testing.T) {
	team := filepath.Join(t.TempDir(), "team", "budgets.json")
	def := budgetStoreHome(t, team)

	runBudgetStore(t, "set", "p1330", "--volume", "0.00001", "--store", team)
	require.FileExists(t, team)

	ctx := context.Background()
	mgr, err := loadBudgetGate(ctx, io.Discard, "upload")
	require.NoError(t, err)
	require.NotNil(t, mgr)
	err = enforceAndRelease(ctx, io.Discard, mgr, "p1330", "STANDARD", "us-east-1", budgetLoad{sizeGB: 1})
	var quota *cost.VolumeQuotaExceededError
	require.True(t, errors.As(err, &quota),
		"the gate must enforce the budget in the store the config file names, got %v", err)
	assert.Equal(t, "p1330", quota.ProjectID)
	assert.NoFileExists(t, def, "the default store is not the one in use")
}

// TestBudgetStoreFlag_NoticeWhenTheGatesReadAnotherStore pins #1330's other
// half: `budget --store X` says so when the gates enforce from another store,
// so a budget can't be set somewhere nothing checks without a word.
func TestBudgetStoreFlag_NoticeWhenTheGatesReadAnotherStore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config bool // the config file names the --store file
		env    string
		notice bool
	}{
		{"default store", false, "", true},
		{"env names another file", false, "other", true},
		{"env names the same file", false, "same", false},
		{"config names the same file", true, "", false},
		{"env overrides the config", true, "other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			flagStore := filepath.Join(dir, "team.json")
			cfgStore := ""
			if tc.config {
				cfgStore = flagStore
			}
			def := budgetStoreHome(t, cfgStore)
			gateStore := def
			switch tc.env {
			case "other":
				gateStore = filepath.Join(dir, "env.json")
				t.Setenv("CARGOSHIP_BUDGET_STORE", gateStore)
			case "same":
				t.Setenv("CARGOSHIP_BUDGET_STORE", flagStore)
			}

			for _, args := range [][]string{
				{"set", "p1", "--cost", "5", "--store", flagStore},
				{"status", "p1", "--store", flagStore},
				{"list", "--store", flagStore},
			} {
				stderr := runBudgetStore(t, args...)
				if !tc.notice {
					assert.NotContains(t, stderr, "CARGOSHIP_BUDGET_STORE", "budget %v: the gates read this store", args)
					continue
				}
				for _, want := range []string{flagStore, gateStore, "CARGOSHIP_BUDGET_STORE", "cost_control.budget_store_location"} {
					assert.Contains(t, stderr, want, "budget %v must say which store the gates enforce from, and how to change it", args)
				}
			}
		})
	}
}

// TestGateBudgetStore_Precedence: CARGOSHIP_BUDGET_STORE, then the config file's
// cost_control.budget_store_location, then the default store (#1330).
func TestGateBudgetStore_Precedence(t *testing.T) {
	cfgStore := filepath.Join(t.TempDir(), "cfg.json")
	budgetStoreHome(t, cfgStore)
	got, err := gateBudgetStore()
	require.NoError(t, err)
	assert.Equal(t, cfgStore, got.spec)
	assert.Contains(t, got.source, "cost_control.budget_store_location in ")

	t.Setenv("CARGOSHIP_BUDGET_STORE", "s3://env-bucket/budgets")
	got, err = gateBudgetStore()
	require.NoError(t, err)
	assert.Equal(t, budgetStore{spec: "s3://env-bucket/budgets", source: "CARGOSHIP_BUDGET_STORE"}, got, "the env var overrides the file")

	budgetStoreHome(t, "")
	got, err = gateBudgetStore()
	require.NoError(t, err)
	assert.Empty(t, got.spec, "no env var and no key: the default store")
}

// TestGateBudgetStore_InvalidLocation: a store location the gates can't use is
// a usage error naming where it was set, and the gate refuses rather than
// enforcing nothing (#1330).
func TestGateBudgetStore_InvalidLocation(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
	}{
		{"relative path", "team/budgets.json", "relative path"},
		{"unsupported URL", "gs://bucket/budgets", "unsupported budget store"},
		{"s3 with no bucket", "s3://", "missing bucket"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budgetStoreHome(t, tc.value)
			_, err := gateBudgetStore()
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.Contains(t, err.Error(), "cost_control.budget_store_location in ")
			assert.Contains(t, err.Error(), tc.want)

			mgr, err := loadBudgetGate(context.Background(), io.Discard, "upload")
			assert.Nil(t, mgr)
			require.Error(t, err, "a store that can't be resolved must refuse, not enforce nothing")
			assert.Contains(t, err.Error(), "refusing to upload")
			assert.Equal(t, ExitUsage, ExitCode(err))
		})
	}

	t.Run("env var", func(t *testing.T) {
		budgetStoreHome(t, "")
		t.Setenv("CARGOSHIP_BUDGET_STORE", "gs://bucket/budgets")
		_, err := gateBudgetStore()
		require.Error(t, err)
		assert.Equal(t, ExitUsage, ExitCode(err))
		assert.Contains(t, err.Error(), "CARGOSHIP_BUDGET_STORE")
	})

	t.Run("home-relative path", func(t *testing.T) {
		budgetStoreHome(t, "")
		home, err := os.UserHomeDir()
		require.NoError(t, err)
		got, err := configStoreSpec("~/team/budgets.json")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, "team", "budgets.json"), got)
	})
}
