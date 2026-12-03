package pricing

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1391: DEEP_ARCHIVE's own service code, AWSDataTransfer's egress and the API
// Request family, against the price lists recorded on 2026-12-03.

// setFirstTier sets the first-tier (beginRange 0) USD price of every product
// in docs whose usagetype is usagetype.
func setFirstTier(t *testing.T, docs []map[string]any, usagetype, usd string) {
	t.Helper()
	n := 0
	for _, d := range docs {
		attrs, _ := d["product"].(map[string]any)["attributes"].(map[string]any)
		if attrs["usagetype"] != usagetype {
			continue
		}
		for _, term := range d["terms"].(map[string]any)["OnDemand"].(map[string]any) {
			for _, dim := range term.(map[string]any)["priceDimensions"].(map[string]any) {
				dm := dim.(map[string]any)
				if dm["beginRange"] == "0" {
					dm["pricePerUnit"].(map[string]any)["USD"] = usd
					n++
				}
			}
		}
	}
	if n == 0 {
		t.Fatalf("no product with usagetype %q", usagetype)
	}
}

// TestService_RecordedEgress: the transfer price is AWSDataTransfer's internet
// egress at its first tier: $0.09 for the first 10 TB, not the $0.085, $0.07 or
// $0.05 of the tiers after it, nor AmazonS3's $0.00 listing (which left the
// table's price in use). A changed first-tier price shows it is the live one.
func TestService_RecordedEgress(t *testing.T) {
	client := recordedClient(t)
	data := &PriceData{}
	if err := NewService(client).fetchDataTransferPricing(context.Background(), "us-east-1", data); err != nil {
		t.Fatalf("fetchDataTransferPricing: %v", err)
	}
	if data.TransferPrice != 0.09 {
		t.Errorf("TransferPrice = %v, want the recorded first tier, 0.09", data.TransferPrice)
	}
	if !slices.Contains(client.services, "AWSDataTransfer") || slices.Contains(client.services, "AmazonS3") {
		t.Errorf("egress queried %v, want AWSDataTransfer only", client.services)
	}

	client = recordedClient(t)
	setFirstTier(t, client.docs, "DataTransfer-Out-Bytes", "0.0950000000")
	data = &PriceData{}
	if err := NewService(client).fetchDataTransferPricing(context.Background(), "us-east-1", data); err != nil {
		t.Fatalf("fetchDataTransferPricing: %v", err)
	}
	if data.TransferPrice != 0.095 {
		t.Errorf("TransferPrice = %v, want the live first tier, 0.095", data.TransferPrice)
	}
}

// wantRecordedPutPrices is each class's PUT price, USD per 1,000, in the
// recordings. INTELLIGENT_TIERING has no request group of its own and is
// priced at STANDARD's. DEEP_ARCHIVE's is AmazonS3GlacierDeepArchive's
// "PUT to Glacier Deep Archive" (operation PutObject), not its $0.005 multipart
// part and initiation rates. GLACIER's is AmazonGlacier's Requests-Tier1
// (AmazonS3 lists none for it).
var wantRecordedPutPrices = map[config.StorageClass]float64{
	config.StorageClassGlacier:            0.03,
	config.StorageClassStandard:           0.005,
	config.StorageClassIntelligentTiering: 0.005,
	config.StorageClassStandardIA:         0.01,
	config.StorageClassOneZoneIA:          0.01,
	config.StorageClassGlacierIR:          0.02,
	config.StorageClassDeepArchive:        0.05,
}

// TestService_RecordedRequestPrices prices the recorded API Request family,
// DEEP_ARCHIVE's and GLACIER's requests. DEEP_ARCHIVE, GLACIER and
// INTELLIGENT_TIERING had no live PUT price.
func TestService_RecordedRequestPrices(t *testing.T) {
	data, err := NewService(recordedClient(t)).GetPricing(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing: %v", err)
	}
	for class, want := range wantRecordedPutPrices {
		if got, ok := data.RequestPrice[class]; !ok || math.Abs(got-want) > 1e-12 {
			t.Errorf("RequestPrice[%s] = %v (present %v), want %v per 1,000", class, got, ok, want)
		}
	}
	for class, got := range data.RequestPrice {
		if _, ok := wantRecordedPutPrices[class]; !ok {
			t.Errorf("RequestPrice[%s] = %v, want no live price", class, got)
		}
	}
}

// TestService_RecordedRequests_OwnUsageTypeOnly: S3-API-Tier1 also holds
// Requests-Annotation-Tier1. STANDARD's PUT is priced from Requests-Tier1 only,
// whichever the API lists last.
func TestService_RecordedRequests_OwnUsageTypeOnly(t *testing.T) {
	client := recordedClient(t)
	setFirstTier(t, client.docs, "Requests-Annotation-Tier1", "0.0010000000")
	data, err := NewService(client).GetPricing(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("GetPricing: %v", err)
	}
	if got := data.RequestPrice[config.StorageClassStandard]; math.Abs(got-0.005) > 1e-12 {
		t.Errorf("STANDARD PUT = %v per 1,000, want Requests-Tier1's 0.005, not the annotation tier's", got)
	}
}

// TestRecorded_DeepArchiveGetRate confirms the table's DEEP_ARCHIVE GET rate
// (#1277): neither price list has a GET tier for DEEP_ARCHIVE
// (AmazonS3GlacierDeepArchive lists PUT-tier, restore and lifecycle requests
// only), so its GETs are AmazonS3's "GET and all other requests" tier,
// Requests-Tier2, $0.0004 per 1,000. pkg/aws/costs once had $0.0002.
func TestRecorded_DeepArchiveGetRate(t *testing.T) {
	_, gda := recordedDocs(t, "pricelist-s3-deeparchive-us-east-1.recorded.json")
	for _, d := range gda {
		attrs, _ := d["product"].(map[string]any)["attributes"].(map[string]any)
		if ut, _ := attrs["usagetype"].(string); strings.Contains(ut, "Tier2") {
			t.Errorf("AmazonS3GlacierDeepArchive lists %s: a DEEP_ARCHIVE GET tier", ut)
		}
	}
	_, requests := recordedDocs(t, "pricelist-s3-api-request-us-east-1.recorded.json")
	found := false
	for _, d := range requests {
		attrs, _ := d["product"].(map[string]any)["attributes"].(map[string]any)
		if attrs["usagetype"] != "Requests-Tier2" {
			continue
		}
		found = true
		for _, term := range d["terms"].(map[string]any)["OnDemand"].(map[string]any) {
			for _, dim := range term.(map[string]any)["priceDimensions"].(map[string]any) {
				usd := dim.(map[string]any)["pricePerUnit"].(map[string]any)["USD"]
				if usd != "0.0000004000" {
					t.Errorf("Requests-Tier2 = %v a request, want 0.0000004", usd)
				}
			}
		}
	}
	if !found {
		t.Fatal("no Requests-Tier2 product in the recording")
	}
	if got := pricingfallback.GetRequestPrice(config.StorageClassDeepArchive); got != 0.0004 {
		t.Errorf("fallback DEEP_ARCHIVE GET = %v per 1,000, want 0.0004", got)
	}
}
