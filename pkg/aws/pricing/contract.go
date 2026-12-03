package pricing

import (
	"slices"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// Contract is the user's contract pricing, cost_control.pricing (#1391): the
// discounts and fixed negotiated rates CargoShip applies on top of AWS's list
// prices. Every cost that is estimated, recorded or enforced is priced through
// one, so `estimate`, the `cost` commands and the budget gate agree. A nil or
// empty Contract changes no price.
//
// The rules:
//   - A price override replaces the list price of its class and part of the
//     bill. It is taken as already net: no discount applies on top of it.
//   - Otherwise each discount that applies takes its percent off, one after
//     another in the order listed: 10% then 20% is 28% off, not 30%.
//   - The list price stays AWS's, live when the Price List answers, so the
//     savings shown are against what AWS publishes today.
//   - An egress waiver (GDEW) takes its percent off internet egress last,
//     after any egress discount: at 100%, egress nets to $0.
type Contract struct {
	discounts []config.Discount
	overrides map[config.StorageClass]config.PriceOverride
	// waiver is the share of internet egress waived, 0 to 100.
	waiver float64
}

// GDEWLabel says how CargoShip treats egress waived under AWS's Global Data
// Egress Waiver (#1391): AWS applies the waiver at the master payer account,
// as a credit on the next month's bill.
const GDEWLabel = "waived under GDEW (applied at the payer account; credit expected next month)"

// GDEWName is the name a GDEW waiver is recorded under among the discounts
// applied.
const GDEWName = "GDEW egress waiver"

// NewContract returns cfg's contract pricing. A nil cfg is no contract.
func NewContract(cfg *config.PricingConfig) *Contract {
	if cfg == nil {
		return &Contract{}
	}
	return &Contract{discounts: slices.Clone(cfg.Discounts), overrides: cfg.PriceOverrides,
		waiver: cfg.EgressWaiver.WaivedPercent()}
}

// Empty reports whether c changes no price.
func (c *Contract) Empty() bool {
	return c == nil || (len(c.discounts) == 0 && len(c.overrides) == 0 && c.waiver == 0)
}

// EgressWaiverPercent is the share of internet egress c waives, 0 to 100.
func (c *Contract) EgressWaiverPercent() float64 {
	if c == nil {
		return 0
	}
	return c.waiver
}

// Rate is one unit price at list and net of a contract.
type Rate struct {
	// List is AWS's price.
	List float64
	// Net is the price after the contract: List less the discounts that
	// apply, or the override.
	Net float64
	// Applied names what made Net: the discounts, in order, or the override's
	// key (cost_control.pricing.price_overrides.CLASS.KEY).
	Applied []string
	// Override is set when Net is a price override.
	Override bool
	// Waived is the percent of the price an egress waiver took off, after the
	// discounts; 0 when none applies. See GDEWLabel.
	Waived float64
}

// Cost is quantity units at r: the cost at list prices and net.
func (r Rate) Cost(quantity float64) Amount {
	// The explicit conversions round each product, so the compiler can't fuse
	// one into NewAmount's subtraction (an FMA on arm64): that left a cost
	// whose list and net are equal with a tiny, nonzero saving.
	return NewAmount(float64(quantity*r.List), float64(quantity*r.Net))
}

// Verbs a contract prices requests by, for Rate.
const (
	// VerbRestoreRequest is a restore request's price, under ComponentRetrieval.
	// The retrieval_per_gb override doesn't replace it: that is per GB.
	VerbRestoreRequest = "RESTORE"
)

// overrideKey returns the price override key that replaces component's price
// for verb, "" when none can.
func overrideKey(component pricingfallback.Component, verb string) string {
	switch component {
	case pricingfallback.ComponentStorage:
		return config.OverrideStoragePerGBMonth
	case pricingfallback.ComponentRequests:
		switch requestTier(verb) {
		case "Tier1":
			return config.OverridePutPer1000
		case "Tier2":
			return config.OverrideGetPer1000
		}
	case pricingfallback.ComponentRetrieval:
		if verb != VerbRestoreRequest {
			return config.OverrideRetrievalPerGB
		}
	case pricingfallback.ComponentMonitoring:
		return config.OverrideMonitoringPer1000Objects
	}
	return "" // egress: no class to key an override by
}

// Rate returns list's rate under c for class's component price. class is ""
// for internet egress. verb picks the request override: PUT, COPY, POST and
// LIST take put_per_1000, GET and SELECT get_per_1000; VerbRestoreRequest is a
// restore request's price, which retrieval_per_gb doesn't replace. Other
// components ignore it.
func (c *Contract) Rate(class config.StorageClass, component pricingfallback.Component, verb string, list float64) Rate {
	r := Rate{List: list, Net: list}
	if c.Empty() {
		return r
	}
	if key := overrideKey(component, verb); key != "" {
		if o, ok := c.overrides[class]; ok {
			if rate, ok := o.Rate(key); ok {
				r.Net, r.Override = rate, true
				r.Applied = []string{"cost_control.pricing.price_overrides." + string(class) + "." + key}
				return r
			}
		}
	}
	for _, d := range c.discounts {
		if d.Percent <= 0 || !d.AppliesTo(class, string(component)) {
			continue
		}
		r.Net *= 1 - d.Percent/100
		r.Applied = append(r.Applied, d.Name)
	}
	if component == pricingfallback.ComponentEgress && c.waiver > 0 {
		r.Net *= 1 - c.waiver/100
		r.Waived = c.waiver
		r.Applied = append(r.Applied, GDEWName)
	}
	return r
}

// Amount is a cost at list prices and net of contract pricing (#1391). Budgets
// are enforced on NetCost; Savings is ListCost less NetCost.
type Amount struct {
	ListCost float64 `json:"list_cost"`
	NetCost  float64 `json:"net_cost"`
	Savings  float64 `json:"savings"`
}

// NewAmount is the Amount of a cost of list at list prices and net after the
// contract.
func NewAmount(list, net float64) Amount {
	return Amount{ListCost: list, NetCost: net, Savings: list - net}
}

// Plus returns a and b added.
func (a Amount) Plus(b Amount) Amount {
	return NewAmount(a.ListCost+b.ListCost, a.NetCost+b.NetCost)
}

// Times returns a scaled by f.
func (a Amount) Times(f float64) Amount {
	return NewAmount(float64(a.ListCost*f), float64(a.NetCost*f)) // rounded, as in Rate.Cost
}

// MergeNames appends to dst each name it doesn't hold yet, keeping the order
// they were first seen in.
func MergeNames(dst []string, names ...string) []string {
	for _, n := range names {
		if !slices.Contains(dst, n) {
			dst = append(dst, n)
		}
	}
	return dst
}
