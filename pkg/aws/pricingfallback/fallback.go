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
	"math"
	"slices"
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
		if price, ok := unmodelledStoragePrice(storageClass); ok {
			return price
		}
		return 0.023
	}
}

// unmodelledStoragePrice is the storage price of a class CargoShip doesn't
// model (Classes), and so never stores data in, but an old record can name:
// the recorded Price List's (us-east-1, 2026-12-03) first tier. The accrual
// ledger adopts such a record at it (#1472); STANDARD's $0.023, the default,
// is below both.
func unmodelledStoragePrice(storageClass config.StorageClass) (float64, bool) {
	switch storageClass {
	case "REDUCED_REDUNDANCY":
		return 0.024, true // TimedStorage-RRS-ByteHrs, to 1 TB
	case "EXPRESS_ONEZONE":
		return 0.11, true // TimedStorage-XZ-ByteHrs
	}
	return 0, false
}

// unmodelledClasses are the classes unmodelledStoragePrice prices.
func unmodelledClasses() []config.StorageClass {
	return []config.StorageClass{"REDUCED_REDUNDANCY", "EXPRESS_ONEZONE"}
}

// InternetEgressUSDPerGB is the price of S3 data transfer out to the internet,
// in USD per GB: the first 10 TB a month in us-east-1, as AWSDataTransfer's
// Price List gives it (recorded 2026-12-03; it is $0.085 to 50 TB, $0.07 to
// 150 TB and $0.05 above). Ingress is free. It is the one egress price every
// pricing stack falls back to (#237); live pricing reads it from
// AWSDataTransfer (#1391).
const InternetEgressUSDPerGB = 0.09

// Restore prices for the archive classes: per 1,000 restore requests, and per
// GB retrieved, by retrieval tier. They are the one copy every pricing stack
// uses (#237). Checked against the Price Lists recorded 2026-12-03: AmazonS3's
// API Request family (GLACIER's expedited and bulk restore requests),
// AmazonGlacier (the Glacier vault service, for GLACIER's per-GB retrieval
// rates, which the S3 pricing page gives the S3 GLACIER class too) and
// AmazonS3GlacierDeepArchive (every DEEP_ARCHIVE price). AmazonGlacier's
// request tiers are the vault API's, not the S3 class's RestoreObject rates.
const (
	// GlacierRestoreRequestExpedited is recorded: $0.01 a request (AmazonS3
	// Requests-Tier6, "Expedited Glacier Restore Requests").
	GlacierRestoreRequestExpedited = 10.0
	// GlacierRestoreRequestStandard is the S3 pricing page's standard
	// retrieval request rate for S3 Glacier Flexible Retrieval, $0.05 per 1,000:
	// operation RestoreObject in AmazonS3's offer file, which the API Request
	// recording doesn't hold. AmazonGlacier's Requests-Tier1, "UPLOAD and
	// RETRIEVAL Requests" ($0.03 per 1,000), is the vault API's rate and not this
	// one; nor is a lifecycle transition into GLACIER (S3-GlacierTransition,
	// $0.03 per 1,000), a different request.
	GlacierRestoreRequestStandard = 0.05
	// GlacierRestoreRequestBulk is recorded: $0.00 (AmazonS3 Requests-Tier5;
	// bulk restores of GLACIER are free). It was $0.025 per 1,000 (#1391).
	GlacierRestoreRequestBulk = 0.0

	// GlacierRetrievalPerGBExpedited and GlacierRetrievalPerGBStandard are
	// recorded (AmazonGlacier Expedited- and Standard-Retrieval-Bytes; the S3
	// pricing page gives the GLACIER class the same).
	GlacierRetrievalPerGBExpedited = 0.03
	GlacierRetrievalPerGBStandard  = 0.01
	// GlacierRetrievalPerGBBulk is recorded: $0.00 (AmazonGlacier
	// Bulk-Retrieval-Bytes; AWS made bulk retrievals free). It was $0.0025
	// (#1391).
	GlacierRetrievalPerGBBulk = 0.0

	// DeepArchiveRestoreRequestStandard is recorded: $0.0001 a request
	// (Requests-GDA-Tier3). It was $0.025 per 1,000, 4x too low (#1391).
	DeepArchiveRestoreRequestStandard = 0.10
	// DeepArchiveRestoreRequestBulk is recorded: $0.000025 a request
	// (Requests-GDA-Tier5). It was $0.0025 per 1,000, 10x too low (#1391).
	DeepArchiveRestoreRequestBulk = 0.025

	// DeepArchiveRetrievalPerGBStandard is recorded (Standard-Retrieval-Bytes).
	DeepArchiveRetrievalPerGBStandard = 0.02
	// DeepArchiveRetrievalPerGBBulk is recorded (Bulk-Retrieval-Bytes).
	DeepArchiveRetrievalPerGBBulk = 0.0025
)

