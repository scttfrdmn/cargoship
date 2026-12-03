package cmd

import (
	"fmt"
	"strings"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// costConfig is the CargoShip config every cost manager runs with: the
// defaults, with the cost_control keys the config file sets that are read
// (#1391): require_live_pricing and the contract pricing
// (cost_control.pricing.discounts and price_overrides). The budget gate, the
// spend readers, `estimate` and the `cost` commands all price through it, so a
// discount in the file reaches every estimate, record and budget. They used
// DefaultAWSConfig alone, and the file's pricing reached none of them.
func costConfig() *cargoconfig.AWSConfig {
	c := cargoconfig.DefaultAWSConfig()
	s := userSettings()
	c.CostControl.RequireLivePricing = s.RequireLivePricing
	c.CostControl.Pricing.Discounts = s.Pricing.Discounts
	c.CostControl.Pricing.PriceOverrides = s.Pricing.PriceOverrides
	c.CostControl.Pricing.EgressWaiver = s.Pricing.EgressWaiver
	return c
}

// contractConfigured reports whether the config file sets contract pricing.
func contractConfigured() bool {
	return userSettings().Pricing.HasContract()
}

// userContract is the config file's contract pricing (#1391).
func userContract() *pricingpkg.Contract {
	return pricingpkg.NewContract(&costConfig().CostControl.Pricing)
}

// listNetView renders costs at list prices and net (#1391) for text output.
// With contract pricing configured, or savings to show, a figure is its net
// cost with the list and savings beside it; otherwise just the cost, as
// before.
type listNetView struct {
	// always shows the list and savings even where they are equal, because
	// the config file sets contract pricing.
	always bool
	// digits is the number of decimals.
	digits int
}

// newListNetView is the view for figures priced with contract, or recorded
// with savings when any is true.
func newListNetView(contract bool, digits int, amounts ...pricingpkg.Amount) listNetView {
	v := listNetView{always: contract, digits: digits}
	for _, a := range amounts {
		if a.Savings != 0 {
			v.always = true
		}
	}
	return v
}

// usd renders x as dollars.
func (v listNetView) usd(x float64) string {
	return fmt.Sprintf("$%.*f", v.digits, x)
}

// note is the list and savings note put after a's net cost: "" when the view
// doesn't show them.
func (v listNetView) note(a pricingpkg.Amount) string {
	if !v.always {
		return ""
	}
	return fmt.Sprintf(" net (list %s, savings %s)", v.usd(a.ListCost), v.usd(a.Savings))
}

// text is a's net cost and its note.
func (v listNetView) text(a pricingpkg.Amount) string {
	return v.usd(a.NetCost) + v.note(a)
}

// discountsLine is the "Discounts applied" line naming names, "" for none.
func discountsLine(indent string, names []string) string {
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("%sDiscounts applied: %s\n", indent, strings.Join(names, ", "))
}
