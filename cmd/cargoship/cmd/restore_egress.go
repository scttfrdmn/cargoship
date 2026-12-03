package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// restoreEgressTimeout bounds the Price List lookup of an egress estimate, so
// a restore from a network that can reach S3 but not the Price List (a VPC
// with only an S3 endpoint) waits this long at most, then prices from the
// built-in table and says so.
const restoreEgressTimeout = 10 * time.Second

// newRestorePricingClient returns the AWS Price List client restore and browse
// price egress with. Tests replace it, so that no test calls the real API.
var newRestorePricingClient = func(awsCfg aws.Config) pricingpkg.PricingClient {
	c := awsCfg.Copy()
	c.Region = "us-east-1" // the Price List API's endpoint
	return pricing.NewFromConfig(c)
}

// estimateRestoreEgress prices sending bytes out of S3 in region to the
// internet, as a restore or browse that downloads them outside AWS does
// (#1391): the live AWSDataTransfer price when the credentials allow
// pricing:GetProducts, else the built-in table's (with a warning on stderr),
// net of the config file's contract pricing and egress waiver. It returns nil
// if there is nothing to price or no estimate can be made; restoring never
// depends on it.
func estimateRestoreEgress(ctx context.Context, awsCfg aws.Config, region string, bytes int64) *cost.EgressEstimate {
	if bytes <= 0 {
		return nil
	}
	cc := costConfig().CostControl
	pm, err := cost.NewPricingManager(&cc.Pricing, awsCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return nil
	}
	pm.WithPricingClient(newRestorePricingClient(awsCfg))
	ctx, cancel := context.WithTimeout(ctx, restoreEgressTimeout)
	defer cancel()
	e, err := pm.EstimateEgressCost(ctx, float64(bytes)/(1024*1024*1024), region)
	if err != nil {
		return nil
	}
	return e
}

// egressCostUSD is e's net cost, 0 for no estimate.
func egressCostUSD(e *cost.EgressEstimate) float64 {
	if e == nil {
		return 0
	}
	return e.NetCost
}

// egressLines is the text a restore or browse summary gives an egress
// estimate (#1391): the net cost, with the list and savings when they differ,
// the GDEW label when the waiver applies, and the assumption it is made under.
// "" for no estimate.
func egressLines(e *cost.EgressEstimate, region string) string {
	if e == nil {
		return ""
	}
	s := fmt.Sprintf("   Data transfer out: $%.4f USD", e.NetCost)
	if e.Savings != 0 {
		s += fmt.Sprintf(" net (list $%.4f, savings $%.4f)", e.ListCost, e.Savings)
	}
	if e.Waiver != "" {
		if e.WaiverPercent < 100 {
			s += fmt.Sprintf(", %g%% %s", e.WaiverPercent, e.Waiver)
		} else {
			s += ", " + e.Waiver
		}
	}
	s += "\n"
	s += fmt.Sprintf("                      if the data leaves AWS for the internet; to EC2 in %s it transfers nothing billable\n", region)
	return s
}