// Retrieval prices for the classes read without a restore, per GB read (#1442):
// a flat fee on every byte retrieved, whatever the tier. Recorded 2026-12-03 in
// AmazonS3's API Request family: Retrieval-GIR, Retrieval-SIA and
// Retrieval-ZIA. They were unmodelled, so restoring from these classes was
// estimated at $0.
const (
	GlacierIRRetrievalPerGB  = 0.03
	StandardIARetrievalPerGB = 0.01
	OneZoneIARetrievalPerGB  = 0.01
)

// IntelligentTieringNoRetrievalFeeOn is the day the AWS Price List was checked
// for a fee to retrieve or restore an INTELLIGENT_TIERING object and listed
// none (#1535). The us-east-1 recordings of that day, in pkg/aws/pricing/testdata,
// are AmazonS3's every Intelligent-Tiering product
// (pricelist-s3-intelligent-tiering-us-east-1, the five storage tiers and
// nothing else) and its Fee family (pricelist-s3-fee-us-east-1, no
// Intelligent-Tiering fee in it). S3 bills no retrieval for INTELLIGENT_TIERING,
// a restore from its Archive Access and Deep Archive Access tiers included.
const IntelligentTieringNoRetrievalFeeOn = "2026-12-04"

// NoRetrievalFee reports whether retrieving an object of storageClass is free
// at every tier, restore requests included, and the day the AWS Price List was
// checked and listed no fee: INTELLIGENT_TIERING, whose archive tiers are
// restored for nothing (#1535). It is false for every other class, including
// the ones without a retrieval fee that were never checked for one.
func NoRetrievalFee(storageClass config.StorageClass) (verifiedOn string, ok bool) {
	if storageClass == config.StorageClassIntelligentTiering {
		return IntelligentTieringNoRetrievalFeeOn, true
	}
	return "", false
}

// RetrievalPricePerGB returns the per-GB retrieval price of reading an object
// of a storage class: for an archive class, restoring it at a tier
// ("Expedited", "Standard" or "Bulk"); for GLACIER_IR, STANDARD_IA and
// ONEZONE_IA, reading it, at any tier (#1442). It is 0 for a class with no
// retrieval fee: INTELLIGENT_TIERING, even from an archive tier, is checked to
// have none (NoRetrievalFee). DEEP_ARCHIVE has no Expedited tier; it is priced
// as Standard, as is an unknown tier.
func RetrievalPricePerGB(storageClass config.StorageClass, tier string) float64 {
	switch storageClass {
	case config.StorageClassGlacier:
		switch tier {
		case "Expedited":
			return GlacierRetrievalPerGBExpedited
		case "Bulk":
			return GlacierRetrievalPerGBBulk
		default:
			return GlacierRetrievalPerGBStandard
		}
	case config.StorageClassDeepArchive:
		if tier == "Bulk" {
			return DeepArchiveRetrievalPerGBBulk
		}
		return DeepArchiveRetrievalPerGBStandard
	case config.StorageClassGlacierIR:
		return GlacierIRRetrievalPerGB
	case config.StorageClassStandardIA:
		return StandardIARetrievalPerGB
	case config.StorageClassOneZoneIA:
		return OneZoneIARetrievalPerGB
	case config.StorageClassIntelligentTiering:
		return 0 // no fee, verified IntelligentTieringNoRetrievalFeeOn (#1535)
	default:
		return 0
	}
}

