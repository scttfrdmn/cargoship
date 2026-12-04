package pricing

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// Product is the part of a Price List product document (FormatVersion aws_v1)
// CargoShip reads. GetProducts returns each product as a JSON string in this
// shape; ParseProduct decodes one.
type Product struct {
	// ServiceCode is the document's top-level serviceCode.
	ServiceCode string `json:"serviceCode"`

	Product struct {
		ProductFamily string            `json:"productFamily"`
		SKU           string            `json:"sku"`
		Attributes    map[string]string `json:"attributes"`
	} `json:"product"`
	Terms struct {
		OnDemand map[string]struct {
			PriceDimensions map[string]struct {
				BeginRange   string `json:"beginRange"`
				Unit         string `json:"unit"`
				PricePerUnit struct {
					USD string `json:"USD"`
				} `json:"pricePerUnit"`
			} `json:"priceDimensions"`
		} `json:"OnDemand"`
	} `json:"terms"`

	// Attributes is Product.Attributes, never nil.
	Attributes map[string]string `json:"-"`
}

// ParseProduct decodes one GetProducts PriceList entry.
func ParseProduct(doc string) (Product, error) {
	var p Product
	if err := json.Unmarshal([]byte(doc), &p); err != nil {
		return Product{}, fmt.Errorf("parse price list product: %w", err)
	}
	p.Attributes = p.Product.Attributes
	if p.Attributes == nil {
		p.Attributes = map[string]string{}
	}
	return p, nil
}

// SKU returns the product's SKU.
func (p Product) SKU() string { return p.Product.SKU }

// FirstTierUSD returns the USD price of p's first pricing tier, the price
// dimension whose beginRange is 0 (an absent beginRange counts as 0), and
// whether it has one. A price of 0 is returned as such: the Price List lists
// some products at $0 (see IsInternetEgress). Terms and dimensions are visited
// in key order, so a product with more than one first tier gives the same
// answer every time (#1277).
func (p Product) FirstTierUSD() (float64, bool) {
	for _, termKey := range slices.Sorted(maps.Keys(p.Terms.OnDemand)) {
		dims := p.Terms.OnDemand[termKey].PriceDimensions
		for _, dimKey := range slices.Sorted(maps.Keys(dims)) {
			dim := dims[dimKey]
			if begin := strings.TrimSpace(dim.BeginRange); begin != "" {
				if b, err := strconv.ParseFloat(begin, 64); err != nil || b != 0 {
					continue
				}
			}
			price, err := strconv.ParseFloat(dim.PricePerUnit.USD, 64)
			if err == nil && price >= 0 {
				return price, true
			}
		}
	}
	return 0, false
}

// FirstTierPrice is FirstTierUSD for a product that must have a positive
// price: a first tier at $0 counts as none. STANDARD lists a dimension per tier
// (first 50 TB, next 450 TB, over 500 TB); sizes aren't known where prices are
// looked up, so the first tier stands for the class.
func (p Product) FirstTierPrice() (float64, bool) {
	price, ok := p.FirstTierUSD()
	return price, ok && price > 0
}

// The Price List service codes CargoShip reads (#1391).
const (
	// ServiceS3 is Amazon S3: storage and request prices of every class but
	// DEEP_ARCHIVE.
	ServiceS3 = "AmazonS3"
	// ServiceS3DeepArchive is Amazon S3 Glacier Deep Archive: DEEP_ARCHIVE's
	// storage and request prices. Its products have no productFamily.
	ServiceS3DeepArchive = "AmazonS3GlacierDeepArchive"
	// ServiceDataTransfer is AWS Data Transfer: S3's internet egress. AmazonS3's
	// own Data Transfer family lists that egress at $0.00.
	ServiceDataTransfer = "AWSDataTransfer"
	// ServiceGlacier is Amazon Glacier, the Glacier vault service. Its upload
	// rate is the S3 pricing page's GLACIER PUT rate, and the recorded AmazonS3
	// API Request family lists no GLACIER request product, so GLACIER's PUT is
	// read from it. Its other request tiers are the vault API's (vault
	// retrievals), not the S3 class's RestoreObject. GLACIER's storage price
	// stays AmazonS3's "Amazon Glacier" product, the same $0.0036.
	ServiceGlacier = "AmazonGlacier"
)

