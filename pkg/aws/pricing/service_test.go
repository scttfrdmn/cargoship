package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/aws/aws-sdk-go-v2/service/pricing/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// MockPricingClient implements the PricingClient interface for testing
type MockPricingClient struct {
	mu              sync.Mutex
	getProductsFunc func(ctx context.Context, params *pricing.GetProductsInput, optFns ...func(*pricing.Options)) (*pricing.GetProductsOutput, error)
	returnError     error
	callHistory     []MockCall
}

type MockCall struct {
	Method      string
	ServiceCode string
	Filters     []types.Filter
}

func (m *MockPricingClient) GetProducts(ctx context.Context, params *pricing.GetProductsInput, optFns ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	m.mu.Lock()
	call := MockCall{
		Method:      "GetProducts",
		ServiceCode: aws.ToString(params.ServiceCode),
		Filters:     params.Filters,
	}
	m.callHistory = append(m.callHistory, call)
	m.mu.Unlock()

	if m.returnError != nil {
		return nil, m.returnError
	}

	if m.getProductsFunc != nil {
		return m.getProductsFunc(ctx, params, optFns...)
	}

	// Default mock response
	return &pricing.GetProductsOutput{
		PriceList: []string{
			createMockS3StorageProduct("Standard", "0.023"),
			createMockS3StorageProduct("Standard - Infrequent Access", "0.0125"),
			createMockDataTransferProduct("0.09"),
			createMockRequestProduct("S3-API-Tier1", "0.000005"),
		},
	}, nil
}

// GetCallCount returns the number of GetProducts calls made (thread-safe)
func (m *MockPricingClient) GetCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.callHistory)
}

// GetCallHistory returns a copy of all calls made (thread-safe)
func (m *MockPricingClient) GetCallHistory() []MockCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	history := make([]MockCall, len(m.callHistory))
	copy(history, m.callHistory)
	return history
}

// createMockS3StorageProduct creates a mock S3 storage product JSON. The
// Price List names the class in `volumeType` (#1277).
func createMockS3StorageProduct(volumeType, price string) string {
	product := map[string]interface{}{
		"product": map[string]interface{}{
			"attributes": map[string]interface{}{
				"volumeType":    volumeType,
				"productFamily": "Storage",
				"location":      "US East (N. Virginia)",
			},
		},
		"terms": map[string]interface{}{
			"OnDemand": map[string]interface{}{
				"term1": map[string]interface{}{
					"priceDimensions": map[string]interface{}{
						"dim1": map[string]interface{}{
							"beginRange": "0",
							"pricePerUnit": map[string]interface{}{
								"USD": price,
							},
						},
					},
				},
			},
		},
	}

	jsonData, _ := json.Marshal(product)
	return string(jsonData)
}

// createMockDataTransferProduct creates a mock data transfer product
func createMockDataTransferProduct(price string) string {
	product := map[string]interface{}{
		"product": map[string]interface{}{
			"attributes": map[string]interface{}{
				"productFamily": "Data Transfer",
				"fromLocation":  "US East (N. Virginia)",
				"usagetype":     "DataTransfer-Out-Bytes",
				"toLocation":    "External",
				"transferType":  "AWS Outbound",
			},
		},
		"terms": map[string]interface{}{
			"OnDemand": map[string]interface{}{
				"term1": map[string]interface{}{
					"priceDimensions": map[string]interface{}{
						"dim1": map[string]interface{}{
							"pricePerUnit": map[string]interface{}{
								"USD": price,
							},
						},
					},
				},
			},
		},
	}

	jsonData, _ := json.Marshal(product)
	return string(jsonData)
}

