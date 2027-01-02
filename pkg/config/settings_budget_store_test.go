package config

import (
	"slices"
	"strings"
	"testing"
)

// TestReadFileSettings_BudgetStore pins #1330: cost_control.budget_store_location
// names the budget store the budget-checked commands enforce from. It is read,
// so it isn't refused with the cost_control keys that aren't (#3171).
func TestReadFileSettings_BudgetStore(t *testing.T) {
	s, err := readSettingsFromText(t, "cost_control:\n  budget_store_location: s3://team/budgets\n")
	if err != nil {
		t.Fatal(err)
	}
	if s.BudgetStore != "s3://team/budgets" {
		t.Errorf("BudgetStore = %q, want the configured store", s.BudgetStore)
	}
	_, err = readSettingsFromText(t, "cost_control:\n  budget_store_location: s3://team/budgets\n  max_monthly_budget: 10\n")
	assertRefusedKeys(t, err, "cost_control.max_monthly_budget")
	if err != nil && strings.Contains(err.Error(), "budget_store_location") {
		t.Errorf("the refusal names the budget store, a key CargoShip reads: %v", err)
	}
	if !slices.Contains(ReadKeys(), "cost_control.budget_store_location") {
		t.Errorf("ReadKeys() = %v must list cost_control.budget_store_location", ReadKeys())
	}
}
