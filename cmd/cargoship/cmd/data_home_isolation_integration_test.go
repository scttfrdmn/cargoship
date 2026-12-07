//go:build integration

package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadEmulator_HasItsOwnBudgetStore: a test on the emulator records
// into a budget store of its own. Under the test binary's data directory,
// which is every test's, the first fleet sync with a project created the
// default store, and every upload, sync and resume after it recorded into it
// and was gated by every earlier test's budgets (#1931).
func TestUploadEmulator_HasItsOwnBudgetStore(t *testing.T) {
	newUploadEmulator(t)
	require.NotEmpty(t, sharedDataHome)
	assert.NotEqual(t, sharedDataHome, os.Getenv("XDG_DATA_HOME"), "the test binary's data directory")
	assert.False(t, budgetStoreExists(), "a store this test didn't write")

	t.Run("a second emulator keeps the test's store", func(t *testing.T) {
		own := os.Getenv("XDG_DATA_HOME")
		runBudgetCmd(t, "set", "p", "--cost", "5")
		newUploadEmulator(t)
		assert.Equal(t, own, os.Getenv("XDG_DATA_HOME"))
		assert.True(t, budgetStoreExists())
	})
}
