package pricing

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// Product is the part of a Price List product document (FormatVersion aws_v1)
// CargoShip reads. GetProducts returns each product as a JSON string in this
// shape; ParseProduct decodes one.
type Product struct {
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

// storageVolumeTypes is the one mapping between the storage classes CargoShip
// prices live and the `volumeType` of their S3 "Storage" products in the AWS
// Price List (#1277, #1391). Both live-pricing paths use it: this package's
// Service (estimate) and pkg/aws/cost's PricingManager (the budget gate and the
// cost commands). The `storageClass` attribute is no use for this: several
// classes share its broad values ("Infrequent Access", "Intelligent-Tiering",
// "Archive").
//
// Checked against the us-east-1 Storage family recorded on 2026-12-03
// (testdata/pricelist-s3-storage-us-east-1.recorded.json, 17 products):
//
//   - GLACIER is "Amazon Glacier" (usagetype TimedStorage-GlacierByteHrs).
//     "Amazon Glacier Staging" is the staging charge, not the class.
//   - DEEP_ARCHIVE has no row. The family's only "Glacier Deep Archive" product
//     is usagetype TimedStorage-GDA-Staging, the staging rate ($0.021 per
//     GB-month, 21x the class's $0.00099), and the recording holds no other
//     Deep Archive storage product: the class's storage price isn't in
//     AmazonS3's Storage family (it may be under a service code of its own,
//     not recorded). DEEP_ARCHIVE is priced from the fallback table.
//   - INTELLIGENT_TIERING is its frequent-access tier, where new objects land.
//   - Express One Zone, Reduced Redundancy, Files, Annotations, Tags and the
//     other Intelligent-Tiering tiers aren't classes CargoShip prices.
var storageVolumeTypes = []struct {
	class      config.StorageClass
	volumeType string
}{
	{config.StorageClassStandard, "Standard"},
	{config.StorageClassStandardIA, "Standard - Infrequent Access"},
	{config.StorageClassOneZoneIA, "One Zone - Infrequent Access"},
	{config.StorageClassIntelligentTiering, "Intelligent-Tiering Frequent Access"},
	{config.StorageClassGlacierIR, "Glacier Instant Retrieval"},
	{config.StorageClassGlacier, "Amazon Glacier"},
}

// StorageVolumeType returns the Price List volumeType of class's Storage
// product, and false for a class with no live storage price (DEEP_ARCHIVE, or
// one CargoShip doesn't model), which callers price from pkg/aws/pricingfallback.
func StorageVolumeType(class config.StorageClass) (string, bool) {
	for _, row := range storageVolumeTypes {
		if row.class == class {
			return row.volumeType, true
		}
	}
	return "", false
}

// StorageClassForProduct returns the storage class a Price List S3 Storage
// product, given by its attributes, prices, or "" for none. The class comes from
// volumeType through storageVolumeTypes. A staging product prices no class,
// whatever its volumeType: storage is never priced at a staging rate (#1391).
func StorageClassForProduct(attrs map[string]string) config.StorageClass {
	if isStagingProduct(attrs) {
		return ""
	}
	for _, row := range storageVolumeTypes {
		if row.volumeType == attrs["volumeType"] {
			return row.class
		}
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

// IsInternetEgress reports whether a Price List "Data Transfer" product is S3
// data transfer out to the internet: usagetype DataTransfer-Out-Bytes (with a
// region prefix outside us-east-1) to toLocation External.
//
// The recorded AmazonS3 Data Transfer family (us-east-1, 2026-12-03) lists it at
// $0.00 ("S3-DT-AWS Outbound"): S3's internet egress is billed under the
// AWSDataTransfer service code. A $0 egress price is therefore not taken as live.
func IsInternetEgress(attrs map[string]string) bool {
	ut := attrs["usagetype"]
	return (ut == "DataTransfer-Out-Bytes" || strings.HasSuffix(ut, "-DataTransfer-Out-Bytes")) &&
		attrs["toLocation"] == "External"
}
