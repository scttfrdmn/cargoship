package config

import (
	"reflect"
	"slices"
	"testing"
)

// TestReadFileSettings_BudgetStore pins #1330: cost_control.budget_store_location
// names the budget store the budget-checked commands enforce from. It is read,
// so it isn't listed with the cost_control keys that aren't.
func TestReadFileSettings_BudgetStore(t *testing.T) {
	s, err := readSettingsFromText(t, "cost_control:\n  budget_store_location: s3://team/budgets\n  max_monthly_budget: 10\n")
	if err != nil {
		t.Fatal(err)
	}
	if s.BudgetStore != "s3://team/budgets" {
		t.Errorf("BudgetStore = %q, want the configured store", s.BudgetStore)
	}
	if !reflect.DeepEqual(s.CostControl, []string{"cost_control.max_monthly_budget"}) || len(s.Unread) != 0 {
		t.Errorf("only the unread cost_control key is reported: CostControl=%v Unread=%v", s.CostControl, s.Unread)
	}
	if !slices.Contains(ReadKeys(), "cost_control.budget_store_location") {
		t.Errorf("ReadKeys() = %v must list cost_control.budget_store_location", ReadKeys())
	}
}
