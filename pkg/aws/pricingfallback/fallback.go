// Package pricingfallback holds the single canonical table of S3 fallback
// prices used when the live AWS Price List API is unavailable or disabled.
//
// It exists to resolve #237: CargoShip previously had three independent fallback
// tables (in pkg/aws/cost, pkg/aws/costs, and pkg/aws/pricing) that computed the
// same prices from separate code and drifted — including two separate instances
// of the 10x PUT-price error (#233). All pricing stacks now resolve fallback
// prices through this leaf package, so each number is defined exactly once.
//
// This package depends only on pkg/aws/config (a leaf), so every pricing stack
// can import it without creating a cycle. Numbers are approximate AWS us-east-1
// list prices; the live Price List API overrides them when enabled.
package pricingfallback

import (
	"fmt"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// StoragePrice returns the storage price in USD per GB-month for a storage class.
func StoragePrice(storageClass config.StorageClass) float64 {
	switch storageClass {
	case config.StorageClassStandard:
		return 0.023
	case config.StorageClassStandardIA:
		return 0.0125
	case config.StorageClassOneZoneIA:
		return 0.01
	case config.StorageClassIntelligentTiering:
		// The frequent-access tier, where new objects land: the recorded Price
		// List (us-east-1, 2026-12-03) has it at $0.023, as Standard. #237 had
		// reconciled the stacks to $0.0225. The monitoring fee is
		// MonitoringCost's.
		return 0.023
	case config.StorageClassGlacier:
		// Glacier Flexible Retrieval: $0.0036 in the recorded Price List; it
		// was $0.004 (#1277).
		return 0.0036
	case config.StorageClassGlacierIR:
		// Glacier Instant Retrieval (#995). Unmodelled, it fell to the STANDARD
		// default below, about 5.75x too high.
		return 0.004
	case config.StorageClassDeepArchive:
		return 0.00099
	default:
		return 0.023
	}
}

// InternetEgressUSDPerGB is the price of S3 data transfer out to the internet,
// in USD per GB: the first 10 TB a month in us-east-1. Ingress is free. It is
// the one egress price every pricing stack uses (#237); the AmazonS3 Price List
// lists this egress at $0.00 (it is billed under AWSDataTransfer), so there is
// no live price for it yet (#1391).
const InternetEgressUSDPerGB = 0.09

// RequestPrice returns the request price in USD per 1,000 requests for a verb
// and storage class.
//
// PUT/COPY/POST/LIST prices vary by storage class — writing to archival classes
// costs far more per request than Standard. GET/SELECT prices vary by class too
// (GetRequestPrice); DELETE is free in every class. This models real S3
// pricing; pricing a PUT to Glacier at the Standard rate (the old pkg/aws/cost
// behavior) undercounted archival upload cost, and pkg/aws/pricing carried a
// 10x-too-low copy of this table entirely (#237).
func RequestPrice(requestType string, storageClass config.StorageClass) float64 {
	switch strings.ToUpper(requestType) {
	case "PUT", "POST", "COPY", "LIST":
		return PutRequestPrice(storageClass)
	case "GET", "SELECT":
		return GetRequestPrice(storageClass)
	case "DELETE":
		return 0.0 // DELETE requests are free
	default:
		return PutRequestPrice(storageClass)
	}
}

// GetRequestPrice returns the per-1,000 GET-tier request price (GET, SELECT and
// the other non-PUT-tier requests) for a storage class. The infrequent-access
// classes and Glacier Instant Retrieval charge more per read than STANDARD; one
// $0.0004 rate for every class priced their reads 2.5x and 25x too low (#1276).
// GLACIER and DEEP_ARCHIVE reads (after a restore) are at the STANDARD rate.
func GetRequestPrice(storageClass config.StorageClass) float64 {
	switch storageClass {
	case config.StorageClassStandardIA, config.StorageClassOneZoneIA:
		return 0.001
	case config.StorageClassGlacierIR:
		return 0.01
	default:
		// STANDARD, INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE.
		return 0.0004
	}
}

// MinBillableObjectBytes returns the size S3 bills each smaller object at in a
// storage class, or 0 when the class has no minimum (STANDARD,
// INTELLIGENT_TIERING). STANDARD_IA, ONEZONE_IA and GLACIER_IR bill at least
// 128 KB an object; ONEZONE_IA and GLACIER_IR were modelled with none (#1276).
// GLACIER and DEEP_ARCHIVE add 40 KB of index and metadata to each object,
// modelled here as a 40 KB minimum.
func MinBillableObjectBytes(storageClass config.StorageClass) int64 {
	switch storageClass {
	case config.StorageClassStandardIA, config.StorageClassOneZoneIA, config.StorageClassGlacierIR:
		return 128 * 1024
	case config.StorageClassGlacier, config.StorageClassDeepArchive:
		return 40 * 1024
	default:
		return 0
	}
}

// ChargedSizeGB returns the storage S3 bills for objects objects totalling
// totalSizeGB, averaging avgObjectKB, in a storage class: when the average is
// under the class's minimum billable size, every object is billed at the
// minimum.
func ChargedSizeGB(storageClass config.StorageClass, objects int, totalSizeGB, avgObjectKB float64) float64 {
	minKB := float64(MinBillableObjectBytes(storageClass)) / 1024
	if minKB == 0 || avgObjectKB >= minKB {
		return totalSizeGB
	}
	return float64(objects) * minKB / (1024 * 1024)
}

// IntelligentTieringMonitoringFee is the INTELLIGENT_TIERING monitoring and
// automation charge in USD per 1,000 objects per month.
const IntelligentTieringMonitoringFee = 0.0025

// IntelligentTieringMonitoredBytes is the smallest object INTELLIGENT_TIERING
// monitors and charges the monitoring fee for. Smaller objects stay in the
// frequent-access tier and pay no fee.
const IntelligentTieringMonitoredBytes = 128 * 1024

// MonitoringCost returns the monthly monitoring fee for objects objects
// averaging avgObjectKB in a storage class: the INTELLIGENT_TIERING fee when the
// average is at least IntelligentTieringMonitoredBytes, otherwise 0 (#1276).
func MonitoringCost(storageClass config.StorageClass, objects int, avgObjectKB float64) float64 {
	if storageClass != config.StorageClassIntelligentTiering || avgObjectKB < IntelligentTieringMonitoredBytes/1024 {
		return 0
	}
	return float64(objects) / 1000 * IntelligentTieringMonitoringFee
}

// PutRequestPrice returns the per-1,000 PUT-class request price for a storage
// class (the tier shared by PUT/COPY/POST/LIST).
func PutRequestPrice(storageClass config.StorageClass) float64 {
	switch storageClass {
	case config.StorageClassStandard:
		return 0.005 // $0.005 per 1,000 (the #233 fix)
	case config.StorageClassStandardIA:
		return 0.01
	case config.StorageClassOneZoneIA:
		return 0.01
	case config.StorageClassIntelligentTiering:
		return 0.005
	case config.StorageClassGlacier:
		return 0.03
	case config.StorageClassGlacierIR:
		return 0.02
	case config.StorageClassDeepArchive:
		return 0.05
	default:
		return 0.005
	}
}

// StoragePriceTable returns the full storage fallback table as a fresh map, for
// callers (e.g. the live-pricing service's cached PriceData) that populate a map
// keyed by storage class.
func StoragePriceTable() map[config.StorageClass]float64 {
	classes := allClasses()
	m := make(map[config.StorageClass]float64, len(classes))
	for _, c := range classes {
		m[c] = StoragePrice(c)
	}
	return m
}

// PutRequestPriceTable returns the full PUT-class request fallback table as a
// fresh map keyed by storage class.
func PutRequestPriceTable() map[config.StorageClass]float64 {
	classes := allClasses()
	m := make(map[config.StorageClass]float64, len(classes))
	for _, c := range classes {
		m[c] = PutRequestPrice(c)
	}
	return m
}

// Classes returns every storage class the table models, from STANDARD down to
// DEEP_ARCHIVE. A class outside this list is priced at the STANDARD default, so a
// caller pricing a user-named class should refuse it rather than estimate it
// (see ParseStorageClass).
func Classes() []config.StorageClass { return allClasses() }

// ParseStorageClass returns the modelled class a user's spelling names. It is
// case-insensitive and accepts "-" for "_" (deep-archive is DEEP_ARCHIVE). A
// class the table doesn't model is an error: pricing it would silently use the
// STANDARD default (#995).
func ParseStorageClass(name string) (config.StorageClass, error) {
	want := config.StorageClass(strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(name)), "-", "_"))
	for _, c := range allClasses() {
		if c == want {
			return c, nil
		}
	}
	names := make([]string, 0, len(allClasses()))
	for _, c := range allClasses() {
		names = append(names, string(c))
	}
	return "", fmt.Errorf("unknown storage class %q (one of: %s)", name, strings.Join(names, ", "))
}

func allClasses() []config.StorageClass {
	return []config.StorageClass{
		config.StorageClassStandard,
		config.StorageClassStandardIA,
		config.StorageClassOneZoneIA,
		config.StorageClassIntelligentTiering,
		config.StorageClassGlacierIR,
		config.StorageClassGlacier,
		config.StorageClassDeepArchive,
	}
}