// RestoreRequestPrice returns the price per 1,000 restore requests
// (RestoreObject) for an archive class at a tier, or 0 for a class read
// without a restore, and for INTELLIGENT_TIERING, whose archive tiers' restore
// requests S3 doesn't bill (NoRetrievalFee). DEEP_ARCHIVE has no Expedited
// tier; it is priced as Standard, as is an unknown tier.
func RestoreRequestPrice(storageClass config.StorageClass, tier string) float64 {
	switch storageClass {
	case config.StorageClassGlacier:
		switch tier {
		case "Expedited":
			return GlacierRestoreRequestExpedited
		case "Bulk":
			return GlacierRestoreRequestBulk
		default:
			return GlacierRestoreRequestStandard
		}
	case config.StorageClassDeepArchive:
		if tier == "Bulk" {
			return DeepArchiveRestoreRequestBulk
		}
		return DeepArchiveRestoreRequestStandard
	case config.StorageClassIntelligentTiering:
		return 0 // no fee, verified IntelligentTieringNoRetrievalFeeOn (#1535)
	default:
		return 0
	}
}

// NeedsRestore reports whether an object of storageClass must be restored
// before it can be read: GLACIER and DEEP_ARCHIVE.
func NeedsRestore(storageClass config.StorageClass) bool {
	return storageClass == config.StorageClassGlacier || storageClass == config.StorageClassDeepArchive
}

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
	case VerbPart:
		return PartRequestPrice(storageClass)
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
// GLACIER and DEEP_ARCHIVE reads (after a restore) are at the STANDARD rate:
// neither AmazonGlacier nor AmazonS3GlacierDeepArchive lists a GET tier
// (AmazonGlacier's Requests-Tier2 is bulk retrieval), so a GET is AmazonS3's
// Requests-Tier2, "GET and all other requests" (recorded 2026-12-03).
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

// The minimum storage durations, in days (#169, #1472). S3 bills an object
// deleted, or moved to another class, before its class's minimum for the days
// that are left, at the class's storage price. This is the one table (#237):
// pkg/aws/costs and the accrual ledger in pkg/aws/cost both read it here.
const (
	MinStorageDaysStandardIA  = 30
	MinStorageDaysOneZoneIA   = 30
	MinStorageDaysGlacierIR   = 90
	MinStorageDaysGlacier     = 90
	MinStorageDaysDeepArchive = 180
)

// MinStorageDays returns storageClass's minimum storage duration in days, or
// 0 when it has none: STANDARD and INTELLIGENT_TIERING.
func MinStorageDays(storageClass config.StorageClass) int {
	switch storageClass {
	case config.StorageClassStandardIA:
		return MinStorageDaysStandardIA
	case config.StorageClassOneZoneIA:
		return MinStorageDaysOneZoneIA
	case config.StorageClassGlacierIR:
		return MinStorageDaysGlacierIR
	case config.StorageClassGlacier:
		return MinStorageDaysGlacier
	case config.StorageClassDeepArchive:
		return MinStorageDaysDeepArchive
	default:
		return 0
	}
}

// MinBillableObjectBytes returns the size S3 bills each smaller object at in a
// storage class, or 0 when the class has no minimum (STANDARD,
// INTELLIGENT_TIERING). STANDARD_IA, ONEZONE_IA and GLACIER_IR bill at least
// 128 KB an object; ONEZONE_IA and GLACIER_IR were modelled with none (#1276).
// GLACIER and DEEP_ARCHIVE add 40 KB of index and metadata to each object,
// which ChargedSizeGB models as a 40 KB minimum; BilledStorageGB adds it to
// every object, as S3 bills it (#1445).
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
// minimum. S3 bills the minimum on each object, so a mix of small and large
// objects is billed low (#2198): BilledObjects bills each one, given which
// are small.
//
// For GLACIER and DEEP_ARCHIVE it models S3's 40 KB per-object overhead as a
// minimum at the class's price, which undercounts it: S3 adds the 40 KB to
// every object, 8 KB of it at STANDARD's price. BilledStorageGB models it as S3
// bills it, and the estimates price with it (#1445). The budget gate's
// estimate (pkg/aws/cost) still uses this.
func ChargedSizeGB(storageClass config.StorageClass, objects int, totalSizeGB, avgObjectKB float64) float64 {
	minKB := float64(MinBillableObjectBytes(storageClass)) / 1024
	if minKB == 0 || avgObjectKB >= minKB {
		return totalSizeGB
	}
	return float64(objects) * minKB / (1024 * 1024)
}

// S3 adds 40 KB of index and metadata to every GLACIER and DEEP_ARCHIVE
// object, whatever its size: 8 KB billed at STANDARD's storage price and 32 KB
// at the class's (#1445).
const (
	// ArchiveOverheadStandardBytes is the part billed at STANDARD's price.
	ArchiveOverheadStandardBytes = 8 * 1024
	// ArchiveOverheadClassBytes is the part billed at the class's price.
	ArchiveOverheadClassBytes = 32 * 1024
)

