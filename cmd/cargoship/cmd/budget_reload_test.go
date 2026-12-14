package cmd

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #1441: the pre-write gate re-reads the budget store, so a long-lived agent
// (ghostship run builds its manager once) enforces the budgets and counts the
// spend other processes saved after it loaded.

// gateManager loads a cost manager on the store at path, priced offline from
// the fallback table (#731), as a separate process would.
func gateManager(t *testing.T, path string) *cost.Manager {
	t.Helper()
	dc := cargoconfig.DefaultAWSConfig()
	dc.CostControl.Pricing.UseAWSPricingAPI = false
	mgr, err := cost.NewManagerWithStoreSpec(context.Background(), &dc.CostControl, aws.Config{}, nil, path)
	if err != nil {
		t.Fatalf("NewManagerWithStoreSpec: %v", err)
	}
	return mgr
}

// gibFor is the size in GB that costs about usd a month at the fallback
// STANDARD rate.
func gibFor(usd float64) float64 { return usd / 0.023 }

// TestEnforceBudgetCaps_BudgetSetAfterLoad: a budget set after the agent built
// its manager is enforced on the agent's next cycle.
func TestEnforceBudgetCaps_BudgetSetAfterLoad(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	store := filepath.Join(t.TempDir(), "budgets.json")

	agent := gateManager(t, store)
	if err := enforceBudgetCaps(ctx, io.Discard, agent, "w1", "STANDARD", "us-east-1", budgetLoad{sizeGB: gibFor(5), objects: 1}); err != nil {
		t.Fatalf("no budget yet, so a $5 cycle passes: %v", err)
	}

	// A fixed window of today's month and more, not the calendar month: the
	// gate charges a load what it accrues to the window's end, which in the
	// last hours of a calendar month is too little to refuse.
	setWindowBudget(t, store, "w1", 0.01, fixedWindow(-1, 30))

	err := enforceBudgetCaps(ctx, io.Discard, agent, "w1", "STANDARD", "us-east-1", budgetLoad{sizeGB: gibFor(5), objects: 1})
	var be *cost.BudgetExceededError
	if !errors.As(err, &be) {
		t.Fatalf("a $5 cycle against the $0.01 budget set after the agent loaded must be refused, got: %v", err)
	}
}

// TestEnforceBudgetCaps_TwoAgentsShareTheCeiling: two agents on one store, each
// under the $1 global ceiling alone and over it together. The second to gate
// after the first recorded must be refused, and so must the first's next cycle.
func TestEnforceBudgetCaps_TwoAgentsShareTheCeiling(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	store := filepath.Join(t.TempDir(), "budgets.json")
	// A fixed window from yesterday to 30 days from today, so each $0.90 a
	// month accrues about $0.90 in it whatever the date. In the calendar
	// month, a load stored after the 14th accrues under half its monthly
	// cost, and two of them fit under $1: this test failed every month from
	// then on.
	usd := 1.0
	if _, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-1, 30)}); err != nil {
		t.Fatalf("UpdateGlobalBudget: %v", err)
	}

	a, b := gateManager(t, store), gateManager(t, store)
	load := budgetLoad{sizeGB: gibFor(0.90), objects: 1}
	sizeBytes := int64(load.sizeGB * 1024 * 1024 * 1024)

	if err := enforceBudgetCaps(ctx, io.Discard, a, "a", "STANDARD", "us-east-1", load); err != nil {
		t.Fatalf("agent A's $0.90 is under the $1 ceiling: %v", err)
	}
	if err := a.RecordCompletedUpload(ctx, "a1", sizeBytes, 1, "STANDARD", "us-east-1", "a1", "a", nil); err != nil {
		t.Fatalf("record A: %v", err)
	}

	var be *cost.BudgetExceededError
	err := enforceBudgetCaps(ctx, io.Discard, b, "b", "STANDARD", "us-east-1", load)
	if !errors.As(err, &be) {
		t.Fatalf("agent B's $0.90 on top of A's recorded $0.90 is over the $1 ceiling and must be refused, got: %v", err)
	}

	// B records anyway (it was let through before the fix); A must now see $1.80.
	if err := b.RecordCompletedUpload(ctx, "b1", sizeBytes, 1, "STANDARD", "us-east-1", "b1", "b", nil); err != nil {
		t.Fatalf("record B: %v", err)
	}
	err = enforceBudgetCaps(ctx, io.Discard, a, "a", "STANDARD", "us-east-1", budgetLoad{sizeGB: 0.001, objects: 1})
	if !errors.As(err, &be) {
		t.Fatalf("with $1.80 recorded against the $1 ceiling, agent A's next cycle must be refused, got: %v", err)
	}
}