// Query is one Price List lookup, shared by both live-pricing paths: this
// package's Service (estimate) and pkg/aws/cost's PricingManager (the budget
// gate and the cost commands). It names the service code and the TERM_MATCH
// filters besides the region, and which of the returned products price it
// (Matches).
type Query struct {
	// ServiceCode is the Price List service code.
	ServiceCode string
	// Filters are TERM_MATCH filters, field to value, besides the region's.
	Filters map[string]string
	// FromRegion is true for a transfer: its region is where the data leaves
	// (fromRegionCode, fromLocation), not regionCode or location.
	FromRegion bool

	accept func(attrs map[string]string) bool
}

// RegionCodeField is the attribute that holds q's region code.
func (q Query) RegionCodeField() string {
	if q.FromRegion {
		return "fromRegionCode"
	}
	return "regionCode"
}

// Matches reports whether p is a product q prices: it is from q's service, it
// has each of q's filters (productFamily, which the API applies, aside), and it
// is the very product q means (a storage class's own storage product, never a
// staging charge; a request tier's own usagetype and operation).
func (p Product) Matches(q Query) bool {
	if sc := p.Service(); sc != "" && sc != q.ServiceCode {
		return false
	}
	for field, want := range q.Filters {
		if field != "productFamily" && p.Attributes[field] != want {
			return false
		}
	}
	return q.accept == nil || q.accept(p.Attributes)
}

// Service returns the product's service code ("" when it doesn't say).
func (p Product) Service() string {
	if p.ServiceCode != "" {
		return p.ServiceCode
	}
	return p.Attributes["servicecode"]
}

// storageProducts is the one mapping between the storage classes CargoShip
// prices live and the Price List storage product of each (#1277, #1391): its
// service code and `volumeType`. The `storageClass` attribute is no use for
// this: several classes share its broad values ("Infrequent Access",
// "Intelligent-Tiering", "Archive").
//
// Checked against the us-east-1 price lists recorded on 2026-12-03
// (testdata/*.recorded.json):
//
//   - GLACIER is "Amazon Glacier" (usagetype TimedStorage-GlacierByteHrs).
//     "Amazon Glacier Staging" is the staging charge, not the class.
//   - DEEP_ARCHIVE is "Glacier Deep Archive" under its own service code,
//     AmazonS3GlacierDeepArchive (usagetype TimedStorage-GDA-ByteHrs,
//     $0.00099). AmazonS3's Storage family has one "Glacier Deep Archive"
//     product, TimedStorage-GDA-Staging ($0.021, the staging rate), which prices
//     nothing: live pricing charged DEEP_ARCHIVE that rate before #1391.
//   - INTELLIGENT_TIERING is its frequent-access tier, where new objects land.
//   - Express One Zone, Reduced Redundancy, Files, Annotations, Tags and the
//     other Intelligent-Tiering tiers aren't classes CargoShip prices.
var storageProducts = []struct {
	class      config.StorageClass
	service    string
	volumeType string
}{
	{config.StorageClassStandard, ServiceS3, "Standard"},
	{config.StorageClassStandardIA, ServiceS3, "Standard - Infrequent Access"},
	{config.StorageClassOneZoneIA, ServiceS3, "One Zone - Infrequent Access"},
	{config.StorageClassIntelligentTiering, ServiceS3, "Intelligent-Tiering Frequent Access"},
	{config.StorageClassGlacierIR, ServiceS3, "Glacier Instant Retrieval"},
	{config.StorageClassGlacier, ServiceS3, "Amazon Glacier"},
	{config.StorageClassDeepArchive, ServiceS3DeepArchive, "Glacier Deep Archive"},
}

// StorageQuery returns the query for class's storage price (USD per
// GB-month), and false for a class with no live storage price, which callers
// price from pkg/aws/pricingfallback.
func StorageQuery(class config.StorageClass) (Query, bool) {
	for _, row := range storageProducts {
		if row.class != class {
			continue
		}
		q := Query{
			ServiceCode: row.service,
			Filters:     map[string]string{"volumeType": row.volumeType},
			accept: func(attrs map[string]string) bool {
				return StorageClassForProduct(attrs) == class
			},
		}
		if row.service == ServiceS3 {
			q.Filters["productFamily"] = "Storage"
		}
		return q, true
	}
	return Query{}, false
}

