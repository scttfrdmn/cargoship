package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// restore and browse price egress live (#1391), so no test in this package
// may reach the real AWS Price List API: every test gets a client that
// refuses, and a test that wants live prices installs its own with
// withRestorePricing.
func init() {
	newRestorePricingClient = func(aws.Config) pricingpkg.PricingClient {
		return &fakeEstimatePricing{err: errors.New("the AWS Price List API is not reachable from tests")}
	}
}

// withRestorePricing makes restore and browse price egress with client for
// the rest of t.
func withRestorePricing(t *testing.T, client pricingpkg.PricingClient) {
	t.Helper()
	orig := newRestorePricingClient
	newRestorePricingClient = func(aws.Config) pricingpkg.PricingClient { return client }
	t.Cleanup(func() { newRestorePricingClient = orig })
}

const gdewConfig = "cost_control:\n  pricing:\n    egress_waiver:\n      program: gdew\n"

// TestEstimateRestoreEgress_GDEW: 100 GiB out of us-east-1 at the recorded
// AWSDataTransfer price ($0.09) is $9 at list, and under GDEW $0 net.
func TestEstimateRestoreEgress_GDEW(t *testing.T) {
	client := recordedEstimatePricing(t) // before the chdir below
	unparseableConfigHome(t, gdewConfig)
	withRestorePricing(t, client)
	e := estimateRestoreEgress(context.Background(), aws.Config{}, "us-east-1", 100*1024*1024*1024)
	require.NotNil(t, e)
	assert.InDelta(t, 9, e.ListCost, 1e-9)
	assert.Zero(t, e.NetCost)
	assert.InDelta(t, 9, e.Savings, 1e-9)
	assert.Equal(t, "aws_pricing_api", e.PriceSource)
	assert.Equal(t, pricingpkg.GDEWLabel, e.Waiver)
	assert.Equal(t, cost.EgressAssumption, e.Assumes)

	assert.Equal(t, "   Data transfer out: $0.0000 USD net (list $9.0000, savings $9.0000), "+
		"waived under GDEW (applied at the payer account; credit expected next month)\n"+
		"                      if the data leaves AWS for the internet; to EC2 in us-east-1 it transfers nothing billable\n",
		egressLines(e, "us-east-1"))
}

// TestEstimateRestoreEgress_NoWaiver: without a waiver the egress is the list
// price, with the assumption it is made under.
func TestEstimateRestoreEgress_NoWaiver(t *testing.T) {
	client := recordedEstimatePricing(t) // before the chdir below
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	withRestorePricing(t, client)
	e := estimateRestoreEgress(context.Background(), aws.Config{}, "us-east-1", 10*1024*1024*1024)
	require.NotNil(t, e)
	assert.InDelta(t, 0.9, e.NetCost, 1e-9)
	assert.Equal(t, "   Data transfer out: $0.9000 USD\n"+
		"                      if the data leaves AWS for the internet; to EC2 in us-east-1 it transfers nothing billable\n",
		egressLines(e, "us-east-1"))
}

// TestEstimateRestoreEgress_PartialWaiver: a payer that passes on part of the
// credit; the text gives the percent.
func TestEstimateRestoreEgress_PartialWaiver(t *testing.T) {
	client := recordedEstimatePricing(t) // before the chdir below
	unparseableConfigHome(t, "cost_control:\n  pricing:\n    egress_waiver: {program: gdew, percent: 60}\n")
	withRestorePricing(t, client)
	e := estimateRestoreEgress(context.Background(), aws.Config{}, "us-east-1", 10*1024*1024*1024)
	require.NotNil(t, e)
	assert.InDelta(t, 0.36, e.NetCost, 1e-9)
	assert.Contains(t, egressLines(e, "us-east-1"),
		"$0.3600 USD net (list $0.9000, savings $0.5400), 60% waived under GDEW (applied at the payer account; credit expected next month)")
}

// TestEstimateRestoreEgress_TableWhenRefused: without pricing:GetProducts the
// price is the built-in table's, said on stderr.
func TestEstimateRestoreEgress_TableWhenRefused(t *testing.T) {
	unparseableConfigHome(t, gdewConfig)
	var stderr bytes.Buffer
	restore := pricingfallback.SetWarningOutput(&stderr)
	defer restore()
	e := estimateRestoreEgress(context.Background(), aws.Config{}, "us-east-1", 1024*1024*1024)
	require.NotNil(t, e)
	assert.Equal(t, pricingfallback.InternetEgressUSDPerGB, e.ListPricePerGB)
	assert.Equal(t, "fallback_pricing", e.PriceSource)
	assert.Contains(t, stderr.String(), "pricing: internet egress priced from CargoShip's built-in table")
}

// TestEstimateRestoreEgress_Nothing: no bytes, no estimate, no lines.
func TestEstimateRestoreEgress_Nothing(t *testing.T) {
	assert.Nil(t, estimateRestoreEgress(context.Background(), aws.Config{}, "us-east-1", 0))
	assert.Empty(t, egressLines(nil, "us-east-1"))
	assert.Zero(t, egressCostUSD(nil))
}