// createMockRequestProduct builds a Price List "API Request" product keyed by
// the `group` attribute — which is how the real API distinguishes request
// pricing by storage class (e.g. S3-API-GIR-Tier1 = Glacier Instant Retrieval PUT). The
// storageClass attribute is empty for this family in the real API (#252).
func createMockRequestProduct(group, price string) string {
	product := map[string]interface{}{
		"product": map[string]interface{}{
			"attributes": map[string]interface{}{
				"group":         group,
				"storageClass":  "", // empty in the real API for API Request
				"productFamily": "API Request",
				"location":      "US East (N. Virginia)",
			},
		},
		"terms": map[string]interface{}{
			"OnDemand": map[string]interface{}{
				"term1": map[string]interface{}{
					"priceDimensions": map[string]interface{}{
						"dim1": map[string]interface{}{
							"pricePerUnit": map[string]interface{}{
								"USD": price,
							},
						},
					},
				},
			},
		},
	}

	jsonData, _ := json.Marshal(product)
	return string(jsonData)
}

func TestNewService(t *testing.T) {
	mockClient := &MockPricingClient{}
	service := NewService(mockClient)

	if service.client != mockClient {
		t.Error("NewService() should set client correctly")
	}

	if service.cache == nil {
		t.Error("NewService() cache should be initialized")
	}

	if service.cacheExpiry != 24*time.Hour {
		t.Errorf("NewService() cacheExpiry = %v, want %v", service.cacheExpiry, 24*time.Hour)
	}
}

func TestService_GetPricing_CacheHit(t *testing.T) {
	mockClient := &MockPricingClient{}
	service := NewService(mockClient)

	// Pre-populate cache with fresh data
	cachedData := &PriceData{
		StoragePrice: map[config.StorageClass]float64{
			config.StorageClassStandard: 0.023,
		},
		TransferPrice: 0.09,
		RequestPrice: map[config.StorageClass]float64{
			config.StorageClassStandard: 0.005, // per 1,000
		},
		Region:    "us-east-1",
		UpdatedAt: time.Now(),
	}
	service.cache["us-east-1"] = cachedData

	// Test cache hit
	result, err := service.GetPricing(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing() error = %v, want nil", err)
	}

	if result != cachedData {
		t.Error("GetPricing() should return cached data")
	}

	// Verify no API calls were made
	if mockClient.GetCallCount() > 0 {
		t.Error("GetPricing() should not call API when cache is fresh")
	}
}

func TestService_GetPricing_CacheExpired(t *testing.T) {
	mockClient := &MockPricingClient{}
	service := NewService(mockClient)

	// Pre-populate cache with expired data
	expiredData := &PriceData{
		StoragePrice: map[config.StorageClass]float64{
			config.StorageClassStandard: 0.023,
		},
		Region:    "us-east-1",
		UpdatedAt: time.Now().Add(-25 * time.Hour), // Expired (older than 24h)
	}
	service.cache["us-east-1"] = expiredData

	// Test cache miss due to expiration
	result, err := service.GetPricing(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing() error = %v, want nil", err)
	}

	// Should get fresh data, not cached
	if result == expiredData {
		t.Error("GetPricing() should fetch fresh data when cache is expired")
	}

	// Verify API calls were made
	if mockClient.GetCallCount() == 0 {
		t.Error("GetPricing() should call API when cache is expired")
	}
}

func TestService_GetPricing_FetchError_FallbackToCache(t *testing.T) {
	mockClient := &MockPricingClient{
		returnError: fmt.Errorf("API error"),
	}
	service := NewService(mockClient)

	// Pre-populate cache with expired data
	cachedData := &PriceData{
		StoragePrice: map[config.StorageClass]float64{
			config.StorageClassStandard: 0.023,
		},
		Region:    "us-east-1",
		UpdatedAt: time.Now().Add(-25 * time.Hour), // Expired
	}
	service.cache["us-east-1"] = cachedData

	result, err := service.GetPricing(context.Background(), "us-east-1")
	if err == nil {
		t.Error("GetPricing() should return error when fetch fails")
	}

	if result != cachedData {
		t.Error("GetPricing() should return cached data when fetch fails")
	}

	if !strings.Contains(err.Error(), "using cached pricing due to fetch error") {
		t.Errorf("GetPricing() error should indicate fallback to cache, got: %v", err)
	}
}