// StorageClassForProduct returns the storage class a Price List storage
// product, given by its attributes, prices, or "" for none. The class comes from
// volumeType through storageProducts, and the product's servicecode, when it
// has one, must be the class's. A staging product prices no class, whatever its
// volumeType: storage is never priced at a staging rate (#1391).
func StorageClassForProduct(attrs map[string]string) config.StorageClass {
	if isStagingProduct(attrs) {
		return ""
	}
	for _, row := range storageProducts {
		if row.volumeType != attrs["volumeType"] {
			continue
		}
		if sc := attrs["servicecode"]; sc != "" && sc != row.service {
			continue
		}
		return row.class
	}
	return ""
}

// isStagingProduct reports whether a product is a staging charge: its
// usagetype or volumeType names staging. The `overhead` attribute is not
// consulted: the real "Amazon Glacier" storage product carries
// overhead "Staging Storage 1".
func isStagingProduct(attrs map[string]string) bool {
	return strings.Contains(strings.ToLower(attrs["usagetype"]), "staging") ||
		strings.Contains(strings.ToLower(attrs["volumeType"]), "staging")
}

// requestProducts maps each storage class and request tier to its Price List
// "API Request" product (#252, #1208, #1253, #1391). Tier1 is PUT, COPY, POST
// and LIST; Tier2 is GET, SELECT and the rest. The usagetype tells a class's
// own requests from others sharing its group: AmazonS3's S3-API-Tier1 also
// holds Requests-Annotation-Tier1. Checked against the recorded API Request
// family (33 products), AmazonS3GlacierDeepArchive (22) and AmazonGlacier (16):
//
//   - INTELLIGENT_TIERING has no request group of its own; AWS prices its
//     requests at STANDARD's.
//   - GLACIER's PUT is AmazonGlacier's Glacier-Tier1, "UPLOAD and RETRIEVAL
//     Requests" ($0.03 per 1,000): the vault upload rate, which is the S3
//     pricing page's GLACIER PUT rate, where the AmazonS3 recording lists
//     none. Should the two ever differ, this follows the vault's. The same
//     group's retrieval part is the vault API's, not the S3 class's
//     RestoreObject ($0.05 per 1,000, from the table). Its usagetype,
//     Requests-Tier1, is STANDARD's too, so the service code tells them
//     apart.
//   - DEEP_ARCHIVE's PUT is S3-API-GDA-Tier1 under AmazonS3GlacierDeepArchive,
//     operation PutObject ($0.05 per 1,000). The group also prices multipart
//     parts and initiation at $0.005 per 1,000, so the operation picks the PUT.
//   - Neither GLACIER nor DEEP_ARCHIVE has a GET tier of its own (AmazonGlacier's
//     Requests-Tier2 is bulk retrieval): their GETs are AmazonS3's
//     Requests-Tier2 rate, which the fallback table holds.
var requestProducts = []struct {
	class     config.StorageClass
	tier      string
	service   string
	group     string
	usagetype string
	operation string
}{
	{config.StorageClassStandard, "Tier1", ServiceS3, "S3-API-Tier1", "Requests-Tier1", ""},
	{config.StorageClassIntelligentTiering, "Tier1", ServiceS3, "S3-API-Tier1", "Requests-Tier1", ""},
	{config.StorageClassStandardIA, "Tier1", ServiceS3, "S3-API-SIA-Tier1", "Requests-SIA-Tier1", ""},
	{config.StorageClassOneZoneIA, "Tier1", ServiceS3, "S3-API-ZIA-Tier1", "Requests-ZIA-Tier1", ""},
	{config.StorageClassGlacierIR, "Tier1", ServiceS3, "S3-API-GIR-Tier1", "Requests-GIR-Tier1", ""},
	{config.StorageClassGlacier, "Tier1", ServiceGlacier, "Glacier-Tier1", "Requests-Tier1", ""},
	{config.StorageClassDeepArchive, "Tier1", ServiceS3DeepArchive, "S3-API-GDA-Tier1", "Requests-GDA-Tier1", "PutObject"},
	// DEEP_ARCHIVE's UploadPart, at a tenth of its PutObject in the recording
	// (InitiateMultipartUpload is the same price): pricingfallback.VerbPart,
	// #1528. Every other class bills its parts as PUTs, its Tier1 row.
	{config.StorageClassDeepArchive, "Part", ServiceS3DeepArchive, "S3-API-GDA-Tier1", "Requests-GDA-Tier1", "UploadPart"},
	{config.StorageClassStandard, "Tier2", ServiceS3, "S3-API-Tier2", "Requests-Tier2", ""},
	{config.StorageClassIntelligentTiering, "Tier2", ServiceS3, "S3-API-Tier2", "Requests-Tier2", ""},
	{config.StorageClassStandardIA, "Tier2", ServiceS3, "S3-API-SIA-Tier2", "Requests-SIA-Tier2", ""},
	{config.StorageClassOneZoneIA, "Tier2", ServiceS3, "S3-API-ZIA-Tier2", "Requests-ZIA-Tier2", ""},
	{config.StorageClassGlacierIR, "Tier2", ServiceS3, "S3-API-GIR-Tier2", "Requests-GIR-Tier2", ""},
}

