package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1277, #1391: the parser pinned to REAL Price List responses.
//
// testdata/*.recorded.json were recorded by hand from the AWS Price List API on
// 2026-12-03, outside CI, for us-east-1, and converted with
// `jq '[.PriceList[] | fromjson]'`. They hold public list prices only:
//
//   - pricelist-s3-storage-us-east-1: AmazonS3, the Storage family (17).
//   - pricelist-s3-transfer-us-east-1: AmazonS3, the Data Transfer family (3).
//   - pricelist-s3-api-request-us-east-1: AmazonS3, the API Request family (33).
//   - pricelist-s3-deeparchive-us-east-1: AmazonS3GlacierDeepArchive (22).
//   - pricelist-datatransfer-out-us-east-1: AWSDataTransfer, transferType AWS
//     Outbound (1).
//   - pricelist-glacier-us-east-1: AmazonGlacier, the Glacier vault service
//     (16). Its upload rate and per-GB retrieval rates are the S3 GLACIER
//     class's too (the S3 pricing page agrees); its retrieval request tiers
//     are the vault API's, not the class's RestoreObject.
//
// Two more were recorded the same way on 2026-12-04 for #1535, and are read
// only by TestRecordedIntelligentTiering_NoRetrievalFee: their storage
// products are already in the 2026-12-03 Storage recording, so recordedFiles
// leaves them out rather than serve each twice.
//
//   - pricelist-s3-intelligent-tiering-us-east-1: AmazonS3, storageClass
//     Intelligent-Tiering, every family (5, all storage).
//   - pricelist-s3-fee-us-east-1: AmazonS3, the Fee family (21).

// recordedFiles are every recorded price list.
var recordedFiles = []string{
	"pricelist-s3-storage-us-east-1.recorded.json",
	"pricelist-s3-transfer-us-east-1.recorded.json",
	"pricelist-s3-api-request-us-east-1.recorded.json",
	"pricelist-s3-deeparchive-us-east-1.recorded.json",
	"pricelist-datatransfer-out-us-east-1.recorded.json",
	"pricelist-glacier-us-east-1.recorded.json",
}

// recordedDocs returns the recorded products in testdata/name, each as the
// JSON string GetProducts returns, with their parsed form.
func recordedDocs(t *testing.T, name string) ([]string, []map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var docs []json.RawMessage
	if err := json.Unmarshal(raw, &docs); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	products := make([]string, len(docs))
	parsed := make([]map[string]any, len(docs))
	for i, d := range docs {
		products[i] = string(d)
		if err := json.Unmarshal(d, &parsed[i]); err != nil {
			t.Fatalf("parse %s product %d: %v", name, i, err)
		}
	}
	return products, parsed
}

// termMatchClient is a fake GetProducts over recorded products that applies
// the query the way the Price List API does: only the service code's products,
// and each TERM_MATCH filter: productFamily matches the product's family, any
// other field the product attribute of that name. A product without the
// attribute doesn't match. It counts calls, and records each call's service
// code.
type termMatchClient struct {
	docs     []map[string]any
	calls    int
	services []string
}

