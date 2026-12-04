package cost

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	pricingtypes "github.com/aws/aws-sdk-go-v2/service/pricing/types"

	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// pricingAPIClient is the subset of the AWS Pricing client used here, extracted
// as an interface so queryAWSPrice can be unit-tested with a fake. *pricing.Client
// satisfies it.
type pricingAPIClient interface {
	GetProducts(ctx context.Context, params *pricing.GetProductsInput, optFns ...func(*pricing.Options)) (*pricing.GetProductsOutput, error)
}

// queryAWSPrice runs the Price List query q for region and returns the highest
// first-tier on-demand USD price among the products q matches (per the
// product's unit: GB-Mo for storage, per request for requests, per GB for
// transfer). q comes from the one mapping both live-pricing paths share
// (pkg/aws/pricing: StorageQuery, RequestQuery, InternetEgressQuery), and only
// the products it means count: a class's own storage product, never a staging
// charge; a request tier's own usagetype and operation (#1391). The highest,
// should more than one match, errs high and doesn't depend on the API's order.
// It returns an error when the API call fails or no usable price is found, so
// callers fall back to the static price table. The lookup is bounded by
// pm.queryTimeout, as the estimate stack's fetch is (#1528): it ran on the
// caller's context, which the budget gate and upload never time out, so a
// Price List endpoint that accepted the connection and never answered held up
// the gate, and the upload behind it, for good.
func (pm *PricingManager) queryAWSPrice(ctx context.Context, region string, q pricelist.Query) (float64, error) {
	timeout := pm.queryTimeout
	if timeout <= 0 {
		timeout = pricelist.FetchTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	apiFilters := make([]pricingtypes.Filter, 0, len(q.Filters)+1)
	apiFilters = append(apiFilters, pricingtypes.Filter{
		Type:  pricingtypes.FilterTypeTermMatch,
		Field: aws.String(q.RegionCodeField()),
		Value: aws.String(region),
	})
	// Deterministic filter order keeps the requests stable.
	for _, k := range slices.Sorted(maps.Keys(q.Filters)) {
		apiFilters = append(apiFilters, pricingtypes.Filter{
			Type:  pricingtypes.FilterTypeTermMatch,
			Field: aws.String(k),
			Value: aws.String(q.Filters[k]),
		})
	}

	pages := pricing.NewGetProductsPaginator(pm.pricingAPI, &pricing.GetProductsInput{
		ServiceCode:   aws.String(q.ServiceCode),
		FormatVersion: aws.String("aws_v1"),
		Filters:       apiFilters,
		MaxResults:    aws.Int32(100),
	}, func(o *pricing.GetProductsPaginatorOptions) { o.StopOnDuplicateToken = true })

	best, listed := -1.0, 0
	for pages.HasMorePages() {
		out, err := pages.NextPage(ctx)
		if err != nil {
			return 0, fmt.Errorf("pricing GetProducts: %w", err)
		}
		listed += len(out.PriceList)
		for _, raw := range out.PriceList {
			p, err := pricelist.ParseProduct(raw)
			if err != nil || !p.Matches(q) {
				continue // skip malformed and other products rather than failing the query
			}
			if price, ok := p.FirstTierPrice(); ok && price > best {
				best = price
			}
		}
	}

	if best < 0 {
		// AmazonS3 lists every region it prices; nothing at all from it is a
		// region it doesn't (#1391).
		if listed == 0 && q.ServiceCode == pricelist.ServiceS3 {
			return 0, fmt.Errorf("%w: %s", pricelist.ErrRegionNotListed, region)
		}
		return 0, fmt.Errorf("%w: no usable price in %d products", pricelist.ErrNotListed, listed)
	}
	return best, nil
}
