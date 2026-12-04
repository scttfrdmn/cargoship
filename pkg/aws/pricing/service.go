// Package pricing provides real-time AWS pricing integration for CargoShip
package pricing

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/aws/aws-sdk-go-v2/service/pricing/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// PricingClient interface for AWS pricing operations
type PricingClient interface {
	GetProducts(ctx context.Context, params *pricing.GetProductsInput, optFns ...func(*pricing.Options)) (*pricing.GetProductsOutput, error)
}

// Service provides real-time AWS pricing information
type Service struct {
	client      PricingClient
	cache       map[string]*PriceData
	cacheMutex  sync.RWMutex
	cacheExpiry time.Duration

	// failures remembers, per region, a fetch that failed, so the many lookups
	// one estimate makes don't each call the API again (#1391): with live
	// pricing the default, each would wait out the credential chain or a
	// refused request. A failure is retried after failureExpiry.
	failures      map[string]fetchFailure
	failureExpiry time.Duration

	// fetchTimeout bounds one fetch of a region's prices.
	fetchTimeout time.Duration
}

// fetchFailure is a failed fetch and when it happened.
type fetchFailure struct {
	err error
	at  time.Time
}

// PriceData is the live prices of one region. It holds only prices the Price
// List gave: a class missing from a map, or a zero TransferPrice, has no live
// price, and the caller prices it from pkg/aws/pricingfallback, saying so
// (#1391). It used to be filled from the table when the API gave nothing,
// so table prices passed for live ones.
type PriceData struct {
	// StoragePrice is USD per GB-month, by storage class.
	StoragePrice map[config.StorageClass]float64 `json:"storage_price"`
	// TransferPrice is USD per GB transferred out to the internet, 0 when the
	// Price List gave none.
	TransferPrice float64 `json:"transfer_price"`
	// RequestPrice is USD per 1,000 PUT-tier (PUT, COPY, POST, LIST) requests,
	// by storage class: the unit of the pricingfallback table. The Price List
	// prices a request in USD per request (#1252).
	RequestPrice map[config.StorageClass]float64 `json:"request_price"`
	// GetRequestPrice is USD per 1,000 GET-tier (GET, SELECT and the rest)
	// requests, by storage class.
	GetRequestPrice map[config.StorageClass]float64 `json:"get_request_price"`
	// PartRequestPrice is USD per 1,000 multipart CreateMultipartUpload and
	// UploadPart requests, by storage class (pricingfallback.VerbPart, #1529).
	// DEEP_ARCHIVE has a price of its own for them; every other class bills
	// them as PUTs, at its RequestPrice.
	PartRequestPrice map[config.StorageClass]float64 `json:"part_request_price"`
	Region           string                          `json:"region"`
	UpdatedAt        time.Time                       `json:"updated_at"`
}

// requestsPerPriceUnit is how many requests one RequestPrice value prices.
const requestsPerPriceUnit = 1000

// FailureRetryAfter is how long a failed Price List lookup stands before it is
// tried again: the Service's failed fetches, and the cost manager's prices
// taken from the fallback table after one (#1443), so a long-lived process
// is back on live prices soon after a network blip, not a day later.
const FailureRetryAfter = 15 * time.Minute

// FetchTimeout bounds a Price List fetch: the Service's fetch of a region's
// prices, and each of the cost manager's lookups (#1528). A Price List that
// doesn't answer then leaves the prices on the fallback table, saying so,
// rather than holding up the command or the budget gate for good.
const FetchTimeout = 30 * time.Second

// NewService creates a new pricing service
func NewService(client PricingClient) *Service {
	return &Service{
		client:        client,
		cache:         make(map[string]*PriceData),
		cacheExpiry:   24 * time.Hour, // Cache for 24 hours
		failures:      make(map[string]fetchFailure),
		failureExpiry: FailureRetryAfter,
		fetchTimeout:  FetchTimeout,
	}
}

// GetPricing retrieves current pricing data for a region with caching
func (s *Service) GetPricing(ctx context.Context, region string) (*PriceData, error) {
	s.cacheMutex.RLock()
	if cached, exists := s.cache[region]; exists {
		if time.Since(cached.UpdatedAt) < s.cacheExpiry {
			s.cacheMutex.RUnlock()
			return cached, nil
		}
	}
	failed, hasFailed := s.failures[region]
	s.cacheMutex.RUnlock()
	if hasFailed && time.Since(failed.at) < s.failureExpiry {
		return nil, failed.err
	}

	// Fetch fresh pricing data
	fetchCtx, cancel := context.WithTimeout(ctx, s.fetchTimeout)
	priceData, err := s.fetchPricingData(fetchCtx, region)
	cancel()
	if err != nil {
		// Return cached data if available and fetch failed
		s.cacheMutex.Lock()
		defer s.cacheMutex.Unlock()
		s.failures[region] = fetchFailure{err: err, at: time.Now()}
		if cached, exists := s.cache[region]; exists {
			return cached, fmt.Errorf("using cached pricing due to fetch error: %w", err)
		}
		return nil, err
	}

	// Update cache
	s.cacheMutex.Lock()
	s.cache[region] = priceData
	delete(s.failures, region)
	s.cacheMutex.Unlock()

	return priceData, nil
}

