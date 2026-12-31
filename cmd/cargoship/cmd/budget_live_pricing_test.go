package cmd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// TestEnforceBudgetCaps_RequireLivePricing is cost_control.require_live_pricing
// (#1391): with a cost budget to enforce, the gate refuses an upload it would
// price from the fallback table, naming the price, the reason and what to do,
// where it used to enforce the budget on the table's price.
func TestEnforceBudgetCaps_RequireLivePricing(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	dc := cargoconfig.DefaultAWSConfig()
	// No live client: no test calls the real Price List API (#731). Every price
	// is the table's, as for a writer without pricing:GetProducts.
	dc.CostControl.Pricing.UseAWSPricingAPI = false
	dc.CostControl.RequireLivePricing = true
	mgr, err := cost.NewManager(&dc.CostControl, aws.Config{}, slog.Default())
	require.NoError(t, err)
	ctx := context.Background()

	// No cost budget: nothing to enforce, so nothing is refused.
	require.NoError(t, enforceAndRelease(ctx, io.Discard, mgr, "p", "STANDARD", "us-east-1", budgetLoad{sizeGB: 1}))

	require.NoError(t, mgr.SetProjectBudget("p", 1000, 0, 0.8, 0.8))
	err = enforceAndRelease(ctx, io.Discard, mgr, "p", "STANDARD", "us-east-1", budgetLoad{sizeGB: 1})
	var lerr *cost.LivePricingRequiredError
	require.True(t, errors.As(err, &lerr), "want *cost.LivePricingRequiredError, got %v", err)
	for _, want := range []string{
		"cost_control.require_live_pricing is set",
		"STANDARD storage",
		"this command doesn't read live prices",
		"--ignore-budget",
	} {
		assert.Contains(t, err.Error(), want)
	}

	// Off, the same upload is checked against the budget on the table's price.
	dc.CostControl.RequireLivePricing = false
	mgr, err = cost.NewManager(&dc.CostControl, aws.Config{}, slog.Default())
	require.NoError(t, err)
	require.NoError(t, enforceAndRelease(ctx, io.Discard, mgr, "p", "STANDARD", "us-east-1", budgetLoad{sizeGB: 1}))
}

// TestRequireLivePricing_ReadFromTheConfigFile: the budget gate's manager
// reads cost_control.require_live_pricing from the config file, and #989's
// note no longer calls it unread.
func TestRequireLivePricing_ReadFromTheConfigFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"),
		[]byte(floored("cost_control:\n  require_live_pricing: true\n  max_monthly_budget: 5\n")), 0o600))

	s := userSettings()
	assert.True(t, s.RequireLivePricing)
	assert.Equal(t, []string{"cost_control.max_monthly_budget"}, s.CostControl, "require_live_pricing is read")
	assert.True(t, strings.Contains(costControlNote, "require_live_pricing"))

	mgr, err := loadCostManagerAt(context.Background(), "")
	require.NoError(t, err)
	require.NoError(t, mgr.SetProjectBudget("p", 100, 0, 0.8, 0.8))
	assert.True(t, mgr.RequiresLivePricing("p"))
}

// TestRequireLivePricing_NotABoolIsRefused: a require_live_pricing that isn't
// true or false stops the command, as an unparseable file does (#1349):
// ignoring it would enforce budgets on the prices the user said not to trust.
func TestRequireLivePricing_NotABoolIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".cargoship.yaml")
	require.NoError(t, os.WriteFile(path, []byte(floored("cost_control:\n  require_live_pricing: sometimes\n")), 0o600))
	err := config.CheckConfigFile(path)
	require.Error(t, err)
	assert.ErrorIs(t, err, config.ErrUnreadableConfig)
	assert.Contains(t, err.Error(), "cost_control.require_live_pricing must be true or false")
}
