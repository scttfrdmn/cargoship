package cost

import (
	"context"
	"fmt"

	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// EgressAssumption is the assumption an egress estimate is made under: the
// data leaves AWS for the internet. Data read from S3 by EC2 in the bucket's
// region transfers nothing billable (#1391).
const EgressAssumption = "assumes the data leaves AWS for the internet; reading it from EC2 in the bucket's region transfers nothing billable"

// EgressEstimate is the cost of transferring data out of S3 to the internet
// (#1391): at list prices, net of the contract pricing and any egress waiver,
// and the savings (the embedded Amount: list_cost, net_cost, savings).
//
// The price is the first tier of AWS's internet egress (0 to 10 TB a month),
// live from the AWSDataTransfer Price List when it answers, else the built-in
// table. The tiers count all of an account's egress in a month, so the first
// tier errs high, never low. The 100 GB a month free tier isn't subtracted.
type EgressEstimate struct {
	// SizeGB is the data transferred.
	SizeGB float64 `json:"size_gb"`
	// ListPricePerGB is AWS's price, USD per GB.
	ListPricePerGB float64 `json:"list_price_per_gb"`

	pricelist.Amount

	// PriceSource is where the list price came from: aws_pricing_api or
	// fallback_pricing.
	PriceSource string `json:"price_source"`
	// DiscountsApplied names the egress discounts and waiver that applied.
	DiscountsApplied []string `json:"discounts_applied,omitempty"`
	// WaiverPercent is the share of egress waived after the discounts, 0 to
	// 100; Waiver is pricing.GDEWLabel when it is more than 0.
	WaiverPercent float64 `json:"waiver_percent,omitempty"`
	Waiver        string  `json:"waiver,omitempty"`
	// Assumes is EgressAssumption.
	Assumes string `json:"assumes"`
}

// EstimateEgressCost prices transferring sizeGB out of S3 in region to the
// internet: the list price from getDataTransferPrice("download"), net of the
// contract pricing and any egress waiver (#1391). A price from the built-in
// table is warned about on stderr, as every table price is.
func (pm *PricingManager) EstimateEgressCost(ctx context.Context, sizeGB float64, region string) (*EgressEstimate, error) {
	price, err := pm.getDataTransferPrice(ctx, "download", region)
	if err != nil {
		return nil, fmt.Errorf("data transfer out price: %w", err)
	}
	r := pm.contract.Rate("", pricingfallback.ComponentEgress, "", price)
	e := &EgressEstimate{
		SizeGB:         sizeGB,
		ListPricePerGB: price,
		Amount:         r.Cost(sizeGB),
		PriceSource:    pricingSourceLabel(pm.cachedSource(transferCacheKey("download", region))),
		WaiverPercent:  r.Waived,
		Assumes:        EgressAssumption,
	}
	if r.Override || r.Net != r.List {
		e.DiscountsApplied = r.Applied
	}
	if r.Waived > 0 {
		e.Waiver = pricelist.GDEWLabel
	}
	return e, nil
}

// WithPricingClient makes pm read live prices with client, and returns pm.
// Commands that make their own client use it; so do tests, so that none calls
// the real Price List API. A nil client reads none.
func (pm *PricingManager) WithPricingClient(client pricelist.PricingClient) *PricingManager {
	pm.pricingAPI = client
	return pm
}

// transferCacheKey is getDataTransferPrice's cache key.
func transferCacheKey(transferType, region string) string {
	return fmt.Sprintf("transfer_%s_%s", transferType, region)
}
