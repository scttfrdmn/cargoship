package costs

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awspricing "github.com/aws/aws-sdk-go-v2/service/pricing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// requestFixture is the recorded-format Price List "API Request" products for
// us-east-1 that pkg/aws/pricing's tests also read.
var requestFixture = filepath.Join("..", "pricing", "testdata", "pricelist-s3-api-request-us-east-1.json")

// storageFixture is the hand-written Storage family the request fixture goes
// with: a region whose Storage family is empty is one the Price List doesn't
// list (#1391).
var storageFixture = filepath.Join("..", "pricing", "testdata", "pricelist-s3-storage-us-east-1.json")

// fixturePricingClient serves Price List products from a fixture, applying each
// TERM_MATCH filter the way GetProducts does: productFamily matches the
// product's family, any other field matches the product attribute of that name.
type fixturePricingClient struct {
	products []map[string]any
}

func newFixturePricingClient(t *testing.T, paths ...string) *fixturePricingClient {
	t.Helper()
	f := &fixturePricingClient{}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		var products []map[string]any
		if err := json.Unmarshal(raw, &products); err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		f.products = append(f.products, products...)
	}
	return f
}

func (f *fixturePricingClient) GetProducts(_ context.Context, in *awspricing.GetProductsInput, _ ...func(*awspricing.Options)) (*awspricing.GetProductsOutput, error) {
	out := &awspricing.GetProductsOutput{}
	for _, p := range f.products {
		product, _ := p["product"].(map[string]any)
		attrs, _ := product["attributes"].(map[string]any)
		match := true
		for _, filter := range in.Filters {
			field, want := aws.ToString(filter.Field), aws.ToString(filter.Value)
			var got any
			if field == "productFamily" {
				got = product["productFamily"]
			} else {
				got = attrs[field]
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

// TestRealTimePricing_RequestCostMatchesTheTable is #1252: --real-time-pricing
// read the Price List's per-request price as a per-1,000 price, so 1,000
// STANDARD PUTs cost $0.000005 instead of $0.005. With the recorded products, a
// class the Price List prices must cost what the canonical table says, and a
// class it doesn't must fall back to the table.
func TestRealTimePricing_RequestCostMatchesTheTable(t *testing.T) {
	ctx := context.Background()
	svc := pricing.NewService(newFixturePricingClient(t, requestFixture, storageFixture))
	calc := NewCalculatorWithPricing("us-east-1", svc)

	// The live path must actually be in use: the fixture prices five classes,
	// where the fallback table would fill in all of them. INTELLIGENT_TIERING
	// has no request group of its own and is priced at STANDARD's (#1391).
	data, err := svc.GetPricing(ctx, "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing: %v", err)
	}
	live := []config.StorageClass{
		config.StorageClassStandard,
		config.StorageClassIntelligentTiering,
		config.StorageClassStandardIA,
		config.StorageClassOneZoneIA,
		config.StorageClassGlacierIR,
	}
	if len(data.RequestPrice) != len(live) {
		t.Fatalf("parsed request prices = %v, want exactly %v from the fixture", data.RequestPrice, live)
	}
	for _, class := range live {
		if _, ok := data.RequestPrice[class]; !ok {
			t.Fatalf("fixture did not price %s: %v", class, data.RequestPrice)
		}
	}

	if got, want := calc.calculateRequestCost(ctx, 1000, config.StorageClassStandard), 0.005; math.Abs(got-want) > 1e-12 {
		t.Errorf("1,000 STANDARD PUTs = $%g, want $%g", got, want)
	}
	for _, class := range pricingfallback.Classes() {
		want := 10 * pricingfallback.PutRequestPrice(class) // 10,000 PUTs
		if got := calc.calculateRequestCost(ctx, 10000, class); math.Abs(got-want) > 1e-9 {
			t.Errorf("10,000 %s PUTs = $%g live, $%g from the table", class, got, want)
		}
	}

	// End to end, as estimate --real-time-pricing prices it: 1,000 STANDARD
	// archives cost $0.005 to upload.
	archives := make([]s3.Archive, 1000)
	for i := range archives {
		archives[i] = s3.Archive{Size: 1 << 20, StorageClass: config.StorageClassStandard}
	}
	est, err := calc.EstimateArchives(ctx, archives)
	if err != nil {
		t.Fatalf("EstimateArchives: %v", err)
	}
	if math.Abs(est.TotalUploadCost-0.005) > 1e-12 {
		t.Errorf("upload cost of 1,000 STANDARD archives = $%g, want $0.005", est.TotalUploadCost)
	}
	if math.Abs(est.RequestCosts.GlacierIR-0.02) > 1e-12 {
		t.Errorf("GLACIER_IR request cost of 1,000 archives = $%g, want $0.02", est.RequestCosts.GlacierIR)
	}
}