// BilledStorage is the storage S3 bills for a month of objects, in GB:
// ClassGB at the objects' class's price, and StandardGB at STANDARD's.
type BilledStorage struct {
	ClassGB    float64
	StandardGB float64
}

// BilledStorageGB returns the storage S3 bills for objects objects totalling
// totalSizeGB, averaging avgObjectKB, in a storage class (#1445):
//   - GLACIER and DEEP_ARCHIVE: the size plus 32 KB an object at the class's
//     price, and 8 KB an object at STANDARD's.
//   - STANDARD_IA, ONEZONE_IA and GLACIER_IR: when the average is under 128
//     KB, every object at 128 KB (ChargedSizeGB).
//   - STANDARD and INTELLIGENT_TIERING: the size.
func BilledStorageGB(storageClass config.StorageClass, objects int, totalSizeGB, avgObjectKB float64) BilledStorage {
	if storageClass != config.StorageClassGlacier && storageClass != config.StorageClassDeepArchive {
		return BilledStorage{ClassGB: ChargedSizeGB(storageClass, objects, totalSizeGB, avgObjectKB)}
	}
	const bytesPerGB = 1 << 30
	n := float64(max(objects, 0))
	return BilledStorage{
		ClassGB:    totalSizeGB + n*ArchiveOverheadClassBytes/bytesPerGB,
		StandardGB: n * ArchiveOverheadStandardBytes / bytesPerGB,
	}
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
// S3 charges it on each object of 128 KB or more, so on a mix of sizes it
// errs either way (#2198). The budget's estimates charge MonitoredAtMost, or
// BilledObjects' count, instead.
func MonitoringCost(storageClass config.StorageClass, objects int, avgObjectKB float64) float64 {
	if storageClass != config.StorageClassIntelligentTiering || avgObjectKB < IntelligentTieringMonitoredBytes/1024 {
		return 0
	}
	return float64(objects) / 1000 * IntelligentTieringMonitoringFee
}

// SmallObjectBytes is the size below which S3 bills an object apart from its
// size (#2198). STANDARD_IA, ONEZONE_IA and GLACIER_IR bill it at this size
// (MinBillableObjectBytes). INTELLIGENT_TIERING doesn't monitor it
// (IntelligentTieringMonitoredBytes), so it pays no monitoring fee.
const SmallObjectBytes = 128 * 1024

// SmallObjects is a set's objects smaller than SmallObjectBytes: how many,
// and their bytes (#2198). The average size can't say what the 128 KB
// minimum and the monitoring fee bill a set of mixed sizes, since S3 applies
// both to each object. ChargedSizeGB, which applies the minimum to the
// average, bills sum(max(size, 128 KB)) low whenever small and large objects
// mix, and MonitoringCost errs either way. BilledObjects bills each object.
type SmallObjects struct {
	Objects int64 `json:"objects"`
	Bytes   int64 `json:"bytes"`
}

// SmallObjectsOf is the small objects of objects of sizes.
func SmallObjectsOf(sizes ...int64) SmallObjects {
	var s SmallObjects
	for _, size := range sizes {
		s.Add(size)
	}
	return s
}

// Add counts an object of size in s when it is small.
func (s *SmallObjects) Add(size int64) {
	if size >= 0 && size < SmallObjectBytes {
		s.Objects++
		s.Bytes += size
	}
}

// Shortfall is what the 128 KB minimum adds to the size S3 bills s's objects
// at: sum(128 KB − size).
func (s SmallObjects) Shortfall() int64 {
	return max(s.Objects*SmallObjectBytes-s.Bytes, 0)
}

// Validate reports why s can't be the small objects of a set of objects
// objects totalling bytes.
func (s SmallObjects) Validate(objects, bytes int64) error {
	switch {
	case s.Objects < 0 || s.Bytes < 0:
		return fmt.Errorf("negative small objects (%d objects, %d bytes)", s.Objects, s.Bytes)
	case s.Objects > objects:
		return fmt.Errorf("%d small objects of %d", s.Objects, objects)
	case s.Bytes > bytes:
		return fmt.Errorf("%d bytes of small objects of %d bytes", s.Bytes, bytes)
	case s.Bytes > s.Objects*(SmallObjectBytes-1):
		return fmt.Errorf("%d small objects of %d bytes: each is under %d bytes", s.Objects, s.Bytes, SmallObjectBytes)
	}
	return nil
}

// Bound is, for objects objects totalling bytes that are part of a set of
// setObjects objects totalling setBytes whose small objects s is, the most
// the 128 KB minimum adds to their billed size (shortfall), and the most of
// them INTELLIGENT_TIERING monitors (#2198). Both are exact for the whole
// set. For part of it, such as what is left of it after a deletion, or what
// was deleted, both err high, whichever objects it is: it holds no more of
// the set's small objects than the rest of the set can be without, the
// rest's objects too few bytes to be 128 KB each being small. A set that
// grew counts each object added as small, and as monitored, which errs high
// too.
func (s SmallObjects) Bound(setObjects, setBytes, objects, bytes int64) (shortfall, monitored int64) {
	objects, bytes = max(objects, 0), max(bytes, 0)
	small, added := s.mostAmong(setObjects, setBytes, objects, bytes)
	extra := s.Shortfall() + added*SmallObjectBytes
	shortfall = min(extra, min(objects, small)*SmallObjectBytes)
	monitored = min(objects, max(setObjects-s.Objects, 0)+added, bytes/IntelligentTieringMonitoredBytes)
	return shortfall, monitored
}

// mostAmong is, for objects objects totalling bytes (neither negative) that
// are part of a set of setObjects objects totalling setBytes whose small
// objects s is, the most of s's small objects that can be among them, with
// each object they hold beyond the set's (added) counted as small too
// (Bound): all of s's but those the rest of the set can't be without, its
// objects too few bytes to be 128 KB each.
func (s SmallObjects) mostAmong(setObjects, setBytes, objects, bytes int64) (small, added int64) {
	small, added = s.Objects, max(objects-setObjects, 0)
	if added == 0 && bytes <= setBytes {
		rest, restBytes := setObjects-objects, setBytes-bytes
		small -= min(max(rest-restBytes/SmallObjectBytes, 0), small)
	}
	return small + added, added
}

// Part is small objects of their own for objects objects totalling bytes
// that are part of a set of setObjects objects totalling setBytes whose
// small objects s is (#2608), for an entry that stands for that part alone,
// such as a re-attribute's continuation of what is left of an entry. Billed
// as their own set (BilledObjects), they bill the part in storageClass as
// Bound bills it as part of the set, and any part of it no lower than S3
// can. Which objects are among them isn't known, so they are a bound, not
// a count:
//   - in a class that bills each object at 128 KB (MinBillableObjectBytes),
//     as many of s's small objects as can be among them (Bound), holding as
//     few bytes as leaves the most the minimum can add to them;
//   - in INTELLIGENT_TIERING, which bills no minimum, as few as can be, of
//     no bytes, so that as many objects are monitored as can be;
//   - in any other class, which bills no object by its size, the first.
//
// For the whole set they are s. A valid s gives a part valid small objects
// (Validate), and the part's own, when they are known, are better.
func (s SmallObjects) Part(storageClass config.StorageClass, setObjects, setBytes, objects, bytes int64) SmallObjects {
	objects, bytes = max(objects, 0), max(bytes, 0)
	if objects == setObjects && bytes == setBytes {
		return s
	}
	shortfall, monitored := s.Bound(setObjects, setBytes, objects, bytes)
	if storageClass == config.StorageClassIntelligentTiering {
		return SmallObjects{Objects: objects - monitored}
	}
	small, _ := s.mostAmong(setObjects, setBytes, objects, bytes)
	n := min(objects, small)
	return SmallObjects{Objects: n, Bytes: min(n*SmallObjectBytes-shortfall, bytes)}
}

// MonitoredAtMost is the most of objects objects totalling bytes, their
// sizes not known, that INTELLIGENT_TIERING monitors: each is at least 128
// KB, so no more than bytes ÷ 128 KB of them (#2198). It errs high.
// MonitoringCost, which charges all of them or none by their average size,
// errs either way.
func MonitoredAtMost(objects, bytes int64) int64 {
	return min(max(objects, 0), max(bytes, 0)/IntelligentTieringMonitoredBytes)
}

// S3MaxObjectBytes is the largest object S3 stores: 5 TiB.
const S3MaxObjectBytes int64 = 5 << 40

// MonitoredAtLeast is the fewest of objects objects totalling bytes, their
// sizes not known, that INTELLIGENT_TIERING monitors (#2469): none while each
// can be under 128 KB, else as few as hold, at S3MaxObjectBytes each, what
// the rest can't. It errs low; MonitoredAtMost errs high.
func MonitoredAtLeast(objects, bytes int64) int64 {
	objects, bytes = max(objects, 0), max(bytes, 0)
	const small = IntelligentTieringMonitoredBytes - 1 // the most an unmonitored object holds
	if objects == 0 || bytes/objects < small || bytes-objects*small <= 0 {
		return 0
	}
	excess, per := bytes-objects*small, S3MaxObjectBytes-small
	return min(objects, (excess+per-1)/per)
}

// ShortfallAtMost is the most the 128 KB minimum of STANDARD_IA, ONEZONE_IA
// and GLACIER_IR adds to the size S3 bills objects objects totalling bytes
// at, their sizes not known (#2469): all of them empty but one, which holds
// the bytes, or, with under 128 KB in all, each of them small. It errs high;
// the minimum applied to the average size (ChargedSizeGB) errs low.
func ShortfallAtMost(objects, bytes int64) int64 {
	objects, bytes = max(objects, 0), max(bytes, 0)
	if objects == 0 {
		return 0
	}
	if objects > math.MaxInt64/SmallObjectBytes {
		return math.MaxInt64
	}
	return objects*SmallObjectBytes - min(bytes, SmallObjectBytes)
}

// BilledObjectsAtLeast and BilledObjectsAtMost are BilledObjects for objects
// objects totalling bytes in a storage class whose sizes aren't known
// (#2469): the least S3 can bill them, and how few of them
// INTELLIGENT_TIERING can monitor, and the most. A comparison that claims
// savings prices the objects it compares against at the least, and
// CargoShip's at the most, so that it never claims more than S3 would save.
// GLACIER's and DEEP_ARCHIVE's overhead is on every object, so both are
// exact for it.
func BilledObjectsAtLeast(storageClass config.StorageClass, objects, bytes int64) (BilledStorage, int64) {
	billed, _ := BilledObjects(storageClass, objects, bytes, nil, objects, bytes) // the average's minimum, a lower bound
	return billed, MonitoredAtLeast(objects, bytes)
}

// BilledObjectsAtMost is the most S3 can bill (BilledObjectsAtLeast).
func BilledObjectsAtMost(storageClass config.StorageClass, objects, bytes int64) (BilledStorage, int64) {
	billed, monitored := BilledObjects(storageClass, objects, bytes, nil, objects, bytes)
	if MinBillableObjectBytes(storageClass) == SmallObjectBytes {
		sizeGB := float64(max(bytes, 0)) / (1 << 30)
		billed.ClassGB = max(billed.ClassGB, sizeGB+float64(ShortfallAtMost(objects, bytes))/(1<<30))
	}
	return billed, monitored
}

// TransitionedAtMost is, for objects objects totalling bytes in STANDARD that
// a lifecycle rule moves to storageClass, their sizes not known, two bills,
// each at storageClass's and STANDARD's storage prices: priced at any
// prices, the larger of them is the most S3 bills them a month (#2469).
// Whether an object under 128 KB moves at all is the bucket's
// TransitionDefaultMinimumObjectSize: all_storage_classes_128K, S3's
// default, keeps it in STANDARD, and varies_by_storage_class moves it to
// GLACIER or DEEP_ARCHIVE, with their 40 KB overhead. A size filter on the
// rule can move it to any class, billed the class's 128 KB minimum. An
// object of 128 KB or more moves, with any overhead.
//
// Over the price of its bytes at storageClass's, a moved object costs at
// most the minimum and overhead a moved empty object pays, and one left in
// STANDARD its bytes at STANDARD's price less the class's, on under 128 KB.
// Summed over the objects, that is the most either with every object moved,
// the first bill, or with as many objects as the bytes fill at 128 KB left
// in STANDARD and the rest moved empty, the second. INTELLIGENT_TIERING has
// no minimum or overhead: its monitoring fee is MonitoredAtMost's.
func TransitionedAtMost(storageClass config.StorageClass, objects, bytes int64) [2]BilledStorage {
	objects, bytes = max(objects, 0), max(bytes, 0)
	n, b := float64(objects), float64(bytes)
	var emptyClass, emptyStandard float64 // what a moved empty object pays, in bytes at each price
	switch storageClass {
	case config.StorageClassGlacier, config.StorageClassDeepArchive:
		emptyClass, emptyStandard = ArchiveOverheadClassBytes, ArchiveOverheadStandardBytes
	default:
		emptyClass = float64(MinBillableObjectBytes(storageClass))
	}
	const gb = 1 << 30
	staying := min(b, n*SmallObjectBytes) // the bytes of the objects that stay
	rest := n - staying/SmallObjectBytes  // the objects that move empty
	return [2]BilledStorage{
		{ClassGB: (b + n*emptyClass) / gb, StandardGB: n * emptyStandard / gb},
		{ClassGB: (b - staying + rest*emptyClass) / gb, StandardGB: (staying + rest*emptyStandard) / gb},
	}
}

// MonitoredObjectsOf is how many objects of sizes INTELLIGENT_TIERING
// monitors and charges the monitoring fee for: those of
// IntelligentTieringMonitoredBytes or more (#2444). It is exact where each
// object's size is known, as MonitoringCost, which charges all of them or
// none by their average size, isn't.
func MonitoredObjectsOf(sizes ...int64) int64 {
	var n int64
	for _, size := range sizes {
		if size >= IntelligentTieringMonitoredBytes {
			n++
		}
	}
	return n
}

// MonitoringCostOf is the monthly INTELLIGENT_TIERING monitoring fee for
// monitored objects in a storage class: 0 in any other class.
func MonitoringCostOf(storageClass config.StorageClass, monitored int64) float64 {
	if storageClass != config.StorageClassIntelligentTiering || monitored <= 0 {
		return 0
	}
	return float64(monitored) / 1000 * IntelligentTieringMonitoringFee
}

// BilledObjects is what S3 bills for a month of objects objects totalling
// bytes in a storage class (#2198): the storage (BilledStorageGB), and how
// many of them INTELLIGENT_TIERING monitors (MonitoringCostOf charges the
// fee on them). small, when not nil, is the small objects of the set the
// objects are, or are part of, of setObjects objects totalling setBytes.
// Each object is then billed at the class's minimum, and the fee charged on
// each of 128 KB or more: exactly for the set, erring high for part of it
// (SmallObjects.Bound). Without it, the minimum is applied to the average
// size, which errs low on a mix of sizes, and the fee to MonitoredAtMost,
// which errs high.
func BilledObjects(storageClass config.StorageClass, objects, bytes int64, small *SmallObjects, setObjects, setBytes int64) (BilledStorage, int64) {
	objects, bytes = max(objects, 0), max(bytes, 0)
	sizeGB := float64(bytes) / (1 << 30)
	var avgObjectKB float64
	if objects > 0 {
		avgObjectKB = float64(bytes) / float64(objects) / 1024
	}
	billed := BilledStorageGB(storageClass, int(objects), sizeGB, avgObjectKB)
	if small == nil {
		return billed, MonitoredAtMost(objects, bytes)
	}
	shortfall, monitored := small.Bound(setObjects, setBytes, objects, bytes)
	if MinBillableObjectBytes(storageClass) == SmallObjectBytes {
		// Never below the average's rule, which is a lower bound.
		billed.ClassGB = max(billed.ClassGB, sizeGB+float64(shortfall)/(1<<30))
	}
	return billed, monitored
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
		// $0.03 per 1,000: the S3 pricing page's GLACIER PUT rate, and
		// AmazonGlacier's upload rate (Requests-Tier1, recorded 2026-12-03).
		// The AmazonS3 recording lists no GLACIER request product.
		return 0.03
	case config.StorageClassGlacierIR:
		return 0.02
	case config.StorageClassDeepArchive:
		return 0.05
	default:
		return 0.005
	}
}

