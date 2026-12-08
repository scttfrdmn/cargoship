//go:build integration

package cmd

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// removeS3Mirrors removes the local copies of the S3 stores used on the HOME
// whose default store file is def, as on another machine that shares only
// the S3 store, so a command that reads one must read S3 (#1776: they were
// def itself).
func removeS3Mirrors(t *testing.T, def string) {
	t.Helper()
	require.NoError(t, os.RemoveAll(filepath.Join(filepath.Dir(def), "budget-mirrors")))
}

// TestBudgetStores_ALocalAndAnS3StoreKeepTheirOwnBudgets (#1776): on one
// HOME, a budget set in the default local store and one set in an S3 store
// (the emulator) each stay in their own store. The S3 store's write-through
// mirror was the default local store's file, so saving to the S3 store
// replaced the local store's budgets with its own, and the local store then
// read the S3 store's as its own.
func TestBudgetStores_ALocalAndAnS3StoreKeepTheirOwnBudgets(t *testing.T) {
	e := newUploadEmulator(t)
	def := budgetStoreHome(t, "")
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	store := fmt.Sprintf("s3://%s/budgets-%d", e.bucket, time.Now().UnixNano())

	runBudgetStore(t, "set", "local-p", "--cost", "100")
	runBudgetStore(t, "set", "s3-p", "--cost", "200", "--store", store)

	projects := func(path string) []string {
		t.Helper()
		data, err := os.ReadFile(path) //nolint:gosec // test-owned temp path
		require.NoError(t, err)
		var state cost.LedgerState
		require.NoError(t, json.Unmarshal(data, &state))
		return slices.Sorted(maps.Keys(state.ProjectBudgets))
	}
	assert.Equal(t, []string{"local-p"}, projects(def), "the local store keeps its own budget, and only it")
	assert.Equal(t, []string{"s3-p"}, projects(s3MirrorFile(t, def)), "the S3 store's mirror is a file of its own")
}

// s3MirrorFile is the local copy of the one S3 store used on the HOME whose
// default store file is def, once a save to the store has written it
// (#1776).
func s3MirrorFile(t *testing.T, def string) string {
	t.Helper()
	mirrors, err := filepath.Glob(filepath.Join(filepath.Dir(def), "budget-mirrors", "*", "budgets.json"))
	require.NoError(t, err)
	require.Len(t, mirrors, 1, "one S3 store's mirror")
	return mirrors[0]
}