func TestService_GetPricing_NoCache_FetchError(t *testing.T) {
	mockClient := &MockPricingClient{
		returnError: fmt.Errorf("API error"),
	}
	service := NewService(mockClient)

	result, err := service.GetPricing(context.Background(), "us-east-1")
	if err == nil {
		t.Error("GetPricing() should return error when fetch fails and no cache")
	}

	if result != nil {
		t.Error("GetPricing() should return nil when fetch fails and no cache")
	}
}

func TestService_fetchPricingData_Success(t *testing.T) {
	mockClient := &MockPricingClient{}
	service := NewService(mockClient)

	result, err := service.fetchPricingData(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("fetchPricingData() error = %v, want nil", err)
	}

	if result.Region != "us-east-1" {
		t.Errorf("fetchPricingData() region = %v, want us-east-1", result.Region)
	}

	// Should have called API for storage, transfer, and request pricing
	if mockClient.GetCallCount() < 3 {
		t.Errorf("fetchPricingData() should make 3 API calls, got %d", mockClient.GetCallCount())
	}

	// Verify service codes
	serviceCodes := make(map[string]int)
	for _, call := range mockClient.GetCallHistory() {
		serviceCodes[call.ServiceCode]++
	}

	// AmazonS3's Storage and API Request families; DEEP_ARCHIVE's storage and
	// PUT under its own service code; egress from AWSDataTransfer (#1391).
	for code, want := range map[string]int{"AmazonS3": 2, "AmazonS3GlacierDeepArchive": 2, "AWSDataTransfer": 1} {
		if serviceCodes[code] != want {
			t.Errorf("fetchPricingData() called %s %d times, want %d", code, serviceCodes[code], want)
		}
	}

	if time.Since(result.UpdatedAt) > time.Minute {
		t.Error("fetchPricingData() should set recent UpdatedAt")
	}
}

// TestStorageClassForVolumeType: the class comes from volumeType (#1277). The
// broad storageClass values several classes share map to nothing.
func TestStorageClassForVolumeType(t *testing.T) {
	tests := map[string]config.StorageClass{
		"Standard":                            config.StorageClassStandard,
		"Standard - Infrequent Access":        config.StorageClassStandardIA,
		"One Zone - Infrequent Access":        config.StorageClassOneZoneIA,
		"Intelligent-Tiering Frequent Access": config.StorageClassIntelligentTiering,
		"Glacier Instant Retrieval":           config.StorageClassGlacierIR,
		"Amazon Glacier":                      config.StorageClassGlacier, // #1391, from the recording
		// DEEP_ARCHIVE's, under its own service code (#1391).
		"Glacier Deep Archive":   config.StorageClassDeepArchive,
		"Amazon Glacier Staging": "",
		// Other Intelligent-Tiering tiers, and classes CargoShip doesn't price.
		"Intelligent-Tiering Infrequent Access": "",
		"Express One Zone":                      "",
		// storageClass values, which name no single class.
		"General Purpose":     "",
		"Infrequent Access":   "",
		"Intelligent-Tiering": "",
		"Archive":             "",
		"":                    "",
	}
	for volumeType, want := range tests {
		if got := StorageClassForProduct(map[string]string{"volumeType": volumeType}); got != want {
			t.Errorf("StorageClassForProduct(volumeType %q) = %q, want %q", volumeType, got, want)
		}
	}
	// A product of another service code prices nothing: AmazonS3's "Glacier Deep
	// Archive" product is its staging charge (#1391).
	if got := StorageClassForProduct(map[string]string{"volumeType": "Glacier Deep Archive", "servicecode": "AmazonS3"}); got != "" {
		t.Errorf("AmazonS3's Glacier Deep Archive product prices %q, want none", got)
	}
	if got := StorageClassForProduct(map[string]string{"volumeType": "Standard", "servicecode": "AmazonS3GlacierDeepArchive"}); got != "" {
		t.Errorf("a Deep Archive service product named Standard prices %q, want none", got)
	}
}

