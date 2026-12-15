package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestPeriodName_IsTheNameBudgetSetTakes pins #2331 item 3: the "Project
// budget updated" log gave a fixed window as period=custom, the name it is
// stored under, which `budget set --period` refuses.
func TestPeriodName_IsTheNameBudgetSetTakes(t *testing.T) {
	for in, want := range map[config.BudgetPeriodType]string{
		config.BudgetPeriodCustom:    "fixed",
		config.BudgetPeriodMonthly:   "monthly",
		config.BudgetPeriodQuarterly: "quarterly",
		config.BudgetPeriodYearly:    "yearly",
	} {
		assert.Equal(t, want, periodName(&config.BudgetPeriod{Type: in}), "%s", in)
	}
	assert.Equal(t, "lifetime", periodName(nil))
}
