package cost

import (
	"context"
	"math"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBudgetExceededError_ShowsASubCentOverage pins #1688: the refusal's
// amounts were formatted to the cent, so an overage under a cent read
// "overage=0.00 USD" and the user couldn't see why the upload was refused.
func TestBudgetExceededError_ShowsASubCentOverage(t *testing.T) {
	e := &BudgetExceededError{ProjectID: "p", BudgetType: "project", MaxBudget: 1, CurrentSpend: 0.998,
		AdditionalCost: 0.006, ProjectedSpend: 1.004, Overage: 0.004, Currency: "USD"}
	msg := e.Error()
	assert.Contains(t, msg, "overage=0.0040 USD")
	// #3021: every amount at the overage's precision, so the projection
	// and the budget it is over read apart.
	assert.Contains(t, msg, "additional_cost=0.0060 USD")
	assert.Contains(t, msg, "projected_spend=1.0040 USD")
	assert.Contains(t, msg, "max_budget=1.0000 USD")
	assert.NotContains(t, msg, "=0.00 ")

	global := (&BudgetExceededError{BudgetType: "global", MaxBudget: 0.01, CurrentSpend: 0.0099,
		AdditionalCost: 0.00012, ProjectedSpend: 0.01002, Overage: 0.00002, Currency: "USD"}).Error()
	assert.Contains(t, global, "current_spend=0.009900 USD", "#3021: at the overage's precision")
	assert.Contains(t, global, "additional_cost=0.000120 USD")
	assert.Contains(t, global, "projected_spend=0.010020 USD, overage=0.000020 USD")
}

// TestVolumeQuotaExceededError_ShowsASmallOverage: the volume refusal had the
// same shape, to the hundredth of a GB, so a few MB over read 0.00 GB.
func TestVolumeQuotaExceededError_ShowsASmallOverage(t *testing.T) {
	msg := (&VolumeQuotaExceededError{ProjectID: "p", QuotaType: "project", MaxVolumeGB: 1, CurrentVolumeGB: 0.999,
		AdditionalGB: 0.003, ProjectedVolume: 1.002, Overage: 0.002}).Error()
	assert.Contains(t, msg, "additional_volume=0.0030 GB")
	assert.Contains(t, msg, "overage=0.0020 GB")
}

// TestCheckCostApproval_LegacyMonthlyRefusalShowsASubCentOverage: the legacy
// monthly budget's refusal read "projected $1.00, budget $1.00" for a projection
// under a cent over the budget.
func TestCheckCostApproval_LegacyMonthlyRefusalShowsASubCentOverage(t *testing.T) {
	isolateBudgetStore(t)
	cfg := testCostConfig()
	cfg.MaxMonthlyBudget = 1
	cfg.RequireApprovalOver = 100
	m, err := NewManager(cfg, aws.Config{}, nil)
	require.NoError(t, err)
	_, err = m.CheckCostApproval(context.Background(), "upload", 1.004)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "by $0.0040")
	assert.Contains(t, err.Error(), "projected $1.0040, budget $1.0000", "#3021: at the overage's precision")
}

// TestSmallAmount: to two decimals, unless that reads zero for an amount
// that isn't, which gets its first two significant digits.
func TestSmallAmount(t *testing.T) {
	for _, c := range []struct {
		v    float64
		want string
	}{
		{0, "0.00"},
		{1234.5678, "1234.57"},
		{0.01, "0.01"},
		{0.005, "0.01"},
		{0.004, "0.0040"},
		{0.0012345, "0.0012"},
		{-0.004, "-0.0040"},
		{0.000012, "0.000012"},
		{math.Inf(1), "+Inf"},
	} {
		assert.Equal(t, c.want, smallAmount(c.v), "%v", c.v)
	}
}
