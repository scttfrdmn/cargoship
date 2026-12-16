package cmd

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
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

// tierStrategyHelp is upload's --tier-strategy help. Its archive prices are
// the one table's (#237, #1443): the help had GLACIER at $0.004 a GB-month,
// where the recorded Price List has $0.0036. A change to those table prices
// changes this help, so docs/gen needs `bash docs/scripts/gen-cli.sh` with it.
func tierStrategyHelp() string {
	usd := func(p float64) string { return "$" + strconv.FormatFloat(p, 'f', -1, 64) }
	return `Tier chunking strategy (requires --auto-tier):
  youngest-file: Conservative strategy - assigns tier based on youngest file per chunk (default)
  tier-aware:    Lower cost - groups files by tier before chunking, so more data reaches the colder classes

⚠️  WARNING: --auto-tier, with either strategy, can store GLACIER/DEEP_ARCHIVE objects; tier-aware puts more data there:
  • GLACIER: 90-day minimum storage (` + usd(pricingfallback.StoragePrice(cargoconfig.StorageClassGlacier)) + `/GB-month, ` +
		usd(pricingfallback.GlacierRetrievalPerGBStandard) + `/GB retrieval, 3-5hr access)
  • DEEP_ARCHIVE: 180-day minimum (` + usd(pricingfallback.StoragePrice(cargoconfig.StorageClassDeepArchive)) + `/GB-month, ` +
		usd(pricingfallback.DeepArchiveRetrievalPerGBStandard) + `/GB retrieval, 12hr access)
  • Prices are us-east-1 list prices from CargoShip's built-in table
  • Early deletion penalties apply if removed before minimum duration
  • Best for long-term archives accessed <1x per year

  See: https://github.com/scttfrdmn/cargoship/issues/168`
}

// commandCalculator is the calculator a command prices region with when it
// isn't one of the estimate stack's (#1443): `cost upload`, `lifecycle
// --estimate-size`, `migrate --dry-run`. As estimate's, each price is live from
// the AWS Price List where the credentials allow, else the built-in table's,
// said once per class, component and reason on stderr, and net of the config file's
// contract pricing. Each of those commands had a price table of its own.
func commandCalculator(ctx context.Context, stderr io.Writer, region string) *costs.Calculator {
	return createCalculatorWithRealTimePricing(ctx, "", region).
		WarnFallbacks(pricingfallback.NewNotifier(stderr, time.Now).Warn).
		WithContract(userContract())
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

// usd renders x as dollars. A figure that rounds to 0 is $0, not $-0: an
// INTELLIGENT_TIERING estimate's savings are less than its monitoring fee
// (#2444), a fraction of a cent on most sizes.
func (v listNetView) usd(x float64) string {
	if s := fmt.Sprintf("%.*f", v.digits, x); strings.Trim(s, "-0.") != "" {
		return "$" + s
	}
	return fmt.Sprintf("$%.*f", v.digits, 0.0)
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
