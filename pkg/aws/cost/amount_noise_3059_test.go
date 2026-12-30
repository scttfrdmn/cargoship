package cost

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The #3059 review: floating-point noise set a refusal's precision. 0.1 +
// 0.2 is 0.30000000000000004, over a budget of 0.3 by 5.55e-17, so every
// amount read to 18 decimals: "budget $0.299999999999999989". The decimals
// are capped at six, and an amount that isn't zero but reads as zero there
// says so, "less than 0.000001": an overage never reads as none.

func TestRefusalAmounts_FloatingPointNoiseDoesntSetThePrecision(t *testing.T) {
	spend, additional, budget := 0.1, 0.2, 0.3
	projected := spend + additional // at run time: untyped constants add exactly
	over := projected - budget
	require.Positive(t, over, "the sum is over the budget")
	at := amountsAt(projected, over, budget) // as projectionText's
	assert.Equal(t, []string{"0.300000", "less than 0.000001", "0.300000"}, []string{at(projected), at(over), at(budget)})
	assert.Equal(t, "less than 0.000001", smallAmount(over))
	assert.Equal(t, "more than -0.000001", smallAmount(-over), "under zero, as near it")
	assert.Equal(t, "0.000001", smallAmount(0.0000012), "at the cap")
	assert.Equal(t, "0.300000", amountsAt(0.3, 0.00004)(0.3), "six decimals, the cap, as before")

	legacy := (&BudgetExceededError{ProjectID: "p", MaxBudget: budget, CurrentSpend: spend, AdditionalCost: additional,
		ProjectedSpend: projected, Overage: over, Currency: "USD"}).Error()
	assert.Equal(t, "project budget exceeded: project=p, max_budget=0.300000 USD, current_spend=0.100000 USD, "+
		"additional_cost=0.200000 USD, projected_spend=0.300000 USD, overage=less than 0.000001 USD", legacy)

	volume := (&VolumeQuotaExceededError{ProjectID: "p", MaxVolumeGB: budget, CurrentVolumeGB: spend, AdditionalGB: additional,
		ProjectedVolume: projected, Overage: over}).Error()
	assert.Contains(t, volume, "max_volume=0.300000 GB, current_volume=0.100000 GB, additional_volume=0.200000 GB, "+
		"projected_volume=0.300000 GB, overage=less than 0.000001 GB")
}

// TestCheckCostApproval_LegacyMonthlyRefusalUnderAMillionth: a refusal over
// by less than a millionth reads so. Floating-point noise isn't one since
// #3066, which admits 0.1 + 0.2 against 0.3 (overLimit), so the overage is a
// real one: $0.0000004 over a budget of $0.30.
func TestCheckCostApproval_LegacyMonthlyRefusalUnderAMillionth(t *testing.T) {
	isolateBudgetStore(t)
	cfg := testCostConfig()
	cfg.MaxMonthlyBudget = 0.3
	cfg.RequireApprovalOver = 100
	m, err := NewManager(cfg, aws.Config{}, nil)
	require.NoError(t, err)
	spend, additional := 0.1, 0.2
	_, err = m.CheckCostApproval(context.Background(), "upload", spend+additional) // 0.30000000000000004
	require.NoError(t, err, "#3066: over by its rounding alone isn't over")
	_, err = m.CheckCostApproval(context.Background(), "upload", 0.3000004)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operation would exceed monthly budget by less than $0.000001: projected $0.300000, "+
		"budget $0.300000")
}