func (c *termMatchClient) GetProducts(_ context.Context, in *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	c.calls++
	c.services = append(c.services, aws.ToString(in.ServiceCode))
	out := &pricing.GetProductsOutput{}
	for _, d := range c.docs {
		if d["serviceCode"] != aws.ToString(in.ServiceCode) {
			continue
		}
		product, _ := d["product"].(map[string]any)
		attrs, _ := product["attributes"].(map[string]any)
		match := true
		for _, f := range in.Filters {
			field, want := aws.ToString(f.Field), aws.ToString(f.Value)
			got, ok := attrs[field]
			if field == "productFamily" {
				got, ok = product["productFamily"], true
			}
			if !ok || got != want {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		doc, err := json.Marshal(d)
		if err != nil {
			return nil, err
		}
		out.PriceList = append(out.PriceList, string(doc))
	}
	return out, nil
}

// recordedClient serves every recorded price list.
func recordedClient(t *testing.T) *termMatchClient {
	t.Helper()
	c := &termMatchClient{}
	for _, name := range recordedFiles {
		_, docs := recordedDocs(t, name)
		c.docs = append(c.docs, docs...)
	}
	return c
}

// wantRecordedStorage is every live storage price the recordings give, by the
// one class mapping: each class at its own storage product's first tier.
//
//   - GLACIER is volumeType "Amazon Glacier", $0.0036. It had no mapping, so it
//     was always priced from the fallback table.
//   - DEEP_ARCHIVE is AmazonS3GlacierDeepArchive's TimedStorage-GDA-ByteHrs,
//     $0.00099. AmazonS3's Storage family has only its staging charge,
//     TimedStorage-GDA-Staging at $0.021, which was priced as the class's
//     storage before #1391: 21x.
var wantRecordedStorage = map[config.StorageClass]float64{
	config.StorageClassStandard:           0.023,
	config.StorageClassStandardIA:         0.0125,
	config.StorageClassOneZoneIA:          0.01,
	config.StorageClassIntelligentTiering: 0.023,
	config.StorageClassGlacierIR:          0.004,
	config.StorageClassGlacier:            0.0036,
	config.StorageClassDeepArchive:        0.00099,
}

// TestService_RecordedStoragePriceList prices the recorded Storage family.
func TestService_RecordedStoragePriceList(t *testing.T) {
	data, err := NewService(recordedClient(t)).GetPricing(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing: %v", err)
	}
	for class, want := range wantRecordedStorage {
		if got, ok := data.StoragePrice[class]; !ok || math.Abs(got-want) > 1e-12 {
			t.Errorf("StoragePrice[%s] = %v (present %v), want %v", class, got, ok, want)
		}
	}
	for class, got := range data.StoragePrice {
		if _, ok := wantRecordedStorage[class]; !ok {
			t.Errorf("StoragePrice[%s] = %v, want no live price (the fallback table prices it)", class, got)
		}
	}
}

// TestFallbackTable_AgreesWithTheRecording: the fallback table's storage price
// for each class the recording prices is the recorded price. GLACIER was
// $0.004 (the recording: $0.0036) and INTELLIGENT_TIERING $0.0225 (its
// frequent-access tier: $0.023).
func TestFallbackTable_AgreesWithTheRecording(t *testing.T) {
	for class, want := range wantRecordedStorage {
		if got := pricingfallback.StoragePrice(class); math.Abs(got-want) > 1e-12 {
			t.Errorf("fallback StoragePrice(%s) = %v, the recorded price is %v", class, got, want)
		}
	}
}

// transferProduct is a Data Transfer product with one price dimension per
// beginRange in tiers.
func transferProduct(usagetype, toLocation string, tiers map[string]string) string {
	dims := map[string]any{}
	for begin, usd := range tiers {
		dims["D"+begin] = map[string]any{"beginRange": begin, "unit": "GB", "pricePerUnit": map[string]string{"USD": usd}}
	}
	doc := map[string]any{
		"product": map[string]any{
			"productFamily": "Data Transfer",
			"attributes": map[string]string{
				"usagetype":      usagetype,
				"toLocation":     toLocation,
				"fromLocation":   "US East (N. Virginia)",
				"fromRegionCode": "us-east-1",
				"transferType":   "AWS Outbound",
			},
		},
		"terms": map[string]any{"OnDemand": map[string]any{"T": map[string]any{"priceDimensions": dims}}},
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

// TestService_TransferPriceIsInternetEgress: the transfer price is internet
// egress's first tier, whatever else the family lists first. It was the first
// product with any positive price: CloudFront's, here, or an inter-region
// rate.
func TestService_TransferPriceIsInternetEgress(t *testing.T) {
	products := []string{
		transferProduct("USE1-CloudFront-Out-Bytes", "Amazon CloudFront", map[string]string{"0": "0.0200000000"}),
		transferProduct("USE1-USW2-AWS-Out-Bytes", "US West (Oregon)", map[string]string{"0": "0.0200000000"}),
		transferProduct("DataTransfer-Out-Bytes", "External", map[string]string{
			"0": "0.0900000000", "10240": "0.0850000000", "51200": "0.0700000000",
		}),
	}
	for i := 0; i < 50; i++ {
		client := &MockPricingClient{getProductsFunc: func(context.Context, *pricing.GetProductsInput, ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
			return &pricing.GetProductsOutput{PriceList: products}, nil
		}}
		data := &PriceData{}
		if err := NewService(client).fetchDataTransferPricing(context.Background(), "us-east-1", data); err != nil {
			t.Fatalf("fetchDataTransferPricing: %v", err)
		}
		if data.TransferPrice != 0.09 {
			t.Fatalf("TransferPrice = %v, want internet egress's first tier, 0.09", data.TransferPrice)
		}
	}
}

// TestService_TransferQuery: the egress query asks AWSDataTransfer for AWS
// Outbound transfer from the region, filtered on fromRegionCode, which its
// products carry (#1391). AmazonS3's own Data Transfer family, which it asked
// before, lists that egress at $0.00; and location, which it filtered on
// before #1277, matched none of them.
func TestService_TransferQuery(t *testing.T) {
	var fields []string
	client := &MockPricingClient{getProductsFunc: func(_ context.Context, in *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
		fields = append(fields, "service="+aws.ToString(in.ServiceCode))
		for _, f := range in.Filters {
			fields = append(fields, aws.ToString(f.Field)+"="+aws.ToString(f.Value))
		}
		return &pricing.GetProductsOutput{}, nil
	}}
	if err := NewService(client).fetchDataTransferPricing(context.Background(), "us-east-1", &PriceData{}); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"service=AWSDataTransfer": true, "fromRegionCode=us-east-1": true, "transferType=AWS Outbound": true}
	if len(fields) != len(want) {
		t.Fatalf("filters = %v, want %v", fields, want)
	}
	for _, f := range fields {
		if !want[f] {
			t.Errorf("filter %q, want only %v", f, want)
		}
	}
}

// TestService_FailedFetchIsNotRepeatedPerLookup: when the Price List can't be
// read (no credentials, no permission, offline), the failure is remembered, so
// the dozens of lookups one estimate makes don't each call the API again: with
// the API on by default, each would wait out the credential chain.
func TestService_FailedFetchIsNotRepeatedPerLookup(t *testing.T) {
	client := &MockPricingClient{returnError: errors.New("no credentials")}
	svc := NewService(client)
	for i := 0; i < 10; i++ {
		if _, err := svc.GetPricing(context.Background(), "us-east-1"); err == nil {
			t.Fatal("GetPricing succeeded with a failing API")
		}
	}
	if n := client.GetCallCount(); n != 1 {
		t.Errorf("GetProducts called %d times for 10 lookups, want 1", n)
	}
	// Another region is its own fetch.
	if _, err := svc.GetPricing(context.Background(), "us-west-2"); err == nil {
		t.Fatal("GetPricing succeeded with a failing API")
	}
	if n := client.GetCallCount(); n != 2 {
		t.Errorf("GetProducts called %d times after a second region, want 2", n)
	}
}
