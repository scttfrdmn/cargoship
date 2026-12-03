package cost

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// liveGateManager is a cost manager on a fresh store, its pricing API on with
// client, and require_live_pricing as given.
func liveGateManager(t *testing.T, client pricingAPIClient, requireLive bool) *Manager {
	t.Helper()
	t.Setenv(budgetStoreEnvOverride, t.TempDir()+"/budgets.json")
	cfg := testCostConfig()
	cfg.Pricing.UseAWSPricingAPI = true
	cfg.RequireLivePricing = requireLive
	m, err := newManagerWithStore(cfg, aws.Config{}, nil, localStore{})
	require.NoError(t, err)
	m.pricingMgr.pricingAPI = client
	return m
}

// TestCheckLivePricing is cost_control.require_live_pricing (#1391): with it
// set and a cost budget to enforce, the gate refuses an estimate priced from
// the fallback table, and one that failed, instead of enforcing the budget on
// it or letting the upload through.
func TestCheckLivePricing(t *testing.T) {
	denied := &fakePricingClient{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}}
	tests := []struct {
		name        string
		client      pricingAPIClient
		requireLive bool
		budget      bool
		class       config.StorageClass
		refused     bool
		says        string
	}{
		{"off: the table's price is enforced, as before", denied, false, true, config.StorageClassDeepArchive, false, ""},
		{"on, no cost budget: nothing to enforce", denied, true, false, config.StorageClassDeepArchive, false, ""},
		{"on, budget, API refused", denied, true, true, config.StorageClassDeepArchive, true,
			"DEEP_ARCHIVE storage: the AWS Price List API refused the request (pricing:GetProducts isn't allowed)"},
		{"on, budget, live DEEP_ARCHIVE", nil, true, true, config.StorageClassDeepArchive, false, ""},
		{"on, budget, live GLACIER (its PUT is AmazonGlacier's)", nil, true, true, config.StorageClassGlacier, false, ""},
		{"on, budget, INTELLIGENT_TIERING's monitoring fee is never live", nil, true, true, config.StorageClassIntelligentTiering, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := tt.client
			if client == nil {
				client = newRecordedPricingClient(t)
			}
			m := liveGateManager(t, client, tt.requireLive)
			if tt.budget {
				require.NoError(t, m.SetProjectBudget("p", 100, 0, 0.8, 0.8))
			}
			est, err := m.EstimateOperationCost(context.Background(), "upload", 10, 0, tt.class, "us-east-1")
			require.NoError(t, err)
			err = m.CheckLivePricing("p", est, nil)
			if !tt.refused {
				assert.NoError(t, err)
				return
			}
			var lerr *LivePricingRequiredError
			require.ErrorAs(t, err, &lerr)
			assert.Contains(t, err.Error(), "cost_control.require_live_pricing is set")
			assert.Contains(t, err.Error(), tt.says)
			assert.Contains(t, err.Error(), "verified "+pricingfallback.VerifiedOn)
		})
	}
}

// TestCheckLivePricing_FailsClosedOnAnEstimateError: the gate fails open on an
// estimate it can't make (volume is the exact gate); with
// require_live_pricing and a budget it refuses instead.
func TestCheckLivePricing_FailsClosedOnAnEstimateError(t *testing.T) {
	m := liveGateManager(t, newRecordedPricingClient(t), true)
	require.NoError(t, m.SetGlobalBudget(1000, 0, 0.8, 0.8))
	boom := errors.New("boom")
	err := m.CheckLivePricing("any", nil, boom)
	var lerr *LivePricingRequiredError
	require.ErrorAs(t, err, &lerr)
	assert.ErrorIs(t, err, boom)

	m.config.RequireLivePricing = false
	assert.NoError(t, m.CheckLivePricing("any", nil, boom))
}

// TestCostBudgetApplies: every cost limit CheckProjectBudget enforces counts;
// a limit of 0 is none (#1030).
func TestCostBudgetApplies(t *testing.T) {
	m := liveGateManager(t, newRecordedPricingClient(t), true)
	assert.False(t, m.costBudgetApplies("p"))
	require.NoError(t, m.SetProjectBudget("p", 0, 500, 0.8, 0.8)) // volume only
	assert.False(t, m.costBudgetApplies("p"))
	require.NoError(t, m.SetProjectBudget("p", 10, 0, 0.8, 0.8))
	assert.True(t, m.costBudgetApplies("p"))
	assert.False(t, m.costBudgetApplies("other"))
	m.config.MaxMonthlyBudget = 50
	assert.True(t, m.costBudgetApplies("other"))
	m.config.BudgetPeriods = []config.BudgetPeriod{{Type: config.BudgetPeriodMonthly}}
	assert.False(t, m.costBudgetApplies("other"), "a budget period with no cost cap replaces the monthly budget")
}
