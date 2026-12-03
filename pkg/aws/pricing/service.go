// Package pricing provides real-time AWS pricing integration for CargoShip
package pricing

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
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

// PriceData contains pricing information for AWS services.
type PriceData struct {
	// StoragePrice is USD per GB-month, by storage class.
	StoragePrice map[config.StorageClass]float64 `json:"storage_price"`
	// TransferPrice is USD per GB transferred out.
	TransferPrice float64 `json:"transfer_price"`
	// RequestPrice is USD per 1,000 PUT-tier (PUT, COPY, POST, LIST) requests,
	// by storage class: the unit of the pricingfallback table. The Price List
	// prices a request in USD per request; parseS3RequestProduct converts it
	// (#1252). A class missing from the map has no live price.
	RequestPrice map[config.StorageClass]float64 `json:"request_price"`
	Region       string                          `json:"region"`
	UpdatedAt    time.Time                       `json:"updated_at"`
}

// requestsPerPriceUnit is how many requests one RequestPrice value prices.
const requestsPerPriceUnit = 1000

// NewService creates a new pricing service
func NewService(client PricingClient) *Service {
	return &Service{
		client:        client,
		cache:         make(map[string]*PriceData),
		cacheExpiry:   24 * time.Hour, // Cache for 24 hours
		failures:      make(map[string]fetchFailure),
		failureExpiry: 15 * time.Minute,
		fetchTimeout:  30 * time.Second,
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
		StoragePrice: make(map[config.StorageClass]float64),
		RequestPrice: make(map[config.StorageClass]float64),
		Region:       region,
		UpdatedAt:    time.Now(),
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

// fetchS3StoragePricing retrieves S3 storage pricing
func (s *Service) fetchS3StoragePricing(ctx context.Context, region string, priceData *PriceData) error {
	// Query S3 storage pricing
	input := &pricing.GetProductsInput{
		ServiceCode: aws.String("AmazonS3"),
		Filters: []types.Filter{
			{
				Type:  types.FilterTypeTermMatch,
				Field: aws.String("location"),
				Value: aws.String(s.getLocationFromRegion(region)),
			},
			{
				Type:  types.FilterTypeTermMatch,
				Field: aws.String("productFamily"),
				Value: aws.String("Storage"),
			},
		},
		MaxResults: aws.Int32(100),
	}

	products, err := s.getAllProducts(ctx, input)
	if err != nil {
		// Set fallback pricing on API error
		s.setFallbackStoragePricing(priceData, region)
		return err
	}

	// Parse pricing data
	for _, product := range products {
		if err := s.parseS3StorageProduct(product, priceData); err != nil {
			continue // Skip products we can't parse
		}
	}

	// A class priced under a service code of its own (DEEP_ARCHIVE, under
	// AmazonS3GlacierDeepArchive, #1391) has its own query.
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

	// Set fallback pricing if no data found
	if len(priceData.StoragePrice) == 0 {
		s.setFallbackStoragePricing(priceData, region)
	}

	return nil
}

// queryInput is the GetProducts input for q in region, filtered on the
// region's location name.
func (s *Service) queryInput(q Query, region string) *pricing.GetProductsInput {
	filters := []types.Filter{{
		Type:  types.FilterTypeTermMatch,
		Field: aws.String(q.LocationField()),
		Value: aws.String(s.getLocationFromRegion(region)),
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
// live price the transfer price is the fallback table's,
// pricingfallback.InternetEgressUSDPerGB.
func (s *Service) fetchDataTransferPricing(ctx context.Context, region string, priceData *PriceData) error {
	priceData.TransferPrice = pricingfallback.InternetEgressUSDPerGB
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

// fetchRequestPricing sets priceData.RequestPrice, USD per 1,000 PUT-tier
// requests, for each class with a live request price (RequestQuery): from
// AmazonS3's API Request family, read once, and DEEP_ARCHIVE's from
// AmazonS3GlacierDeepArchive (#1391). The Price List prices a request in USD
// per request (#1252).
func (s *Service) fetchRequestPricing(ctx context.Context, region string, priceData *PriceData) error {
	family := s.queryInput(Query{ServiceCode: ServiceS3, Filters: map[string]string{"productFamily": "API Request"}}, region)
	s3Products, err := s.getAllProducts(ctx, family)
	if err != nil {
		// Set fallback pricing on API error
		s.setFallbackRequestPricing(priceData)
		return err
	}

	for _, class := range pricingfallback.Classes() {
		q, ok := RequestQuery("PUT", class)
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
			priceData.RequestPrice[class] = perRequest * requestsPerPriceUnit
		}
	}

	// Set fallback pricing if no data found
	if len(priceData.RequestPrice) == 0 {
		s.setFallbackRequestPricing(priceData)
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

// getLocationFromRegion maps AWS region codes to pricing API location names
func (s *Service) getLocationFromRegion(region string) string {
	locationMap := map[string]string{
		"us-east-1":      "US East (N. Virginia)",
		"us-east-2":      "US East (Ohio)",
		"us-west-1":      "US West (N. California)",
		"us-west-2":      "US West (Oregon)",
		"eu-west-1":      "Europe (Ireland)",
		"eu-west-2":      "Europe (London)",
		"eu-west-3":      "Europe (Paris)",
		"eu-central-1":   "Europe (Frankfurt)",
		"ap-northeast-1": "Asia Pacific (Tokyo)",
		"ap-southeast-1": "Asia Pacific (Singapore)",
		"ap-southeast-2": "Asia Pacific (Sydney)",
	}

	if location, exists := locationMap[region]; exists {
		return location
	}

	return "US East (N. Virginia)" // Default fallback
}

// setFallbackStoragePricing sets fallback pricing when API data is unavailable
func (s *Service) setFallbackStoragePricing(priceData *PriceData, region string) {
	// Regional pricing multipliers (simplified)
	multiplier := 1.0
	if strings.HasPrefix(region, "eu-") || strings.HasPrefix(region, "ap-") {
		multiplier = 1.1 // 10% higher for most non-US regions
	}

	// Base numbers come from the canonical fallback table (#237); the regional
	// multiplier is applied on top.
	priceData.StoragePrice = pricingfallback.StoragePriceTable()
	for sc, p := range priceData.StoragePrice {
		priceData.StoragePrice[sc] = p * multiplier
	}
}

// setFallbackRequestPricing sets fallback request pricing, per 1,000 requests,
// from the canonical table. This previously carried its own copy of the request
// prices that was 10x too low across the board (Standard 0.0005 vs the correct
// 0.005) — the same class of bug as #233, in a third location (#237).
func (s *Service) setFallbackRequestPricing(priceData *PriceData) {
	priceData.RequestPrice = pricingfallback.PutRequestPriceTable()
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
