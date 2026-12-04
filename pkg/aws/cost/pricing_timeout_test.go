package cost

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// hangingPricingClient is a Price List endpoint that accepts every request and
// never answers: each call returns only when its context ends.
type hangingPricingClient struct{}

func (hangingPricingClient) GetProducts(ctx context.Context, _ *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestEstimateArchivalCost_PriceListThatNeverAnswers (#1528): the gate's Price
// List lookups ran on the caller's context, and neither the gate nor upload
// gives it a deadline, so an endpoint that never answered held the estimate,
// and the upload waiting on it, forever. Each lookup is bounded now, as the
// estimate stack's fetch is (pricelist.FetchTimeout), and a lookup that times
// out falls back to the table, saying why.
func TestEstimateArchivalCost_PriceListThatNeverAnswers(t *testing.T) {
	pm := newTestPricingManager(t, hangingPricingClient{})
	pm.queryTimeout = 20 * time.Millisecond
	var warned []pricingfallback.Fallback
	pm.warn = func(f pricingfallback.Fallback) { warned = append(warned, f) }

	type result struct {
		est *CostEstimate
		err error
	}
	done := make(chan result, 1)
	go func() {
		est, err := pm.EstimateArchivalCost(context.Background(), 1, 0, config.StorageClassStandard, "us-east-1")
		done <- result{est, err}
	}()

	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the estimate is still waiting on a Price List that never answers")
	}
	require.NoError(t, r.err)
	assert.InDelta(t, pricingfallback.StoragePrice(config.StorageClassStandard), r.est.StorageCost, 1e-9,
		"1 GB of STANDARD, at the table's price")
	require.NotEmpty(t, warned)
	for _, f := range warned {
		assert.Equal(t, pricingfallback.ReasonUnreachable, f.Reason, "%s", f.Describe())
		assert.True(t, errors.Is(f.Err, context.DeadlineExceeded), "%v", f.Err)
	}
}

// TestNewPricingManager_QueryTimeoutIsTheFetchTimeout: the gate's lookups and
// the estimate stack's fetch share one bound.
func TestNewPricingManager_QueryTimeoutIsTheFetchTimeout(t *testing.T) {
	pm := newTestPricingManager(t, hangingPricingClient{})
	assert.Equal(t, pricelist.FetchTimeout, pm.queryTimeout)
	assert.Equal(t, 30*time.Second, pricelist.FetchTimeout, "pkg/aws/pricing's fetch has been bounded at 30 s")
}