// VerbPart names the requests that open a multipart upload and send its parts
// (CreateMultipartUpload and UploadPart), for RequestPrice and the Price
// List's request queries (#1528).
const VerbPart = "PART"

// PartRequestPrice returns the per-1,000 price of CreateMultipartUpload and
// UploadPart requests to a storage class. They are PUT-tier requests, at
// PutRequestPrice, except to DEEP_ARCHIVE: the recorded Price List
// (AmazonS3GlacierDeepArchive, us-east-1, 2026-12-03) lists
// InitiateMultipartUpload and UploadPart at $0.000005 a request, a tenth of
// its PutObject and CompleteMultipartUpload ($0.00005, Requests-GDA-Tier1).
// GLACIER's multipart requests are priced as PUTs: neither the AmazonS3 nor the
// AmazonGlacier recording lists them apart.
func PartRequestPrice(storageClass config.StorageClass) float64 {
	if storageClass == config.StorageClassDeepArchive {
		return 0.005
	}
	return PutRequestPrice(storageClass)
}

// SeparatePartPrice reports whether storageClass bills CreateMultipartUpload
// and UploadPart at a price of their own (PartRequestPrice) rather than as
// PUTs: DEEP_ARCHIVE.
func SeparatePartPrice(storageClass config.StorageClass) bool {
	return storageClass == config.StorageClassDeepArchive
}