// TestRequestQuery_Groups: the request product of each class and verb is its
// own group (#252, #1208, #1253, #1391): the storage class is carried in the
// `group` attribute, not `storageClass`, which is empty for this family.
func TestRequestQuery_Groups(t *testing.T) {
	tests := []struct {
		verb    string
		class   config.StorageClass
		service string
		group   string
	}{
		{"PUT", config.StorageClassStandard, ServiceS3, "S3-API-Tier1"},
		{"COPY", config.StorageClassStandard, ServiceS3, "S3-API-Tier1"},
		{"PUT", config.StorageClassIntelligentTiering, ServiceS3, "S3-API-Tier1"},
		{"PUT", config.StorageClassStandardIA, ServiceS3, "S3-API-SIA-Tier1"},
		{"PUT", config.StorageClassOneZoneIA, ServiceS3, "S3-API-ZIA-Tier1"},
		{"PUT", config.StorageClassGlacierIR, ServiceS3, "S3-API-GIR-Tier1"}, // #1208: GIR is Glacier Instant Retrieval, not GLACIER
		{"PUT", config.StorageClassDeepArchive, ServiceS3DeepArchive, "S3-API-GDA-Tier1"},
		{"GET", config.StorageClassStandard, ServiceS3, "S3-API-Tier2"},
		{"SELECT", config.StorageClassGlacierIR, ServiceS3, "S3-API-GIR-Tier2"},
	}
	for _, tt := range tests {
		q, ok := RequestQuery(tt.verb, tt.class)
		if !ok || q.ServiceCode != tt.service || q.Filters["group"] != tt.group {
			t.Errorf("RequestQuery(%s, %s) = %s %q, %v; want %s %q", tt.verb, tt.class, q.ServiceCode, q.Filters["group"], ok, tt.service, tt.group)
		}
	}
	for _, none := range []struct {
		verb  string
		class config.StorageClass
	}{
		{"PUT", config.StorageClassGlacier},
		{"GET", config.StorageClassGlacier},
		{"GET", config.StorageClassDeepArchive},
		{"DELETE", config.StorageClassStandard},
	} {
		if q, ok := RequestQuery(none.verb, none.class); ok {
			t.Errorf("RequestQuery(%s, %s) = %+v, want none", none.verb, none.class, q)
		}
	}
}

// TestProduct_FirstTierUSD: the first tier is the dimension at beginRange 0
// (or with none), chosen the same way every time; $0 counts for FirstTierUSD
// and not for FirstTierPrice.
func TestProduct_FirstTierUSD(t *testing.T) {
	tests := []struct {
		name  string
		doc   string
		usd   float64
		ok    bool
		price bool
	}{
		{"tiered", `{"terms":{"OnDemand":{"T":{"priceDimensions":{"a":{"beginRange":"51200","pricePerUnit":{"USD":"0.022"}},"b":{"beginRange":"0","pricePerUnit":{"USD":"0.023"}}}}}}}`, 0.023, true, true},
		{"no beginRange", `{"terms":{"OnDemand":{"T":{"priceDimensions":{"a":{"pricePerUnit":{"USD":"0.09"}}}}}}}`, 0.09, true, true},
		{"zero", `{"terms":{"OnDemand":{"T":{"priceDimensions":{"a":{"beginRange":"0","pricePerUnit":{"USD":"0.0000000000"}}}}}}}`, 0, true, false},
		{"no first tier", `{"terms":{"OnDemand":{"T":{"priceDimensions":{"a":{"beginRange":"10240","pricePerUnit":{"USD":"0.085"}}}}}}}`, 0, false, false},
		{"no price", `{"product":{"attributes":{}}}`, 0, false, false},
	}
	for _, tt := range tests {
		p, err := ParseProduct(tt.doc)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if usd, ok := p.FirstTierUSD(); usd != tt.usd || ok != tt.ok {
			t.Errorf("%s: FirstTierUSD = %v, %v; want %v, %v", tt.name, usd, ok, tt.usd, tt.ok)
		}
		if _, ok := p.FirstTierPrice(); ok != tt.price {
			t.Errorf("%s: FirstTierPrice ok = %v, want %v", tt.name, ok, tt.price)
		}
	}
	if _, err := ParseProduct("invalid json"); err == nil {
		t.Error("ParseProduct(invalid json) succeeded")
	}
}

