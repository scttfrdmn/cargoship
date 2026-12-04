package pricing

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// intelligentTieringRecordedOn is the day the two Intelligent-Tiering
// recordings were taken (#1535).
const intelligentTieringRecordedOn = "2026-12-04"

// productOf returns a recorded product's family and attributes.
func productOf(t *testing.T, d map[string]any) (family string, attrs map[string]any) {
	t.Helper()
	product, ok := d["product"].(map[string]any)
	if !ok {
		t.Fatalf("recorded product has no product: %v", d)
	}
	attrs, _ = product["attributes"].(map[string]any)
	family, _ = product["productFamily"].(string)
	return family, attrs
}

// TestRecordedIntelligentTiering_NoRetrievalFee pins #1535 to the Price Lists
// recorded 2026-12-04: the INTELLIGENT_TIERING restore from an archive tier is
// priced at $0, and that is AWS's price, not a missing one.
//
//   - pricelist-s3-intelligent-tiering-us-east-1: AmazonS3, storageClass
//     Intelligent-Tiering, with no productFamily filter, so every family. It
//     is the five storage tiers and nothing else: no retrieval, restore or
//     request product.
//   - pricelist-s3-fee-us-east-1: AmazonS3's Fee family. No fee in it is
//     Intelligent-Tiering's. Its retrieval fees (Expedited-Retrieval-Bytes,
//     Peak-Restore-Bytes-Delta) are GLACIER's.
//
// The table has to price the retrieval at $0 at every tier, and the note a
// restore prints has to say "no fee", dated to the recording.
func TestRecordedIntelligentTiering_NoRetrievalFee(t *testing.T) {
	_, it := recordedDocs(t, "pricelist-s3-intelligent-tiering-us-east-1.recorded.json")
	var usage []string
	for _, d := range it {
		family, attrs := productOf(t, d)
		if d["serviceCode"] != "AmazonS3" || attrs["regionCode"] != "us-east-1" || attrs["storageClass"] != "Intelligent-Tiering" {
			t.Errorf("not an AmazonS3 us-east-1 Intelligent-Tiering product: %v", attrs)
		}
		if family != "Storage" {
			t.Errorf("%v is a %q product: an Intelligent-Tiering charge other than storage", attrs["usagetype"], family)
		}
		usage = append(usage, attrs["usagetype"].(string))
	}
	slices.Sort(usage)
	want := []string{
		"TimedStorage-INT-AA-ByteHrs", "TimedStorage-INT-AIA-ByteHrs", "TimedStorage-INT-DAA-ByteHrs",
		"TimedStorage-INT-FA-ByteHrs", "TimedStorage-INT-IA-ByteHrs",
	}
	if !slices.Equal(usage, want) {
		t.Errorf("Intelligent-Tiering products %v, want the storage tiers %v", usage, want)
	}

	_, fees := recordedDocs(t, "pricelist-s3-fee-us-east-1.recorded.json")
	if len(fees) != 21 {
		t.Errorf("%d Fee products, want the 21 recorded", len(fees))
	}
	tiering := regexp.MustCompile(`(?i)intelligent|(^|[^A-Za-z])INT-`)
	for _, d := range fees {
		family, attrs := productOf(t, d)
		if d["serviceCode"] != "AmazonS3" || family != "Fee" {
			t.Errorf("not an AmazonS3 Fee product: %s %v", family, attrs)
		}
		for k, v := range attrs {
			if s, _ := v.(string); tiering.MatchString(s) {
				t.Errorf("Fee product %v: %s = %q is an Intelligent-Tiering fee", attrs["usagetype"], k, s)
			}
		}
	}

	// The table, and what a restore says about it.
	var c *Contract
	for _, tier := range []string{"Expedited", "Standard", "Bulk"} {
		if got := c.Retrieval(config.StorageClassIntelligentTiering, tier, 1000, 100).Total(); got.ListCost != 0 || got.NetCost != 0 {
			t.Errorf("INTELLIGENT_TIERING retrieval at %s = %+v, want $0", tier, got)
		}
	}
	f := pricingfallback.Fallback{Class: config.StorageClassIntelligentTiering,
		Component: pricingfallback.ComponentRetrieval, Reason: pricingfallback.ReasonNotRead}
	if got, want := f.Message(time.Now(), true), "no fee, verified "+intelligentTieringRecordedOn; !strings.Contains(got, want) {
		t.Errorf("restore note = %q, want it to say %q", got, want)
	}
	if pricingfallback.IntelligentTieringNoRetrievalFeeOn != intelligentTieringRecordedOn {
		t.Errorf("IntelligentTieringNoRetrievalFeeOn = %s, want the recording's day %s",
			pricingfallback.IntelligentTieringNoRetrievalFeeOn, intelligentTieringRecordedOn)
	}
}