// How CargoShip's uploaders send an object to S3, and so the requests S3 bills
// to store it (#1528).
const (
	// UploadPartBytes is the part size an archive upload sends a chunk in: the
	// pipeline's DefaultUploadPartSize and its transporters' MultipartChunkSize.
	UploadPartBytes int64 = 64 << 20
	// MultipartThresholdBytes is the size from which the uploaders send an
	// object as a multipart upload: the AWS SDK transfer manager's default
	// (16 MiB), which they keep. A smaller object is one PutObject.
	MultipartThresholdBytes int64 = 16 << 20
)

// UploadRequests is the requests S3 bills to store some objects: Puts at the
// class's PUT price (PutRequestPrice), Parts at PartRequestPrice.
type UploadRequests struct {
	// Puts are PutObject, and CreateMultipartUpload, UploadPart and
	// CompleteMultipartUpload where the class bills them as PUTs.
	Puts float64
	// Parts are CreateMultipartUpload and UploadPart, for a class that bills
	// them apart (SeparatePartPrice); 0 for any other.
	Parts float64
}

// Total is every request.
func (r UploadRequests) Total() float64 { return r.Puts + r.Parts }

// Plus is r and o together.
func (r UploadRequests) Plus(o UploadRequests) UploadRequests {
	return UploadRequests{Puts: r.Puts + o.Puts, Parts: r.Parts + o.Parts}
}