func TestService_getLocationFromRegion(t *testing.T) {
	service := NewService(&MockPricingClient{})

	tests := []struct {
		region   string
		expected string
	}{
		{"us-east-1", "US East (N. Virginia)"},
		{"us-east-2", "US East (Ohio)"},
		{"us-west-1", "US West (N. California)"},
		{"us-west-2", "US West (Oregon)"},
		{"eu-west-1", "Europe (Ireland)"},
		{"eu-west-2", "Europe (London)"},
		{"eu-west-3", "Europe (Paris)"},
		{"eu-central-1", "Europe (Frankfurt)"},
		{"ap-northeast-1", "Asia Pacific (Tokyo)"},
		{"ap-southeast-1", "Asia Pacific (Singapore)"},
		{"ap-southeast-2", "Asia Pacific (Sydney)"},
		{"unknown-region", "US East (N. Virginia)"}, // Default fallback
	}

	for _, tt := range tests {
		t.Run(tt.region, func(t *testing.T) {
			result := service.getLocationFromRegion(tt.region)
			if result != tt.expected {
				t.Errorf("getLocationFromRegion(%v) = %v, want %v", tt.region, result, tt.expected)
			}
		})
	}
}

func TestService_setFallbackStoragePricing(t *testing.T) {
	service := NewService(&MockPricingClient{})
	priceData := &PriceData{
		StoragePrice: make(map[config.StorageClass]float64),
	}

	tests := []struct {
		name               string
		region             string
		expectedMultiplier float64
	}{
		{"US region", "us-east-1", 1.0},
		{"EU region", "eu-west-1", 1.1},
		{"Asia Pacific region", "ap-southeast-1", 1.1},
		{"Unknown region", "unknown-1", 1.0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset price data
			priceData.StoragePrice = make(map[config.StorageClass]float64)

			service.setFallbackStoragePricing(priceData, tt.region)

			// Check that all storage classes are set
			expectedClasses := []config.StorageClass{
				config.StorageClassStandard,
				config.StorageClassStandardIA,
				config.StorageClassOneZoneIA,
				config.StorageClassIntelligentTiering,
				config.StorageClassGlacier,
				config.StorageClassDeepArchive,
			}

			for _, class := range expectedClasses {
				price, exists := priceData.StoragePrice[class]
				if !exists {
					t.Errorf("setFallbackStoragePricing() missing price for %v", class)
					continue
				}
				if price <= 0 {
					t.Errorf("setFallbackStoragePricing() invalid price %v for %v", price, class)
				}
			}

			// Verify regional pricing multiplier is applied
			standardPrice := priceData.StoragePrice[config.StorageClassStandard]
			expectedStandardPrice := 0.023 * tt.expectedMultiplier
			if standardPrice != expectedStandardPrice {
				t.Errorf("setFallbackStoragePricing() standard price = %v, want %v", standardPrice, expectedStandardPrice)
			}
		})
	}
}

func TestService_setFallbackRequestPricing(t *testing.T) {
	service := NewService(&MockPricingClient{})
	priceData := &PriceData{
		RequestPrice: make(map[config.StorageClass]float64),
	}

	service.setFallbackRequestPricing(priceData)

	// Check that all storage classes have request pricing
	expectedClasses := []config.StorageClass{
		config.StorageClassStandard,
		config.StorageClassStandardIA,
		config.StorageClassOneZoneIA,
		config.StorageClassIntelligentTiering,
		config.StorageClassGlacier,
		config.StorageClassDeepArchive,
	}

	for _, class := range expectedClasses {
		price, exists := priceData.RequestPrice[class]
		if !exists {
			t.Errorf("setFallbackRequestPricing() missing price for %v", class)
			continue
		}
		if price <= 0 {
			t.Errorf("setFallbackRequestPricing() invalid price %v for %v", price, class)
		}
	}

	// Pin the corrected canonical values (#237). This table was previously 10x
	// too low here (Standard 0.0005); a >0 check let that bug survive.
	wantExact := map[config.StorageClass]float64{
		config.StorageClassStandard:    0.005,
		config.StorageClassGlacier:     0.03,
		config.StorageClassDeepArchive: 0.05,
	}
	for class, want := range wantExact {
		if got := priceData.RequestPrice[class]; got != want {
			t.Errorf("setFallbackRequestPricing()[%v] = %v, want %v", class, got, want)
		}
	}
}

