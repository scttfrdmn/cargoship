//go:build integration

package cmd

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestUploadEmulator_HasItsOwnBudgetStore: a test on the emulator records
// into a budget store of its own, and sees only its own entries there. Under
// the test binary's data directory, which is every test's, the first fleet
// sync with a project created the default store, and every upload, sync and
// resume after it recorded into it and was gated by every earlier test's
// budgets (#1931).
func TestUploadEmulator_HasItsOwnBudgetStore(t *testing.T) {
	e := newUploadEmulator(t)
	require.NotEmpty(t, sharedDataHome)
	assert.NotEqual(t, sharedDataHome, os.Getenv("XDG_DATA_HOME"), "the test binary's data directory")
	assert.False(t, budgetStoreExists(), "a store this test didn't write")

	out, err := e.upload(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1931\n"}), "own", "--project", "p")
	require.NoError(t, err, out)
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	entries := mgr.AccrualLedger().Entries
	require.NotEmpty(t, entries)
	for _, en := range entries {
		assert.Equal(t, cost.UploadLocation(e.bucket, "own"), en.Location, "only this test's upload is in its store: %s", en.UploadID)
	}

	t.Run("a second emulator keeps the test's store", func(t *testing.T) {
		own := os.Getenv("XDG_DATA_HOME")
		newUploadEmulator(t)
		assert.Equal(t, own, os.Getenv("XDG_DATA_HOME"))
		assert.True(t, budgetStoreExists())
	})
}