// requestTier returns the request tier a verb is billed in: Tier1 for PUT,
// COPY, POST and LIST, Tier2 for GET and SELECT, Part for a multipart
// upload's Create and UploadPart (pricingfallback.VerbPart), "" for one with
// no tier (DELETE is free).
func requestTier(verb string) string {
	switch strings.ToUpper(verb) {
	case "PUT", "POST", "COPY", "LIST":
		return "Tier1"
	case "GET", "SELECT":
		return "Tier2"
	case pricingfallback.VerbPart:
		return "Part"
	default:
		return ""
	}
}

// RequestQuery returns the query for the per-request price (USD per request)
// of verb on class, and false when there is no live price for it. A class
// that bills its multipart parts as PUTs (pricingfallback.SeparatePartPrice is
// false) has its PUT query for pricingfallback.VerbPart.
func RequestQuery(verb string, class config.StorageClass) (Query, bool) {
	tier := requestTier(verb)
	if tier == "Part" && !pricingfallback.SeparatePartPrice(class) {
		tier = "Tier1"
	}
	for _, row := range requestProducts {
		if row.class != class || row.tier != tier || tier == "" {
			continue
		}
		q := Query{
			ServiceCode: row.service,
			Filters:     map[string]string{"group": row.group},
			accept: func(attrs map[string]string) bool {
				// A product without a usagetype (a hand-made one) is taken at
				// its group.
				if ut := attrs["usagetype"]; ut != "" && !usageTypeIs(ut, row.usagetype) {
					return false
				}
				return row.operation == "" || attrs["operation"] == row.operation
			},
		}
		if row.service != ServiceS3DeepArchive { // its products have no productFamily
			q.Filters["productFamily"] = "API Request"
		}
		return q, true
	}
	return Query{}, false
}

// usageTypeIs reports whether usagetype ut is want, with or without the region
// prefix the Price List adds outside us-east-1 ("USW2-Requests-Tier1").
func usageTypeIs(ut, want string) bool {
	return ut == want || strings.HasSuffix(ut, "-"+want)
}

// InternetEgressQuery returns the query for S3's data transfer out to the
// internet (USD per GB): AWSDataTransfer's DataTransfer-Out-Bytes to External,
// transferType AWS Outbound, from the region (#1391).
//
// It is tiered by the account's monthly egress: in us-east-1, recorded
// 2026-12-03, $0.09 for the first 10 TB (beyond the 100 GB free tier, which isn't
// modelled), $0.085 to 50 TB, $0.07 to 150 TB, $0.05 above. The price used is
// the first tier's. That errs high for a month with more than 10 TB out (100 TB
// costs $7,987 by the tiers, $9,216 at $0.09), and stays right for egress that
// shares the month with other egress, which a per-restore tiering would
// understate.
func InternetEgressQuery() Query {
	return Query{
		ServiceCode: ServiceDataTransfer,
		Filters:     map[string]string{"transferType": "AWS Outbound"},
		FromRegion:  true,
		accept:      IsInternetEgress,
	}
}

// IsInternetEgress reports whether a Price List "Data Transfer" product is
// data transfer out to the internet: usagetype DataTransfer-Out-Bytes (with a
// region prefix outside us-east-1) to toLocation External.
//
// AmazonS3's own Data Transfer family lists that product at $0.00 ("S3-DT-AWS
// Outbound"); the billed price is AWSDataTransfer's (InternetEgressQuery).
func IsInternetEgress(attrs map[string]string) bool {
	return usageTypeIs(attrs["usagetype"], "DataTransfer-Out-Bytes") && attrs["toLocation"] == "External"
}