func TestService_InvalidateCache(t *testing.T) {
	service := NewService(&MockPricingClient{})

	// Populate cache
	service.cache["us-east-1"] = &PriceData{Region: "us-east-1"}
	service.cache["eu-west-1"] = &PriceData{Region: "eu-west-1"}

	// Invalidate one region
	service.InvalidateCache("us-east-1")

	if _, exists := service.cache["us-east-1"]; exists {
		t.Error("InvalidateCache() should remove specified region")
	}

	if _, exists := service.cache["eu-west-1"]; !exists {
		t.Error("InvalidateCache() should not affect other regions")
	}
}

func TestService_InvalidateAllCache(t *testing.T) {
	service := NewService(&MockPricingClient{})

	// Populate cache
	service.cache["us-east-1"] = &PriceData{Region: "us-east-1"}
	service.cache["eu-west-1"] = &PriceData{Region: "eu-west-1"}

	// Invalidate all
	service.InvalidateAllCache()

	if len(service.cache) != 0 {
		t.Errorf("InvalidateAllCache() should clear all cache, got %d items", len(service.cache))
	}
}

func TestService_parseS3StorageProduct(t *testing.T) {
	service := NewService(&MockPricingClient{})
	priceData := &PriceData{
		StoragePrice: make(map[config.StorageClass]float64),
	}

	tests := []struct {
		name        string
		product     string
		expectError bool
		expected    map[config.StorageClass]float64
	}{
		{
			name:        "Valid Standard storage product",
			product:     createMockS3StorageProduct("Standard", "0.023"),
			expectError: false,
			expected: map[config.StorageClass]float64{
				config.StorageClassStandard: 0.023,
			},
		},
		{
			name:        "Valid Glacier Instant Retrieval storage product",
			product:     createMockS3StorageProduct("Glacier Instant Retrieval", "0.004"),
			expectError: false,
			expected: map[config.StorageClass]float64{
				config.StorageClassGlacierIR: 0.004,
			},
		},
		{
			name:        "Glacier Flexible Retrieval is Amazon Glacier",
			product:     createMockS3StorageProduct("Amazon Glacier", "0.0036"),
			expectError: false,
			expected: map[config.StorageClass]float64{
				config.StorageClassGlacier: 0.0036,
			},
		},
		{
			name: "AmazonS3's Glacier Deep Archive product is its staging charge",
			product: `{"serviceCode":"AmazonS3","product":{"attributes":{"volumeType":"Glacier Deep Archive",` +
				`"usagetype":"TimedStorage-GDA-Staging","servicecode":"AmazonS3"}},` +
				`"terms":{"OnDemand":{"T":{"priceDimensions":{"D":{"beginRange":"0","pricePerUnit":{"USD":"0.021"}}}}}}}`,
			expectError: true,
			expected:    map[config.StorageClass]float64{},
		},
		{
			name:        "Invalid JSON",
			product:     "invalid json",
			expectError: true,
			expected:    map[config.StorageClass]float64{},
		},
		{
			name:        "Unknown storage class",
			product:     createMockS3StorageProduct("Unknown Class", "0.001"),
			expectError: true,
			expected:    map[config.StorageClass]float64{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset price data
			priceData.StoragePrice = make(map[config.StorageClass]float64)

			err := service.parseS3StorageProduct(tt.product, priceData)

			if tt.expectError && err == nil {
				t.Errorf("parseS3StorageProduct() expected error but got nil")
			}
			if !tt.expectError && err != nil {
				t.Errorf("parseS3StorageProduct() unexpected error: %v", err)
			}

			if !tt.expectError {
				for class, expectedPrice := range tt.expected {
					if actualPrice, exists := priceData.StoragePrice[class]; !exists || actualPrice != expectedPrice {
						t.Errorf("parseS3StorageProduct() price for %v = %v, want %v", class, actualPrice, expectedPrice)
					}
				}
			}
		})
	}
}

