package pricing

import (
	"math"
	"strings"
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
	// AmazonS3GlacierDeepArchive's one storage product is DEEP_ARCHIVE's.
	gda, _ := recordedDocs(t, "pricelist-s3-deeparchive-us-east-1.recorded.json")
	want["SKAKWE8C8SPXCVHA"] = config.StorageClassDeepArchive // TimedStorage-GDA-ByteHrs
	var others int
	for _, raw := range gda {
		p, err := ParseProduct(raw)
		if err != nil {
			t.Fatal(err)
		}
		if p.SKU() == "SKAKWE8C8SPXCVHA" {
			products = append(products, raw)
		} else if got := StorageClassForProduct(p.Attributes); got != "" {
			t.Errorf("Deep Archive product %s (%s) prices storage of %s, want none", p.SKU(), p.Attributes["usagetype"], got)
		} else {
			others++
		}
	}
	if others != 21 {
		t.Errorf("%d other Deep Archive products, want 21", others)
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

// TestStorageQuery_RoundTrips: the query each class's storage price takes (the
// budget gate's path, pkg/aws/cost) matches exactly one recorded product, the
// one the estimate path (this package) maps to that class, at the recorded
// price. DEEP_ARCHIVE's is under AmazonS3GlacierDeepArchive.
func TestStorageQuery_RoundTrips(t *testing.T) {
	all := allRecordedProducts(t)
	for _, class := range pricingfallback.Classes() {
		q, ok := StorageQuery(class)
		want, live := wantRecordedStorage[class]
		if ok != live {
			t.Errorf("StorageQuery(%s) = %+v, %v; want a query only for a class the recordings price", class, q, ok)
			continue
		}
		if !ok {
			continue
		}
		var matched []float64
		for _, p := range all {
			if !p.Matches(q) {
				continue
			}
			if StorageClassForProduct(p.Attributes) != class {
				t.Errorf("%s's query matches %s, which maps to %q", class, p.SKU(), StorageClassForProduct(p.Attributes))
			}
			price, _ := p.FirstTierPrice()
			matched = append(matched, price)
		}
		if len(matched) != 1 || math.Abs(matched[0]-want) > 1e-12 {
			t.Errorf("%s's query matches prices %v, want exactly %v", class, matched, want)
		}
	}
	if q, ok := StorageQuery(config.StorageClass("REDUCED_REDUNDANCY")); ok {
		t.Errorf("REDUCED_REDUNDANCY query = %+v, want none", q)
	}
	if q, _ := StorageQuery(config.StorageClassDeepArchive); q.ServiceCode != ServiceS3DeepArchive {
		t.Errorf("DEEP_ARCHIVE storage service = %q, want %s", q.ServiceCode, ServiceS3DeepArchive)
	}
}

// allRecordedProducts parses every recorded product.
func allRecordedProducts(t *testing.T) []Product {
	t.Helper()
	var all []Product
	for _, name := range recordedFiles {
		docs, _ := recordedDocs(t, name)
		for _, raw := range docs {
			p, err := ParseProduct(raw)
			if err != nil {
				t.Fatal(err)
			}
			all = append(all, p)
		}
	}
	return all
}

// TestRequestQuery_EachTierItsOwnProduct: each class and tier with a live
// request price matches exactly one recorded product (for DEEP_ARCHIVE's PUT,
// one of the 15 Requests-GDA-Tier1 products: operation PutObject; for
// GLACIER's, AmazonGlacier's Requests-Tier1, not STANDARD's of the same
// usagetype), at the fallback table's price, which the recordings confirm.
// GLACIER and DEEP_ARCHIVE have no GET tier of their own: the table's.
func TestRequestQuery_EachTierItsOwnProduct(t *testing.T) {
	all := allRecordedProducts(t)
	for _, class := range pricingfallback.Classes() {
		for _, verb := range []string{"PUT", "GET"} {
			q, ok := RequestQuery(verb, class)
			noLive := verb == "GET" && (class == config.StorageClassGlacier || class == config.StorageClassDeepArchive)
			if ok == noLive {
				t.Errorf("RequestQuery(%s, %s) ok = %v", verb, class, ok)
				continue
			}
			if !ok {
				continue
			}
			var matched []string
			var price float64
			for _, p := range all {
				if p.Matches(q) && familyFits(p, q) {
					matched = append(matched, p.SKU()+" "+p.Attributes["usagetype"]+" "+p.Attributes["operation"])
					price, _ = p.FirstTierPrice()
				}
			}
			if len(matched) != 1 {
				t.Errorf("%s %s matches %v, want exactly one product", verb, class, matched)
				continue
			}
			want := pricingfallback.RequestPrice(verb, class)
			if got := price * 1000; math.Abs(got-want) > 1e-12 {
				t.Errorf("%s %s: recorded %v per 1,000, the table has %v", verb, class, got, want)
			}
		}
	}
	for _, verb := range []string{"DELETE", "BOGUS"} {
		if q, ok := RequestQuery(verb, config.StorageClassStandard); ok {
			t.Errorf("RequestQuery(%s) = %+v, want none", verb, q)
		}
	}
}

// familyFits reports whether p passes q's productFamily filter, which the API
// applies and Matches leaves to it.
func familyFits(p Product, q Query) bool {
	f, ok := q.Filters["productFamily"]
	return !ok || p.Product.ProductFamily == f
}

// TestInternetEgressQuery_TheRecordedProduct: the egress query matches
// AWSDataTransfer's one recorded product, at its first tier. AmazonS3's own
// Data Transfer family lists the same egress at $0.00 and isn't asked.
func TestInternetEgressQuery_TheRecordedProduct(t *testing.T) {
	q := InternetEgressQuery()
	if q.ServiceCode != ServiceDataTransfer || !q.FromRegion {
		t.Fatalf("InternetEgressQuery = %+v", q)
	}
	var matched []float64
	for _, p := range allRecordedProducts(t) {
		if p.Matches(q) {
			price, _ := p.FirstTierPrice()
			matched = append(matched, price)
		}
	}
	if len(matched) != 1 || matched[0] != 0.09 {
		t.Errorf("egress query matches %v, want exactly AWSDataTransfer's $0.09", matched)
	}
	if matched[0] != pricingfallback.InternetEgressUSDPerGB {
		t.Errorf("the fallback egress %v isn't the recorded %v", pricingfallback.InternetEgressUSDPerGB, matched[0])
	}
}

// TestRecordedRestorePrices_AgreeWithTheTable: the restore prices the
// recordings hold are the table's. DEEP_ARCHIVE's standard and bulk restore
// requests were 4x and 10x too low; GLACIER's bulk restore requests and bulk
// retrieval are free. GLACIER's restore requests are AmazonS3's own
// (Requests-Tier5, Tier6); AmazonGlacier's request tiers are the vault API's
// and aren't compared. Its per-GB retrieval rates are, as the S3 pricing page
// gives the GLACIER class the same.
func TestRecordedRestorePrices_AgreeWithTheTable(t *testing.T) {
	want := map[string]float64{ // service/usagetype -> the table's price, per 1,000 requests or per GB
		"AmazonS3GlacierDeepArchive/Requests-GDA-Tier3":       pricingfallback.DeepArchiveRestoreRequestStandard,
		"AmazonS3GlacierDeepArchive/Requests-GDA-Tier5":       pricingfallback.DeepArchiveRestoreRequestBulk,
		"AmazonS3GlacierDeepArchive/Standard-Retrieval-Bytes": pricingfallback.DeepArchiveRetrievalPerGBStandard,
		"AmazonS3GlacierDeepArchive/Bulk-Retrieval-Bytes":     pricingfallback.DeepArchiveRetrievalPerGBBulk,
		"AmazonS3/Requests-Tier5":                             pricingfallback.GlacierRestoreRequestBulk,
		"AmazonS3/Requests-Tier6":                             pricingfallback.GlacierRestoreRequestExpedited,
		"AmazonGlacier/Standard-Retrieval-Bytes":              pricingfallback.GlacierRetrievalPerGBStandard,
		"AmazonGlacier/Expedited-Retrieval-Bytes":             pricingfallback.GlacierRetrievalPerGBExpedited,
		"AmazonGlacier/Bulk-Retrieval-Bytes":                  pricingfallback.GlacierRetrievalPerGBBulk,
		// #1442: the per-GB fee on reads of the classes read without a
		// restore.
		"AmazonS3/Retrieval-GIR": pricingfallback.GlacierIRRetrievalPerGB,
		"AmazonS3/Retrieval-SIA": pricingfallback.StandardIARetrievalPerGB,
		"AmazonS3/Retrieval-ZIA": pricingfallback.OneZoneIARetrievalPerGB,
	}
	seen := map[string]bool{}
	for _, p := range allRecordedProducts(t) {
		ut := p.Service() + "/" + p.Attributes["usagetype"]
		w, ok := want[ut]
		if !ok {
			continue
		}
		seen[ut] = true
		got, _ := p.FirstTierUSD()
		if strings.Contains(ut, "/Requests-") {
			got *= 1000 // the table's request prices are per 1,000
		}
		if math.Abs(got-w) > 1e-12 {
			t.Errorf("%s: recorded %v, the table has %v", ut, got, w)
		}
	}
	for ut := range want {
		if !seen[ut] {
			t.Errorf("no recorded %s product", ut)
		}
	}
}

// TestGlacierStandardRestoreIsNotTheVaultRate: GLACIER's standard restore
// request is the S3 pricing page's S3 Glacier Flexible Retrieval standard
// retrieval rate, $0.05 per 1,000: operation RestoreObject in AmazonS3's offer
// file, which the AmazonS3 API Request recording doesn't hold. AmazonGlacier's
// Requests-Tier1, "UPLOAD and RETRIEVAL Requests", is $0.03 per 1,000, the
// Glacier vault API's rate, and must not be taken for it; nor must a lifecycle
// transition into GLACIER (S3-GlacierTransition, also $0.03).
func TestGlacierStandardRestoreIsNotTheVaultRate(t *testing.T) {
	if got := pricingfallback.GlacierRestoreRequestStandard; got != 0.05 {
		t.Errorf("GLACIER standard restore requests = $%v per 1,000, want the S3 page's RestoreObject rate, $0.05", got)
	}
	var vault float64
	for _, p := range allRecordedProducts(t) {
		if p.Service() == ServiceGlacier && p.Attributes["usagetype"] == "Requests-Tier1" {
			vault, _ = p.FirstTierUSD()
		}
	}
	if math.Abs(vault*1000-0.03) > 1e-12 {
		t.Fatalf("AmazonGlacier Requests-Tier1 = $%v per 1,000, want the recorded $0.03", vault*1000)
	}
	if pricingfallback.RetrievalPricePerGB(config.StorageClassGlacier, "Bulk") != 0 {
		t.Error("GLACIER bulk retrieval is free")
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

// TestRecordedS3Transfer_ListsEgressAtZero: AmazonS3's own Data Transfer
// family carries fromLocation, not location, and lists internet egress
// (DataTransfer-Out-Bytes to External) at $0.00. That is why egress is priced
// from AWSDataTransfer (InternetEgressQuery).
func TestRecordedS3Transfer_ListsEgressAtZero(t *testing.T) {
	products, _ := recordedDocs(t, "pricelist-s3-transfer-us-east-1.recorded.json")
	var egress int
	for _, raw := range products {
		p, err := ParseProduct(raw)
		if err != nil {
			t.Fatal(err)
		}
		if p.Matches(InternetEgressQuery()) {
			t.Errorf("the egress query matches AmazonS3's %s", p.SKU())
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
