package pricing

import (
	"context"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestRecordedStorageProducts_EachMapsToItsClass pins the mapping product by
// product: the 17 recorded products, by SKU, and the class each prices ("" for
// none). Staging, Express One Zone, Annotations, Files, Tags, Reduced
// Redundancy and the Intelligent-Tiering tiers other than frequent access price
// no class.
func TestRecordedStorageProducts_EachMapsToItsClass(t *testing.T) {
	want := map[string]config.StorageClass{
		"WP9ANXZGBYYSGJEA": config.StorageClassStandard,           // Standard
		"379GYJUQ5WFBUYGM": config.StorageClassStandardIA,         // Standard - Infrequent Access
		"KRY2B57FKTA8GJW7": config.StorageClassOneZoneIA,          // One Zone - Infrequent Access
		"T5CD4UDRVV44YE2T": config.StorageClassIntelligentTiering, // Intelligent-Tiering Frequent Access
		"NMJQ7TNW84EMBGZM": config.StorageClassGlacierIR,          // Glacier Instant Retrieval
		"ZGASJWMFVH7NM8RK": config.StorageClassGlacier,            // Amazon Glacier (overhead "Staging Storage 1", not staging)
		"KN2HN42HW8KW8MWS": "",                                    // Amazon Glacier Staging
		"EXB3YJ6YV5CRH4JN": "",                                    // Glacier Deep Archive, TimedStorage-GDA-Staging
		"CFF4F5FZYKV2GKYD": "",                                    // Express One Zone
		"KMKCKYYEKJBZ7B3F": "",                                    // Annotations
		"2N3NKSP5AF8HYTS2": "",                                    // Files
		"G76SDFUV63NSS6N2": "",                                    // Tags
		"M9D34X8ZHECCKKRU": "",                                    // Reduced Redundancy
		"M7WA952JTYFHTE64": "",                                    // Intelligent-Tiering Infrequent Access
		"J5H5J7F2H2NJEZZN": "",                                    // Intelligent-Tiering Archive Instant Access
		"UDS7BPFBC39U3TCH": "",                                    // IntelligentTieringArchiveAccess
		"82TFRVR9729PGTNP": "",                                    // IntelligentTieringDeepArchiveAccess
	}
	products, _ := recordedDocs(t, "pricelist-s3-storage-us-east-1.recorded.json")
	if len(products) != len(want) {
		t.Fatalf("recording has %d products, want %d", len(products), len(want))
	}
	for _, raw := range products {
		p, err := ParseProduct(raw)
		if err != nil {
			t.Fatalf("ParseProduct: %v", err)
		}
		sku := p.SKU()
		w, ok := want[sku]
		if !ok {
			t.Errorf("unexpected product %s (%s)", sku, p.Attributes["volumeType"])
			continue
		}
		if got := StorageClassForProduct(p.Attributes); got != w {
			t.Errorf("%s (%s, %s) prices %q, want %q", sku, p.Attributes["volumeType"], p.Attributes["usagetype"], got, w)
		}
	}
}

// TestStorageVolumeType_RoundTrips: the volumeType each class queries (the
// budget gate's path, pkg/aws/cost) names a product that maps back to that
// class (the estimate path, this package). DEEP_ARCHIVE has none.
func TestStorageVolumeType_RoundTrips(t *testing.T) {
	for _, class := range pricingfallback.Classes() {
		vt, ok := StorageVolumeType(class)
		_, live := wantRecordedStorage[class]
		if ok != live {
			t.Errorf("StorageVolumeType(%s) = %q, %v; want a volume type only for a class the recording prices", class, vt, ok)
			continue
		}
		if !ok {
			continue
		}
		if got := StorageClassForProduct(map[string]string{"volumeType": vt}); got != class {
			t.Errorf("volumeType %q maps to %q, want %q", vt, got, class)
		}
	}
	if vt, ok := StorageVolumeType(config.StorageClass("REDUCED_REDUNDANCY")); ok {
		t.Errorf("REDUCED_REDUNDANCY volume type = %q, want none", vt)
	}
}

// TestStorageClassForProduct_NeverAStagingProduct: a product whose usagetype
// or volumeType names staging prices no class, whatever else it says.
func TestStorageClassForProduct_NeverAStagingProduct(t *testing.T) {
	for _, attrs := range []map[string]string{
		{"volumeType": "Glacier Deep Archive", "usagetype": "TimedStorage-GDA-Staging"},
		{"volumeType": "Amazon Glacier", "usagetype": "TimedStorage-GlacierStaging"},
		{"volumeType": "Amazon Glacier Staging", "usagetype": "TimedStorage-GlacierByteHrs"},
		{"volumeType": "Standard", "usagetype": "USW2-TimedStorage-Staging"},
	} {
		if got := StorageClassForProduct(attrs); got != "" {
			t.Errorf("%v prices %q, want none", attrs, got)
		}
	}
}

// TestRecordedStandardTiers is #1277's check 3: STANDARD's tiers begin at 0,
// 51200 and 512000 GB, so its first tier (the price) is the first 50 TB's.
func TestRecordedStandardTiers(t *testing.T) {
	products, _ := recordedDocs(t, "pricelist-s3-storage-us-east-1.recorded.json")
	for _, raw := range products {
		p, err := ParseProduct(raw)
		if err != nil {
			t.Fatal(err)
		}
		if p.Attributes["volumeType"] != "Standard" {
			continue
		}
		begins := map[string]string{}
		for _, term := range p.Terms.OnDemand {
			for _, dim := range term.PriceDimensions {
				begins[dim.BeginRange] = dim.PricePerUnit.USD
			}
		}
		want := map[string]string{"0": "0.0230000000", "51200": "0.0220000000", "512000": "0.0210000000"}
		if len(begins) != len(want) {
			t.Fatalf("STANDARD tiers = %v, want %v", begins, want)
		}
		for b, usd := range want {
			if begins[b] != usd {
				t.Errorf("STANDARD tier at %s = %q, want %q", b, begins[b], usd)
			}
		}
		if got, ok := p.FirstTierPrice(); !ok || got != 0.023 {
			t.Errorf("STANDARD first tier = %v, %v; want 0.023", got, ok)
		}
		return
	}
	t.Fatal("no Standard product in the recording")
}

// TestService_RecordedTransfer: the recorded Data Transfer family carries
// fromLocation, not location, and lists S3's internet egress
// (DataTransfer-Out-Bytes to External) at $0.00: S3's egress is billed under
// the AWSDataTransfer service code, not AmazonS3. A $0 egress price is not used:
// the transfer price is the fallback table's.
func TestService_RecordedTransfer(t *testing.T) {
	client := recordedClient(t)
	data := &PriceData{}
	if err := NewService(client).fetchDataTransferPricing(context.Background(), "us-east-1", data); err != nil {
		t.Fatalf("fetchDataTransferPricing: %v", err)
	}
	if data.TransferPrice != pricingfallback.InternetEgressUSDPerGB {
		t.Errorf("TransferPrice = %v, want the fallback %v (the recorded egress is $0)", data.TransferPrice, pricingfallback.InternetEgressUSDPerGB)
	}
	products, _ := recordedDocs(t, "pricelist-s3-transfer-us-east-1.recorded.json")
	var egress int
	for _, raw := range products {
		p, err := ParseProduct(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !IsInternetEgress(p.Attributes) {
			continue
		}
		egress++
		if price, ok := p.FirstTierUSD(); !ok || price != 0 {
			t.Errorf("recorded internet egress = %v, %v; want the recorded $0", price, ok)
		}
	}
	if egress != 1 {
		t.Errorf("%d recorded products are internet egress, want 1 (DataTransfer-Out-Bytes to External)", egress)
	}
}