// RequestsToUpload returns the requests S3 bills to store objects objects
// averaging avgObjectBytes in storageClass, as CargoShip's uploaders send
// them (#1528):
//   - an object under MultipartThresholdBytes is one PutObject;
//   - a larger one is a multipart upload: CreateMultipartUpload, an UploadPart
//     per UploadPartBytes, and CompleteMultipartUpload.
//
// A direct upload sends each file as one PutObject, whatever its size: a
// caller that knows the objects are direct files counts one PUT each. The
// budget gate counted one PUT per 100 MB, with no Create or Complete.
func RequestsToUpload(storageClass config.StorageClass, objects int64, avgObjectBytes float64) UploadRequests {
	if objects <= 0 {
		return UploadRequests{}
	}
	n := float64(objects)
	if avgObjectBytes < float64(MultipartThresholdBytes) {
		return UploadRequests{Puts: n}
	}
	parts := math.Ceil(avgObjectBytes / float64(UploadPartBytes))
	if SeparatePartPrice(storageClass) {
		return UploadRequests{Puts: n, Parts: n * (1 + parts)}
	}
	return UploadRequests{Puts: n * (2 + parts)}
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

// StoragePriceErringHigh returns the storage price to hold a record of
// storageClass to, in USD per GB-month, and whether it is the class's own.
// It is StoragePrice for a class the table prices, modelled or not
// (REDUCED_REDUNDANCY, EXPRESS_ONEZONE), in any spelling ParseStorageClass
// takes. For any other class it is the highest storage price the table
// holds, which errs high, where StoragePrice's STANDARD default could err
// low: own is false, so the caller can flag it. No class is STANDARD, as a
// cost record with none is.
//
// Every price for a legacy cost record goes through it, never StoragePrice
// or another stack's fallback, whose defaults (STANDARD's price for a class
// they don't know) can err low.
func StoragePriceErringHigh(storageClass config.StorageClass) (price float64, own bool) {
	known := slices.Concat(allClasses(), unmodelledClasses())
	name := config.StorageClass(strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(string(storageClass))), "-", "_"))
	if name == "" {
		name = config.StorageClassStandard
	}
	if slices.Contains(known, name) {
		return StoragePrice(name), true
	}
	for _, c := range known {
		price = max(price, StoragePrice(c))
	}
	return price, false
}
