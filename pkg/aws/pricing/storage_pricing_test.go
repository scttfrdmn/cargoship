package pricing

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1277: --real-time-pricing storage parsing.
//
// testdata/pricelist-s3-storage-us-east-1.json is HAND-WRITTEN in the
// documented GetProducts PriceList shape (FormatVersion aws_v1); it is not a
// recording. Several classes share a broad `storageClass` value ("Infrequent
// Access", "Intelligent-Tiering", "Archive") and only `volumeType` tells them
// apart; STANDARD and Intelligent-Tiering Frequent Access carry three price
// tiers each, listed highest first. Its AmazonS3 "Glacier Deep Archive"
// product (usagetype TimedStorage-GDA-ByteHrs) is not in the real response:
// that product is AmazonS3GlacierDeepArchive's, and AmazonS3's Storage family
// has only the staging charge. So this one prices nothing. The parser is
// pinned against real responses in recorded_pricelist_test.go (#1277, #1391).

// storageFixtureProducts returns the fixture's products, each as the JSON
// string GetProducts returns.
func storageFixtureProducts(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "pricelist-s3-storage-us-east-1.json"))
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

// wantFixtureStorage is what the fixture prices: each class at its own
// volumeType's first tier. DEEP_ARCHIVE is absent: the fixture has no
// AmazonS3GlacierDeepArchive product. Express One Zone and the
// Intelligent-Tiering infrequent and archive tiers are not classes CargoShip
// prices.
var wantFixtureStorage = map[config.StorageClass]float64{
	config.StorageClassStandard:           0.023,
	config.StorageClassStandardIA:         0.0125,
	config.StorageClassOneZoneIA:          0.01,
	config.StorageClassIntelligentTiering: 0.023,
	config.StorageClassGlacierIR:          0.004,
	config.StorageClassGlacier:            0.0036,
}

// pagedStorageClient is a fake GetProducts that serves the Storage family in
// pages of perPage products, with NextToken carrying the next offset. Other
// families return nothing.
type pagedStorageClient struct {
	products []string
	perPage  int

	mu     sync.Mutex
	tokens []string // NextToken of each Storage call, "" for the first
}

func (c *pagedStorageClient) GetProducts(_ context.Context, in *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	storage := false
	for _, f := range in.Filters {
		if aws.ToString(f.Field) == "productFamily" && aws.ToString(f.Value) == "Storage" {
			storage = true
		}
	}
	if !storage {
		return &pricing.GetProductsOutput{}, nil
	}
	c.mu.Lock()
	c.tokens = append(c.tokens, aws.ToString(in.NextToken))
	c.mu.Unlock()

	start := 0
	if tok := aws.ToString(in.NextToken); tok != "" {
		n, err := strconv.Atoi(tok)
		if err != nil {
			return nil, err
		}
		start = n
	}
	end := min(start+c.perPage, len(c.products))
	out := &pricing.GetProductsOutput{PriceList: c.products[start:end]}
	if end < len(c.products) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

func assertStoragePrices(t *testing.T, got map[config.StorageClass]float64) {
	t.Helper()
	for class, want := range wantFixtureStorage {
		if p, ok := got[class]; !ok || math.Abs(p-want) > 1e-12 {
			t.Errorf("StoragePrice[%s] = %v (present %v), want %v", class, p, ok, want)
		}
	}
	for class, p := range got {
		if _, ok := wantFixtureStorage[class]; !ok {
			t.Errorf("StoragePrice[%s] = %v, want no live price", class, p)
		}
	}
}

// TestService_StorageClassByVolumeType: classes that share a storageClass
// attribute each get their own volumeType's price. Picking by storageClass
// gave STANDARD_IA the last "Infrequent Access" product's price (ONEZONE_IA's),
// GLACIER the last "Archive" one's (DEEP_ARCHIVE's), and ONEZONE_IA and
// GLACIER_IR nothing.
func TestService_StorageClassByVolumeType(t *testing.T) {
	products := storageFixtureProducts(t)
	svc := NewService(&pagedStorageClient{products: products, perPage: len(products)})
	data, err := svc.GetPricing(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing: %v", err)
	}
	assertStoragePrices(t, data.StoragePrice)
}

// TestService_StorageFirstTierEveryTime: a tiered product is priced at its
// first tier (beginRange 0) on every parse. Taking whichever tier a map
// iteration reached first gave STANDARD $0.021, $0.022 or $0.023 from one run
// to the next.
func TestService_StorageFirstTierEveryTime(t *testing.T) {
	standard := storageFixtureProducts(t)[0]
	svc := NewService(&pagedStorageClient{})
	seen := map[float64]int{}
	for i := 0; i < 200; i++ {
		data := &PriceData{StoragePrice: map[config.StorageClass]float64{}}
		if err := svc.parseS3StorageProduct(standard, data); err != nil {
			t.Fatalf("parse: %v", err)
		}
		seen[data.StoragePrice[config.StorageClassStandard]]++
	}
	if len(seen) != 1 || seen[0.023] != 200 {
		t.Errorf("STANDARD prices over 200 parses = %v, want 0.023 every time", seen)
	}
}

// TestService_StoragePricingFollowsPages: GetProducts pages its results, and
// a class on a later page is priced. Only the first page was read.
func TestService_StoragePricingFollowsPages(t *testing.T) {
	products := storageFixtureProducts(t)
	client := &pagedStorageClient{products: products, perPage: 3}
	svc := NewService(client)
	data, err := svc.GetPricing(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing: %v", err)
	}
	assertStoragePrices(t, data.StoragePrice)
	if want := []string{"", "3", "6", "9"}; !slices.Equal(client.tokens, want) {
		t.Errorf("Storage calls sent NextToken %q, want %q", client.tokens, want)
	}
}

// repeatingTokenClient returns the same NextToken on every page.
type repeatingTokenClient struct{ calls int }

func (c *repeatingTokenClient) GetProducts(context.Context, *pricing.GetProductsInput, ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	c.calls++
	return &pricing.GetProductsOutput{NextToken: aws.String("same")}, nil
}

// TestService_RepeatedTokenEndsTheListing: a server that hands back the token
// it was given ends the listing instead of looping forever.
func TestService_RepeatedTokenEndsTheListing(t *testing.T) {
	client := &repeatingTokenClient{}
	if _, err := NewService(client).getAllProducts(context.Background(), &pricing.GetProductsInput{}); err != nil {
		t.Fatalf("getAllProducts: %v", err)
	}
	if client.calls != 2 {
		t.Errorf("GetProducts called %d times, want 2 (the second repeats the token)", client.calls)
	}
}