// fetchPricingData retrieves real-time pricing from AWS Pricing API
func (s *Service) fetchPricingData(ctx context.Context, region string) (*PriceData, error) {
	priceData := &PriceData{
		StoragePrice:     make(map[config.StorageClass]float64),
		RequestPrice:     make(map[config.StorageClass]float64),
		GetRequestPrice:  make(map[config.StorageClass]float64),
		PartRequestPrice: make(map[config.StorageClass]float64),
		Region:           region,
		UpdatedAt:        time.Now(),
	}

	// Fetch S3 storage pricing
	if err := s.fetchS3StoragePricing(ctx, region, priceData); err != nil {
		return nil, fmt.Errorf("failed to fetch S3 storage pricing: %w", err)
	}

	// Fetch data transfer pricing
	if err := s.fetchDataTransferPricing(ctx, region, priceData); err != nil {
		return nil, fmt.Errorf("failed to fetch data transfer pricing: %w", err)
	}

	// Fetch request pricing
	if err := s.fetchRequestPricing(ctx, region, priceData); err != nil {
		return nil, fmt.Errorf("failed to fetch request pricing: %w", err)
	}

	return priceData, nil
}

// fetchS3StoragePricing sets priceData.StoragePrice from AmazonS3's Storage
// family, read once, and the classes under service codes of their own
// (DEEP_ARCHIVE, under AmazonS3GlacierDeepArchive, #1391). A region whose
// Storage family is empty is ErrRegionNotListed.
func (s *Service) fetchS3StoragePricing(ctx context.Context, region string, priceData *PriceData) error {
	family := s.queryInput(Query{ServiceCode: ServiceS3, Filters: map[string]string{"productFamily": "Storage"}}, region)
	products, err := s.getAllProducts(ctx, family)
	if err != nil {
		return err
	}
	if len(products) == 0 {
		return fmt.Errorf("%w: %s", ErrRegionNotListed, region)
	}

	// Parse pricing data
	for _, product := range products {
		if err := s.parseS3StorageProduct(product, priceData); err != nil {
			continue // Skip products we can't parse
		}
	}

	for _, class := range pricingfallback.Classes() {
		q, ok := StorageQuery(class)
		if !ok || q.ServiceCode == ServiceS3 {
			continue
		}
		products, err := s.getAllProducts(ctx, s.queryInput(q, region))
		if err != nil {
			return err
		}
		if price, ok := highestPrice(products, q); ok {
			priceData.StoragePrice[class] = price
		}
	}

	return nil
}

// queryInput is the GetProducts input for q in region, filtered on the
// region code, as the budget gate's queries are: every region has one, where
// the location name it used to filter on came from a table of 11 regions, and
// any other region was priced as us-east-1 without a word (#1391).
func (s *Service) queryInput(q Query, region string) *pricing.GetProductsInput {
	filters := []types.Filter{{
		Type:  types.FilterTypeTermMatch,
		Field: aws.String(q.RegionCodeField()),
		Value: aws.String(region),
	}}
	for _, field := range slices.Sorted(maps.Keys(q.Filters)) {
		filters = append(filters, types.Filter{
			Type:  types.FilterTypeTermMatch,
			Field: aws.String(field),
			Value: aws.String(q.Filters[field]),
		})
	}
	return &pricing.GetProductsInput{
		ServiceCode: aws.String(q.ServiceCode),
		Filters:     filters,
		MaxResults:  aws.Int32(100),
	}
}

// highestPrice returns the highest positive first-tier price among the
// products q matches, and whether there is one. The highest, should more than
// one match, so the answer doesn't depend on the order the API lists them in,
// and errs high.
func highestPrice(products []string, q Query) (float64, bool) {
	best, found := 0.0, false
	for _, doc := range products {
		p, err := ParseProduct(doc)
		if err != nil || !p.Matches(q) {
			continue
		}
		if price, ok := p.FirstTierPrice(); ok && (!found || price > best) {
			best, found = price, true
		}
	}
	return best, found
}

