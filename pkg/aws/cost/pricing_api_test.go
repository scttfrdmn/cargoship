package cost

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// fakePricingClient is a pricingAPIClient that returns canned Price List
// products (or an error) without touching AWS.
type fakePricingClient struct {
	products []string
	err      error
}

func (f *fakePricingClient) GetProducts(_ context.Context, _ *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pricing.GetProductsOutput{PriceList: f.products}, nil
}

// newTestPricingManager builds a PricingManager wired to a fake pricing client
// with the API enabled.
func newTestPricingManager(t *testing.T, client pricingAPIClient) *PricingManager {
	t.Helper()
	pm, err := NewPricingManager(&config.PricingConfig{
		UseAWSPricingAPI:     true,
		Currency:             "USD",
		PricingCacheDuration: "24h",
	}, aws.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	pm.pricingAPI = client
	return pm
}

func storageProduct(volumeType, usd string) string {
	return fmt.Sprintf(`{"product":{"attributes":{"volumeType":%q,"regionCode":"us-east-1"}},`+
		`"terms":{"OnDemand":{"K.T":{"priceDimensions":{"K.T.D":{"beginRange":"0","unit":"GB-Mo","pricePerUnit":{"USD":%q}}}}}}}`,
		volumeType, usd)
}

func requestProduct(group, usdPerRequest string) string {
	return fmt.Sprintf(`{"product":{"attributes":{"group":%q,"regionCode":"us-east-1"}},`+
		`"terms":{"OnDemand":{"K.T":{"priceDimensions":{"K.T.D":{"beginRange":"0","unit":"Requests","pricePerUnit":{"USD":%q}}}}}}}`,
		group, usdPerRequest)
}

func TestGetAWSStoragePrice_FromAPI(t *testing.T) {
	pm := newTestPricingManager(t, &fakePricingClient{
		products: []string{storageProduct("Standard", "0.0230000000")},
	})
	price, err := pm.getAWSStoragePrice(context.Background(), config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.023, price, 1e-9)
}

func TestGetAWSStoragePrice_UnmappedClass(t *testing.T) {
	pm := newTestPricingManager(t, &fakePricingClient{})
	_, err := pm.getAWSStoragePrice(context.Background(), config.StorageClass("BOGUS"), "us-east-1")
	assert.Error(t, err)
}

func TestGetAWSRequestPrice_ScalesToPerThousand(t *testing.T) {
	pm := newTestPricingManager(t, &fakePricingClient{
		products: []string{requestProduct("S3-API-Tier1", "0.0000050000")},
	})
	// $0.000005 per request → $0.005 per 1,000.
	price, err := pm.getAWSRequestPrice(context.Background(), "PUT", config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.005, price, 1e-9)
}

func TestGetAWSRequestPrice_UsesClassGroup(t *testing.T) {
	// A Glacier IR PUT must query the S3-API-GIR-Tier1 group, so a fake returning
	// only that product resolves; a Standard query against the same fake would
	// too (the fake ignores filters), so assert the price flows through.
	pm := newTestPricingManager(t, &fakePricingClient{
		products: []string{requestProduct("S3-API-GIR-Tier1", "0.0000200000")},
	})
	price, err := pm.getAWSRequestPrice(context.Background(), "PUT", config.StorageClassGlacierIR, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.02, price, 1e-9) // $0.00002/request → $0.02/1,000

	// #1208: GLACIER (Flexible Retrieval) is not GIR. It has no request product
	// in the Price List, so the live lookup refuses and the caller uses the
	// static table.
	_, err = pm.getAWSRequestPrice(context.Background(), "PUT", config.StorageClassGlacier, "us-east-1")
	assert.Error(t, err, "GLACIER must not be priced from the Glacier Instant Retrieval group")
}

func TestGetAWSRequestPrice_UnmappedType(t *testing.T) {
	pm := newTestPricingManager(t, &fakePricingClient{})
	_, err := pm.getAWSRequestPrice(context.Background(), "DELETE", config.StorageClassStandard, "us-east-1")
	assert.Error(t, err)
}

func TestQueryAWSPrice_NoUsablePrice(t *testing.T) {
	pm := newTestPricingManager(t, &fakePricingClient{products: []string{`{"bogus":true}`}})
	q, _ := pricelist.StorageQuery(config.StorageClassStandard)
	_, err := pm.queryAWSPrice(context.Background(), "us-east-1", q)
	assert.Error(t, err)
}

func TestQueryAWSPrice_APIError(t *testing.T) {
	pm := newTestPricingManager(t, &fakePricingClient{err: fmt.Errorf("boom")})
	q, _ := pricelist.StorageQuery(config.StorageClassStandard)
	_, err := pm.queryAWSPrice(context.Background(), "us-east-1", q)
	assert.Error(t, err)
}

// TestGetRequestPrice_FallsBackOnAPIError confirms getRequestPrice returns the
// static fallback (not an error) when the API call fails, so cost estimation
// keeps working offline.
func TestGetRequestPrice_FallsBackOnAPIError(t *testing.T) {
	pm := newTestPricingManager(t, &fakePricingClient{err: fmt.Errorf("no network")})
	price, err := pm.getRequestPrice(context.Background(), "PUT", config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.005, price, 1e-9) // corrected fallback
}

func TestGetRequestPrice_UsesAPIWhenAvailable(t *testing.T) {
	pm := newTestPricingManager(t, &fakePricingClient{
		products: []string{requestProduct("S3-API-Tier2", "0.0000004000")},
	})
	price, err := pm.getRequestPrice(context.Background(), "GET", config.StorageClassStandard, "eu-west-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.0004, price, 1e-9)
}

// TestStorageQuery_UsesTheSharedMapping: the budget gate's storage query is
// the one mapping pkg/aws/pricing holds for both live-pricing paths (#1277): the
// two packages each had a copy. DEEP_ARCHIVE's is under its own service code,
// AmazonS3GlacierDeepArchive (#1391).
func TestStorageQuery_UsesTheSharedMapping(t *testing.T) {
	want := map[config.StorageClass]string{
		config.StorageClassStandard:           "Standard",
		config.StorageClassStandardIA:         "Standard - Infrequent Access",
		config.StorageClassOneZoneIA:          "One Zone - Infrequent Access",
		config.StorageClassIntelligentTiering: "Intelligent-Tiering Frequent Access",
		config.StorageClassGlacierIR:          "Glacier Instant Retrieval",
		config.StorageClassGlacier:            "Amazon Glacier",
		config.StorageClassDeepArchive:        "Glacier Deep Archive",
	}
	for _, sc := range pricingfallback.Classes() {
		q, ok := pricelist.StorageQuery(sc)
		require.True(t, ok, "%s has a storage query", sc)
		assert.Equal(t, want[sc], q.Filters["volumeType"], "shared volume type for %s", sc)
		client := newFixturePricingClient(t)
		pm := newTestPricingManager(t, client)
		_, err := pm.getStoragePrice(context.Background(), sc, "us-east-1")
		require.NoError(t, err)
		assert.True(t, client.queriedService(q.ServiceCode, "volumeType", want[sc]), "%s must query %s volumeType %q", sc, q.ServiceCode, want[sc])
	}
}

// TestRequestQuery_Groups: the budget gate's request query is the shared
// mapping's (pricing.RequestQuery): the class selects the group (#252), GIR is
// GLACIER_IR (#1208), DEEP_ARCHIVE's PUT is its own service's (#1253, #1391),
// GLACIER's PUT is the Glacier service's (AmazonGlacier), and
// INTELLIGENT_TIERING is STANDARD's. GLACIER and DEEP_ARCHIVE have no GET tier
// of their own, so their GETs query nothing.
func TestRequestQuery_Groups(t *testing.T) {
	cases := []struct {
		verb    string
		sc      config.StorageClass
		service string
		group   string
	}{
		{"PUT", config.StorageClassStandard, "AmazonS3", "S3-API-Tier1"},
		{"POST", config.StorageClassStandard, "AmazonS3", "S3-API-Tier1"},
		{"COPY", config.StorageClassStandard, "AmazonS3", "S3-API-Tier1"},
		{"LIST", config.StorageClassStandard, "AmazonS3", "S3-API-Tier1"},
		{"GET", config.StorageClassStandard, "AmazonS3", "S3-API-Tier2"},
		{"SELECT", config.StorageClassStandard, "AmazonS3", "S3-API-Tier2"},
		{"PUT", config.StorageClassStandardIA, "AmazonS3", "S3-API-SIA-Tier1"},
		{"GET", config.StorageClassStandardIA, "AmazonS3", "S3-API-SIA-Tier2"},
		{"PUT", config.StorageClassOneZoneIA, "AmazonS3", "S3-API-ZIA-Tier1"},
		{"GET", config.StorageClassOneZoneIA, "AmazonS3", "S3-API-ZIA-Tier2"},
		{"PUT", config.StorageClassGlacierIR, "AmazonS3", "S3-API-GIR-Tier1"},
		{"GET", config.StorageClassGlacierIR, "AmazonS3", "S3-API-GIR-Tier2"},
		{"PUT", config.StorageClassIntelligentTiering, "AmazonS3", "S3-API-Tier1"},
		{"GET", config.StorageClassIntelligentTiering, "AmazonS3", "S3-API-Tier2"},
		{"PUT", config.StorageClassDeepArchive, "AmazonS3GlacierDeepArchive", "S3-API-GDA-Tier1"},
		{"PUT", config.StorageClassGlacier, "AmazonGlacier", "Glacier-Tier1"},
	}
	for _, c := range cases {
		q, ok := pricelist.RequestQuery(c.verb, c.sc)
		if assert.True(t, ok, "%s %s", c.verb, c.sc) {
			assert.Equal(t, c.service, q.ServiceCode, "%s %s service", c.verb, c.sc)
			assert.Equal(t, c.group, q.Filters["group"], "%s %s group", c.verb, c.sc)
		}
	}
	for _, none := range []struct {
		verb string
		sc   config.StorageClass
	}{{"DELETE", config.StorageClassStandard}, {"GET", config.StorageClassGlacier}, {"GET", config.StorageClassDeepArchive}} {
		q, ok := pricelist.RequestQuery(none.verb, none.sc)
		assert.False(t, ok, "%s %s = %+v, want no request product", none.verb, none.sc, q)
	}
}