func TestService_highestPrice_Egress(t *testing.T) {
	tests := []struct {
		name     string
		product  string
		expected float64
		egress   bool
	}{
		{
			name:     "Valid data transfer product",
			product:  createMockDataTransferProduct("0.09"),
			expected: 0.09,
			egress:   true,
		},
		{
			name:    "Not internet egress",
			product: transferProduct("USE1-CloudFront-Out-Bytes", "Amazon CloudFront", map[string]string{"0": "0.02"}),
		},
		{
			name:    "Invalid JSON",
			product: "invalid json",
		},
		{
			name:    "Missing price",
			product: `{"product": {"attributes": {"usagetype": "DataTransfer-Out-Bytes", "toLocation": "External", "transferType": "AWS Outbound"}}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, egress := highestPrice([]string{tt.product}, InternetEgressQuery())
			if result != tt.expected || egress != tt.egress {
				t.Errorf("highestPrice(egress) = %v, %v; want %v, %v", result, egress, tt.expected, tt.egress)
			}
		})
	}
}

// TestService_highestPrice_Requests: a request product prices its own class
// and tier and no other; the Price List value is per request (#1252, #1208).
func TestService_highestPrice_Requests(t *testing.T) {
	gir := createMockRequestProduct("S3-API-GIR-Tier1", "0.00002")
	get := createMockRequestProduct("S3-API-Tier2", "0.0000004")
	for _, class := range pricingfallback.Classes() {
		q, ok := RequestQuery("PUT", class)
		if !ok {
			continue
		}
		price, found := highestPrice([]string{gir, get, "invalid json"}, q)
		if class == config.StorageClassGlacierIR {
			if !found || math.Abs(price*requestsPerPriceUnit-0.02) > 1e-12 {
				t.Errorf("GLACIER_IR PUT = %v, %v; want 0.02 per 1,000", price*requestsPerPriceUnit, found)
			}
			continue
		}
		if found {
			t.Errorf("%s PUT priced at %v from another class's or tier's product", class, price)
		}
	}
}

// Edge case tests
func TestService_fetchS3StoragePricing_APIError(t *testing.T) {
	mockClient := &MockPricingClient{
		returnError: fmt.Errorf("API rate limit exceeded"),
	}
	service := NewService(mockClient)
	priceData := &PriceData{
		StoragePrice: make(map[config.StorageClass]float64),
	}

	err := service.fetchS3StoragePricing(context.Background(), "us-east-1", priceData)
	if err == nil {
		t.Error("fetchS3StoragePricing() should return error when API fails")
	}

	// Should have fallback pricing when API returns no data
	if len(priceData.StoragePrice) == 0 {
		t.Error("fetchS3StoragePricing() should set fallback pricing when API fails")
	}
}

func TestService_fetchDataTransferPricing_APIError(t *testing.T) {
	mockClient := &MockPricingClient{
		returnError: fmt.Errorf("API error"),
	}
	service := NewService(mockClient)
	priceData := &PriceData{}

	err := service.fetchDataTransferPricing(context.Background(), "us-east-1", priceData)
	if err == nil {
		t.Error("fetchDataTransferPricing() should return error when API fails")
	}

	// Should have fallback pricing
	if priceData.TransferPrice != 0.09 {
		t.Errorf("fetchDataTransferPricing() should set fallback price, got %v", priceData.TransferPrice)
	}
}

func TestService_fetchRequestPricing_APIError(t *testing.T) {
	mockClient := &MockPricingClient{
		returnError: fmt.Errorf("API error"),
	}
	service := NewService(mockClient)
	priceData := &PriceData{
		RequestPrice: make(map[config.StorageClass]float64),
	}

	err := service.fetchRequestPricing(context.Background(), "us-east-1", priceData)
	if err == nil {
		t.Error("fetchRequestPricing() should return error when API fails")
	}

	// Should have fallback pricing
	if len(priceData.RequestPrice) == 0 {
		t.Error("fetchRequestPricing() should set fallback pricing when API fails")
	}
}

// Concurrent access tests
func TestService_ConcurrentCacheAccess(t *testing.T) {
	service := NewService(&MockPricingClient{})

	// Test concurrent cache access using only public methods
	done := make(chan bool, 10)

	for i := 0; i < 10; i++ {
		go func(id int) {
			region := fmt.Sprintf("us-east-%d", id%2+1)

			// Use public methods only - GetPricing will populate cache
			_, err := service.GetPricing(context.Background(), region)
			if err != nil {
				t.Errorf("Concurrent GetPricing() failed: %v", err)
			}

			// Invalidate using public method
			service.InvalidateCache(region)
			done <- true
		}(i)
	}

	// Wait for all goroutines
	for i := 0; i < 10; i++ {
		<-done
	}
}

// Benchmark tests for performance verification
func BenchmarkService_GetPricing_CacheHit(b *testing.B) {
	service := NewService(&MockPricingClient{})

	// Pre-populate cache
	service.cache["us-east-1"] = &PriceData{
		StoragePrice: map[config.StorageClass]float64{
			config.StorageClassStandard: 0.023,
		},
		TransferPrice: 0.09,
		Region:        "us-east-1",
		UpdatedAt:     time.Now(),
	}

	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = service.GetPricing(ctx, "us-east-1")
	}
}

func BenchmarkStorageClassForProduct(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = StorageClassForProduct(map[string]string{"volumeType": "Standard - Infrequent Access"})
	}
}

// recordedRequestProducts returns the Price List "API Request" products in
// testdata, each as the JSON string GetProducts returns.
func recordedRequestProducts(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "pricelist-s3-api-request-us-east-1.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var docs []json.RawMessage
	if err := json.Unmarshal(raw, &docs); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	products := make([]string, len(docs))
	for i, d := range docs {
		products[i] = string(d)
	}
	return products
}

// TestService_RequestPricesArePerThousand is #1252: the Price List prices a
// request in USD per request, and PriceData.RequestPrice is USD per 1,000. The
// parsed price was stored as is, so it was 1,000x too low next to the fallback
// table, which is per 1,000.
func TestService_RequestPricesArePerThousand(t *testing.T) {
	products := recordedRequestProducts(t)
	svc := NewService(&MockPricingClient{
		getProductsFunc: func(_ context.Context, in *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
			for _, f := range in.Filters {
				if aws.ToString(f.Field) == "productFamily" && aws.ToString(f.Value) == "API Request" {
					return &pricing.GetProductsOutput{PriceList: products}, nil
				}
			}
			return &pricing.GetProductsOutput{}, nil
		},
	})

	data, err := svc.GetPricing(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing: %v", err)
	}
	// INTELLIGENT_TIERING has no group of its own and is priced at
	// STANDARD's (#1391).
	want := map[config.StorageClass]float64{
		config.StorageClassStandard:           0.005,
		config.StorageClassIntelligentTiering: 0.005,
		config.StorageClassStandardIA:         0.01,
		config.StorageClassOneZoneIA:          0.01,
		config.StorageClassGlacierIR:          0.02,
	}
	if len(data.RequestPrice) != len(want) {
		t.Errorf("RequestPrice = %v, want exactly %v", data.RequestPrice, want)
	}
	for class, w := range want {
		got, ok := data.RequestPrice[class]
		if !ok || math.Abs(got-w) > 1e-12 {
			t.Errorf("RequestPrice[%s] = %v, want %v per 1,000", class, got, w)
		}
		if fb := pricingfallback.PutRequestPrice(class); math.Abs(got-fb) > 1e-12 {
			t.Errorf("RequestPrice[%s] = %v live, %v in the fallback table", class, got, fb)
		}
	}
}