// fetchDataTransferPricing sets priceData.TransferPrice, USD per GB out, to
// S3's internet egress price: the first tier of AWSDataTransfer's
// DataTransfer-Out-Bytes to External from the region (InternetEgressQuery,
// #1391). AmazonS3's own Data Transfer family, which this read until #1391,
// lists that egress at $0.00; before #1277 it took the first product with any
// positive price, which could be CloudFront's or an inter-region rate. With no
// live price it stays 0, and the caller uses the fallback table's.
func (s *Service) fetchDataTransferPricing(ctx context.Context, region string, priceData *PriceData) error {
	q := InternetEgressQuery()
	products, err := s.getAllProducts(ctx, s.queryInput(q, region))
	if err != nil {
		return err
	}
	if price, ok := highestPrice(products, q); ok {
		priceData.TransferPrice = price
	}
	return nil
}

// fetchRequestPricing sets priceData.RequestPrice and GetRequestPrice, USD per
// 1,000 requests, for each class and tier with a live request price
// (RequestQuery): from AmazonS3's API Request family, read once, and
// DEEP_ARCHIVE's and GLACIER's PUTs from their own service codes (#1391). The
// Price List prices a request in USD per request (#1252).
//
// It sets PartRequestPrice too (#1529): DEEP_ARCHIVE's from its UploadPart
// product, every other class's at its PUT price, as S3 bills them.
func (s *Service) fetchRequestPricing(ctx context.Context, region string, priceData *PriceData) error {
	family := s.queryInput(Query{ServiceCode: ServiceS3, Filters: map[string]string{"productFamily": "API Request"}}, region)
	s3Products, err := s.getAllProducts(ctx, family)
	if err != nil {
		return err
	}

	for _, tier := range []struct {
		verb   string
		prices map[config.StorageClass]float64
	}{{"PUT", priceData.RequestPrice}, {"GET", priceData.GetRequestPrice}, {pricingfallback.VerbPart, priceData.PartRequestPrice}} {
		for _, class := range pricingfallback.Classes() {
			if tier.verb == pricingfallback.VerbPart && !pricingfallback.SeparatePartPrice(class) {
				if put, ok := priceData.RequestPrice[class]; ok {
					tier.prices[class] = put
				}
				continue
			}
			q, ok := RequestQuery(tier.verb, class)
			if !ok {
				continue
			}
			products := s3Products
			if q.ServiceCode != ServiceS3 {
				if products, err = s.getAllProducts(ctx, s.queryInput(q, region)); err != nil {
					return err
				}
			}
			if perRequest, ok := highestPrice(products, q); ok {
				tier.prices[class] = perRequest * requestsPerPriceUnit
			}
		}
	}

	return nil
}

// getAllProducts returns every product GetProducts lists for input, following
// NextToken across pages with the SDK paginator (#1277). A single call returns
// at most MaxResults products, and the rest were dropped. A server that repeats
// a token ends the listing rather than looping.
func (s *Service) getAllProducts(ctx context.Context, input *pricing.GetProductsInput) ([]string, error) {
	var products []string
	pages := pricing.NewGetProductsPaginator(s.client, input, func(o *pricing.GetProductsPaginatorOptions) {
		o.StopOnDuplicateToken = true
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("get products: %w", err)
		}
		products = append(products, page.PriceList...)
	}
	return products, nil
}

// parseS3StorageProduct parses a storage product from pricing API. The class
// comes from the one class mapping (StorageClassForProduct), which never
// prices a staging product, and the price from its first tier (#1277, #1391).
// Two products for one class keep the higher price, so the result does not
// depend on the order the API lists them in, and errs high.
func (s *Service) parseS3StorageProduct(product string, priceData *PriceData) error {
	p, err := ParseProduct(product)
	if err != nil {
		return err
	}

	storageClass := StorageClassForProduct(p.Attributes)
	if storageClass == "" {
		return fmt.Errorf("unknown storage class")
	}

	price, ok := p.FirstTierPrice()
	if !ok {
		return fmt.Errorf("no first-tier price for %s", storageClass)
	}
	if have, dup := priceData.StoragePrice[storageClass]; !dup || price > have {
		priceData.StoragePrice[storageClass] = price
	}

	return nil
}

// InvalidateCache clears the pricing cache for a region
func (s *Service) InvalidateCache(region string) {
	s.cacheMutex.Lock()
	defer s.cacheMutex.Unlock()
	delete(s.cache, region)
}

// InvalidateAllCache clears all cached pricing data
func (s *Service) InvalidateAllCache() {
	s.cacheMutex.Lock()
	defer s.cacheMutex.Unlock()
	s.cache = make(map[string]*PriceData)
}
