package cost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// fixturePricingClient serves the recorded-format Price List products in
// testdata, applying the query as GetProducts does: only products of the
// service code asked for (a product without one is AmazonS3's), and each
// TERM_MATCH filter: productFamily matches the product's family, any other
// field the attribute of that name. It records every query's filters, and its
// service code under "serviceCode".
type fixturePricingClient struct {
	products []map[string]any

	mu      sync.Mutex
	queries []map[string]string
}

func newFixturePricingClient(t *testing.T) *fixturePricingClient {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "pricelist-s3-us-east-1.json"))
	require.NoError(t, err)
	var products []map[string]any
	require.NoError(t, json.Unmarshal(raw, &products))
	return &fixturePricingClient{products: products}
}

func (f *fixturePricingClient) GetProducts(_ context.Context, in *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	query := map[string]string{}
	for _, filter := range in.Filters {
		query[aws.ToString(filter.Field)] = aws.ToString(filter.Value)
	}
	service := aws.ToString(in.ServiceCode)
	f.mu.Lock()
	f.queries = append(f.queries, mergeService(query, service))
	f.mu.Unlock()

	out := &pricing.GetProductsOutput{}
	for _, p := range f.products {
		if code, _ := p["serviceCode"].(string); code != service && (code != "" || service != "AmazonS3") {
			continue
		}
		product, _ := p["product"].(map[string]any)
		attrs, _ := product["attributes"].(map[string]any)
		match := true
		for field, want := range query {
			got := attrs[field]
			if field == "productFamily" {
				got = product["productFamily"]
			}
			if got != want {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		doc, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		out.PriceList = append(out.PriceList, string(doc))
	}
	return out, nil
}

// mergeService returns query with its service code under "serviceCode".
func mergeService(query map[string]string, service string) map[string]string {
	out := map[string]string{"serviceCode": service}
	for k, v := range query {
		out[k] = v
	}
	return out
}

// queriedService reports whether any query of service filtered on field =
// value.
func (f *fixturePricingClient) queriedService(service, field, value string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.queries {
		if q["serviceCode"] == service && q[field] == value {
			return true
		}
	}
	return false
}

// queried reports whether any query filtered on field = value.
func (f *fixturePricingClient) queried(field, value string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.queries {
		if q[field] == value {
			return true
		}
	}
	return false
}

// TestLivePutPrice_AgreesWithTheTable is #1253: with the Pricing API on (the
// default), DEEP_ARCHIVE PUTs were priced from the Standard request group, at
// $0.005 per 1,000 instead of $0.05. For every modelled class, the live PUT
// price must agree with the canonical table: either the class's own verified
// request group priced it, or it has none and the table did.
func TestLivePutPrice_AgreesWithTheTable(t *testing.T) {
	for _, class := range pricingfallback.Classes() {
		t.Run(string(class), func(t *testing.T) {
			pm := newTestPricingManager(t, newFixturePricingClient(t))
			got, err := pm.getRequestPrice(context.Background(), "PUT", class, "us-east-1")
			require.NoError(t, err)
			assert.InDelta(t, pricingfallback.PutRequestPrice(class), got, 1e-9,
				"%s PUT per 1,000: live %v, table %v", class, got, pricingfallback.PutRequestPrice(class))
		})
	}
}

// TestLivePutPrice_ClassesWithAGroupUseIt pins that the classes with a verified
// request group really are priced from the API, so the agreement above isn't
// only the fallback.
func TestLivePutPrice_ClassesWithAGroupUseIt(t *testing.T) {
	// DEEP_ARCHIVE's group, S3-API-GDA-Tier1, and GLACIER's, Glacier-Tier1, are
	// under service codes of their own, which this hand-written fixture doesn't
	// hold; the recorded ones price them (pricing_recorded_test.go).
	live := map[config.StorageClass]string{
		config.StorageClassStandard:           "S3-API-Tier1",
		config.StorageClassIntelligentTiering: "S3-API-Tier1",
		config.StorageClassStandardIA:         "S3-API-SIA-Tier1",
		config.StorageClassOneZoneIA:          "S3-API-ZIA-Tier1",
		config.StorageClassGlacierIR:          "S3-API-GIR-Tier1",
	}
	for _, class := range pricingfallback.Classes() {
		client := newFixturePricingClient(t)
		pm := newTestPricingManager(t, client)
		_, err := pm.getRequestPrice(context.Background(), "PUT", class, "us-east-1")
		require.NoError(t, err)

		source := pm.cache.data["request_PUT_"+string(class)+"_us-east-1"].Source
		if group, ok := live[class]; ok {
			assert.True(t, client.queried("group", group), "%s must query %s", class, group)
			assert.Equal(t, "aws_api", source, "%s", class)
		} else if class == config.StorageClassDeepArchive {
			assert.True(t, client.queriedService("AmazonS3GlacierDeepArchive", "group", "S3-API-GDA-Tier1"), "DEEP_ARCHIVE must query its own group")
			assert.Equal(t, "fallback", source, "%s", class)
		} else if class == config.StorageClassGlacier {
			assert.True(t, client.queriedService("AmazonGlacier", "group", "Glacier-Tier1"), "GLACIER must query the Glacier service's group")
			assert.False(t, client.queried("group", "S3-API-GIR-Tier1"), "GLACIER must not query GIR's group")
			assert.Equal(t, "fallback", source, "%s", class)
		} else {
			assert.Empty(t, client.queries, "%s has no verified request group; it must not query one", class)
			assert.Equal(t, "fallback", source, "%s", class)
		}
	}
}

// TestEstimateArchivalCost_DeepArchiveRequestCost is #1253 end to end, through
// the estimate the budget gate uses: 1,000 DEEP_ARCHIVE PUTs cost $0.05.
func TestEstimateArchivalCost_DeepArchiveRequestCost(t *testing.T) {
	pm := newTestPricingManager(t, newFixturePricingClient(t))
	// 10,000 GB is 102,400 objects of 100 MB, each a multipart upload
	// (#1528): its complete at the PUT price, its create and two 64 MiB parts
	// at the part price, $0.005 per 1,000.
	est, err := pm.EstimateArchivalCost(context.Background(), 10000, 0, config.StorageClassDeepArchive, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 102.4*0.05+3*102.4*0.005, est.RequestCost, 1e-9)
}

// TestLiveStoragePrice_GlacierClasses pins the storage half of the GIR mix-up
// (#1208 fixed the request half): the Price List's "Glacier Instant Retrieval"
// volume type is GLACIER_IR, not GLACIER. GLACIER (Flexible Retrieval) is
// "Amazon Glacier" (the recorded Price List, #1391); this hand-written fixture
// has no such product, so GLACIER is priced from the table.
func TestLiveStoragePrice_GlacierClasses(t *testing.T) {
	client := newFixturePricingClient(t)
	pm := newTestPricingManager(t, client)
	got, err := pm.getStoragePrice(context.Background(), config.StorageClassGlacierIR, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.004, got, 1e-12)
	assert.True(t, client.queried("volumeType", "Glacier Instant Retrieval"), "GLACIER_IR must query its own volume type")
	assert.Equal(t, "aws_api", pm.cache.data["storage_GLACIER_IR_us-east-1"].Source)

	client = newFixturePricingClient(t)
	pm = newTestPricingManager(t, client)
	got, err = pm.getStoragePrice(context.Background(), config.StorageClassGlacier, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, pricingfallback.StoragePrice(config.StorageClassGlacier), got, 1e-12)
	assert.True(t, client.queried("volumeType", "Amazon Glacier"), "GLACIER must query its own volume type")
	assert.False(t, client.queried("volumeType", "Glacier Instant Retrieval"), "GLACIER must not be priced from Glacier Instant Retrieval's volume type")
}
