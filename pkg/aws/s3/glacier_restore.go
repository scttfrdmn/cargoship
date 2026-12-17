// Package s3 provides S3 transport utilities including Glacier/Deep Archive
// restoration orchestration (Issue #200).
package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// RestoreTier controls Glacier retrieval speed and cost.
type RestoreTier string

const (
	// RestoreTierExpedited retrieves data in 1–5 minutes (most expensive).
	// Not available for DEEP_ARCHIVE.
	RestoreTierExpedited RestoreTier = "Expedited"
	// RestoreTierStandard retrieves data in 3–5 hours.
	RestoreTierStandard RestoreTier = "Standard"
	// RestoreTierBulk retrieves data in 5–12 hours (cheapest).
	RestoreTierBulk RestoreTier = "Bulk"
)

// DefaultRestoreTier is used when no tier is explicitly specified.
const DefaultRestoreTier = RestoreTierStandard

// ErrUnknownRestoreTier is returned by ParseRestoreTier for a name that is not a
// retrieval tier.
var ErrUnknownRestoreTier = errors.New("unknown Glacier retrieval tier")

// ErrTierUnsupported is returned when a tier can't retrieve some of the objects
// asked for: S3 has no Expedited retrieval from DEEP_ARCHIVE.
var ErrTierUnsupported = errors.New("retrieval tier not available for this storage class")

// ParseRestoreTier reads a --tier value, in any case; "" is the default tier
// (#998). The help documents lowercase names, which matched no RestoreTier
// constant, so expedited and bulk retrievals were sent, and priced, as Standard.
func ParseRestoreTier(s string) (RestoreTier, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return DefaultRestoreTier, nil
	case "expedited":
		return RestoreTierExpedited, nil
	case "standard":
		return RestoreTierStandard, nil
	case "bulk":
		return RestoreTierBulk, nil
	}
	return "", fmt.Errorf("%w %q (want expedited, standard or bulk)", ErrUnknownRestoreTier, s)
}

// CheckTier reports whether tier can retrieve every frozen object in r. S3 has
// no Expedited retrieval from DEEP_ARCHIVE and rejects each such request, so
// that is refused before any retrieval is requested (#998).
func (r *AccessibilityReport) CheckTier(tier RestoreTier) error {
	if tier != RestoreTierExpedited {
		return nil
	}
	frozen := make(map[string]bool, len(r.Frozen))
	for _, k := range r.Frozen {
		frozen[k] = true
	}
	n := 0
	for _, o := range r.Objects {
		if frozen[o.Key] && o.restoreClass() == string(s3types.StorageClassDeepArchive) {
			n++
		}
	}
	if n == 0 {
		return nil
	}
	return fmt.Errorf("%w: expedited retrieval isn't available for DEEP_ARCHIVE or INTELLIGENT_TIERING's Deep Archive Access tier, "+
		"and %d of the %d chunk(s) to retrieve are in one of them; "+
		"use --tier standard (about 12 hours) or --tier bulk (about 48 hours)", ErrTierUnsupported, n, len(r.Frozen))
}

// DefaultRestoreDays is the number of days a restored copy remains available.
const DefaultRestoreDays int32 = 7

// DefaultGlacierPollInterval is how often WaitForRestore checks object status.
const DefaultGlacierPollInterval = 30 * time.Second

// estimatedRestoreDuration returns the approximate wait time for a restore by
// storage class and tier.
func estimatedRestoreDuration(storageClass string, tier RestoreTier) string {
	switch storageClass {
	case "DEEP_ARCHIVE":
		if tier == RestoreTierBulk {
			return "12–48 hours"
		}
		return "9–12 hours"
	default: // GLACIER
		switch tier {
		case RestoreTierExpedited:
			return "1–5 minutes"
		case RestoreTierBulk:
			return "5–12 hours"
		default:
			return "3–5 hours"
		}
	}
}

// GlacierS3Client is the subset of the S3 API required by GlacierRestorer.
type GlacierS3Client interface {
	HeadObject(ctx context.Context, input *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	RestoreObject(ctx context.Context, input *s3.RestoreObjectInput, opts ...func(*s3.Options)) (*s3.RestoreObjectOutput, error)
}

// GlacierObjectRestoreStatus describes the current accessibility of a single S3 object.
type GlacierObjectRestoreStatus int

const (
	// GlacierObjectAccessible means the object can be downloaded immediately.
	GlacierObjectAccessible GlacierObjectRestoreStatus = iota
	// GlacierObjectRestoreInProgress means a restore was requested but is not yet complete.
	GlacierObjectRestoreInProgress
	// GlacierObjectFrozen means the object is in Glacier/Deep Archive with no pending restore.
	GlacierObjectFrozen
)

// GlacierObjectInfo describes the storage state of one S3 object key.
type GlacierObjectInfo struct {
	Key          string
	StorageClass string
	Status       GlacierObjectRestoreStatus
	// ArchiveStatus is S3's archive state of an INTELLIGENT_TIERING object:
	// ARCHIVE_ACCESS or DEEP_ARCHIVE_ACCESS while it is in one of the opt-in
	// archive tiers, which are restored like GLACIER and DEEP_ARCHIVE (#1434),
	// and "" otherwise.
	ArchiveStatus string
	// ExpiresAt is when the restored copy will expire (only set when the
	// object was recently restored from Glacier).
	ExpiresAt *time.Time
	// SizeBytes is the content length from HeadObject.
	SizeBytes int64
	// ServerSideEncryption, SSEKMSKeyID and LastModified are how and when S3
	// stored the object, as HeadObject reports them: what a reader that
	// judges a manifest by its data's storage reads (#1560, #2148).
	ServerSideEncryption string
	SSEKMSKeyID          string
	LastModified         time.Time
}

// intelligentTiering reports whether o is in INTELLIGENT_TIERING.
func (o *GlacierObjectInfo) intelligentTiering() bool {
	return o.StorageClass == string(s3types.StorageClassIntelligentTiering)
}

// ReadBilled reports whether o is readable now but billed for each GB read:
// in GLACIER_IR, STANDARD_IA or ONEZONE_IA (#1442). A restored copy of an
// archive object isn't, nor is an object in STANDARD or INTELLIGENT_TIERING.
func (o *GlacierObjectInfo) ReadBilled() bool {
	return o.Status == GlacierObjectAccessible && ReadBilledClass(o.StorageClass)
}

// ReadBilledClass reports whether S3 bills each GB read of a readable object
// in storageClass, as HeadObject names it: GLACIER_IR, STANDARD_IA and
// ONEZONE_IA (#1442), whose fee is the same at every tier. An archive class
// bills the restore, not the read of the restored copy.
func ReadBilledClass(storageClass string) bool {
	return ReadPricePerGB(storageClass) > 0
}

// ReadPricePerGB is the list price S3 bills for each GB read of a readable
// object in storageClass (#1442): GLACIER_IR's and the IA classes', and 0
// for any other class, an archive class's restored copy among them. A job's
// download compares it with the price of the class its restore priced the
// read at (#2465 review, round 2's N3).
func ReadPricePerGB(storageClass string) float64 {
	class := config.StorageClass(storageClass)
	if pricingfallback.NeedsRestore(class) {
		return 0
	}
	return pricingfallback.RetrievalPricePerGB(class, string(DefaultRestoreTier))
}

// ReadPricedAt reports whether a read priced as one of an object in class
// priced is priced for the object in class now: whether S3 bills each GB of
// it at ReadPricePerGB(priced) or less. A read priced in GLACIER_IR is priced
// in STANDARD_IA, which S3 bills less, and not the other way round (#2465
// review, round 2's N3).
func ReadPricedAt(priced, now string) bool {
	return ReadPricePerGB(priced) >= ReadPricePerGB(now)
}

// restoreClass is the archive class o is retrieved like: an INTELLIGENT_TIERING
// object in its Deep Archive Access tier like DEEP_ARCHIVE, and in its Archive
// Access tier like GLACIER (the same retrieval tiers and times). Any other
// object is its own storage class.
func (o *GlacierObjectInfo) restoreClass() string {
	if o.intelligentTiering() {
		switch s3types.ArchiveStatus(o.ArchiveStatus) {
		case s3types.ArchiveStatusDeepArchiveAccess:
			return string(s3types.StorageClassDeepArchive)
		case s3types.ArchiveStatusArchiveAccess:
			return string(s3types.StorageClassGlacier)
		}
	}
	return o.StorageClass
}

// AccessibilityReport summarises the Glacier state of a set of S3 object keys.
type AccessibilityReport struct {
	// Objects is the per-key status.
	Objects []GlacierObjectInfo
	// Accessible contains keys that can be downloaded immediately.
	Accessible []string
	// InProgress contains keys whose restore has already been initiated.
	InProgress []string
	// Frozen contains keys that were archived with no restore in progress when
	// Check ran. They stay listed after RequestRestore, since they are still not
	// readable.
	Frozen []string
	// JustRequested contains the Frozen keys RequestRestore issued RestoreObject
	// for. Check alone leaves it empty.
	JustRequested []string
	// Refused holds each object GlacierRestorer.Refuse refused, with why, in
	// the order checked: an archived one (#2148), or one whose read is billed
	// (#2458). They are in no other list, nor in Objects or the estimate:
	// nothing is requested, waited for or priced for them.
	Refused []RefusedObject
	// EstimatedCostUSD is the approximate cost of retrieving the objects
	// (USD), net of the GlacierRestorer's contract pricing (#1391): the
	// restore requests and per-GB retrieval fees of the frozen objects, and
	// the per-GB retrieval fee of the GLACIER_IR, STANDARD_IA and ONEZONE_IA
	// objects, which are read without a restore but bill each GB read (#1442).
	EstimatedCostUSD float64
	// RetrievalListNet is EstimatedCostUSD at list prices and net, and the
	// savings.
	RetrievalListNet pricing.Amount
	// RestoreRequestsListNet is the restore requests' part of
	// RetrievalListNet.
	RestoreRequestsListNet pricing.Amount
	// RestoreRequests is how many restore requests RestoreRequestsListNet
	// prices: one per frozen object.
	RestoreRequests int
	// RetrievalClasses are the storage classes whose retrieval was priced, in
	// the order first seen. The prices are the fallback table's.
	RetrievalClasses []string
	// DiscountsApplied names the discounts and price overrides that priced
	// the retrieval.
	DiscountsApplied []string
	// TotalSizeGB is the sum of all object sizes in GB.
	TotalSizeGB float64
}

// Keys returns the key of every object checked, in order: where each was
// found, which can differ from the key asked for (GlacierRestorer.AltKeys).
// It leaves out the Refused ones (RefusedKeys).
func (r *AccessibilityReport) Keys() []string {
	keys := make([]string, len(r.Objects))
	for i := range r.Objects {
		keys[i] = r.Objects[i].Key
	}
	return keys
}

// Classes returns the storage class HeadObject named for each object
// checked, by the key it was found at ("" for STANDARD, which HEAD doesn't
// name). It leaves out the Refused ones. A restore's job records it, so its
// download can tell a read S3 bills that the restore priced from one it
// didn't (#2465 review, N3).
func (r *AccessibilityReport) Classes() map[string]string {
	classes := make(map[string]string, len(r.Objects))
	for i := range r.Objects {
		classes[r.Objects[i].Key] = r.Objects[i].StorageClass
	}
	return classes
}

// RefusedKeys returns the key of each Refused object, in order.
func (r *AccessibilityReport) RefusedKeys() []string {
	keys := make([]string, len(r.Refused))
	for i := range r.Refused {
		keys[i] = r.Refused[i].Key
	}
	return keys
}

// AllAccessible returns true when every key is immediately downloadable.
func (r *AccessibilityReport) AllAccessible() bool {
	return len(r.Frozen) == 0 && len(r.InProgress) == 0
}

// RefusedObject is an object a GlacierRestorer's Refuse refused, archived or
// with its read billed: its key, where it was found; Asked, the key Check was
// given for it, which differs when it was found at another location
// (AltKeys); and why.
type RefusedObject struct {
	Key, Asked string
	Err        error
}

// GlacierRestorer checks S3 object accessibility and orchestrates
// Glacier/Deep Archive restorations (Issue #200).
type GlacierRestorer struct {
	s3Client GlacierS3Client
	// Days is how long a restored copy remains available after retrieval.
	Days int32
	// AltKeys, when set, names the other locations to look for a key whose
	// HeadObject is NotFound, in the order to try them. Check reports the key
	// the object was found at, so RequestRestore, WaitForRestore and a saved
	// restore job use it too. An archive written before #1012 under a prefix
	// typed with a trailing slash keeps its chunks at "<p>//uploads/…", not
	// where the manifest's keys resolve (#1105), and a chunk a balance before
	// #1637 wrote under a prefix named "uploads" is where that release's
	// resolution named it; an archive can have both (#1637).
	AltKeys func(key string) []string
	// Contract is the user's contract pricing (cost_control.pricing, #1391):
	// Check prices the retrieval fee net of it. nil is none.
	Contract *pricing.Contract
	// Refuse, when set, is asked by Check of each object it finds archived,
	// frozen or with its retrieval in progress, and of each readable one
	// whose read S3 bills, in GLACIER_IR, STANDARD_IA or ONEZONE_IA (#2458),
	// with what its HEAD found. One it returns an error for is left out of
	// the report but for Refused, so it is neither priced, requested nor
	// waited for. A restore asks the guard it reads through, which would
	// refuse the object's read (#2148): it had paid to retrieve, and waited
	// for, objects whose files it then refused to write.
	Refuse func(ctx context.Context, o GlacierObjectInfo) error
}

// NewGlacierRestorer creates a GlacierRestorer using the provided S3 client.
// Pass 0 for days to use DefaultRestoreDays.
func NewGlacierRestorer(client GlacierS3Client, days int32) *GlacierRestorer {
	if days <= 0 {
		days = DefaultRestoreDays
	}
	return &GlacierRestorer{s3Client: client, Days: days}
}

// Check inspects each key's storage state with HeadObject and estimates the
// cost of retrieving the objects: the restore requests and per-GB retrieval of
// the frozen ones, and the per-GB retrieval fee of the GLACIER_IR,
// STANDARD_IA and ONEZONE_IA ones (#1442), net of the contract pricing. It is
// read-only: it never issues RestoreObject, so it is safe for a dry run and for
// a cost check that has to happen before any money is spent (#973). Call
// RequestRestore afterwards to start the retrievals.
func (gr *GlacierRestorer) Check(ctx context.Context, bucket string, keys []string, tier RestoreTier) (*AccessibilityReport, error) {
	if tier == "" {
		tier = DefaultRestoreTier
	}

	report := &AccessibilityReport{}
	// What each class's retrieval bills for, priced once per class below.
	type billed struct {
		requests int
		bytes    int64
	}
	byClass := map[config.StorageClass]*billed{}
	bill := func(class config.StorageClass, requests int, bytes int64) {
		b, ok := byClass[class]
		if !ok {
			b = &billed{}
			byClass[class] = b
			report.RetrievalClasses = append(report.RetrievalClasses, string(class))
		}
		b.requests += requests
		b.bytes += bytes
	}

	for _, asked := range keys {
		info, err := gr.locate(ctx, bucket, asked)
		if err != nil {
			return nil, err
		}
		key := info.Key
		class := config.StorageClass(info.StorageClass)
		billedRead := info.ReadBilled()
		// #2458: an object whose read is billed is asked too, as an
		// archived one is (#2148): it was priced, counted against the cap
		// and read, and refused only then.
		if (info.Status != GlacierObjectAccessible || billedRead) && gr.Refuse != nil {
			if rerr := gr.Refuse(ctx, *info); rerr != nil {
				report.Refused = append(report.Refused, RefusedObject{Key: key, Asked: asked, Err: rerr})
				continue
			}
		}
		report.Objects = append(report.Objects, *info)
		report.TotalSizeGB += float64(info.SizeBytes) / (1024 * 1024 * 1024)

		switch info.Status {
		case GlacierObjectAccessible:
			report.Accessible = append(report.Accessible, key)
			if billedRead {
				bill(class, 0, info.SizeBytes)
			}

		case GlacierObjectRestoreInProgress:
			report.InProgress = append(report.InProgress, key)

		case GlacierObjectFrozen:
			// A restore request, and the per-GB retrieval fee, by tier.
			// DEEP_ARCHIVE has no Expedited tier, so it is priced as Standard.
			bill(class, 1, info.SizeBytes)
			report.Frozen = append(report.Frozen, key)
		}
	}

	// From the canonical table (#237, #1391), net of the contract pricing,
	// through the pricer the cost calculator's restore estimates use (#1442).
	for _, name := range report.RetrievalClasses {
		class := config.StorageClass(name)
		b := byClass[class]
		rc := gr.Contract.Retrieval(class, string(tier), b.requests, float64(b.bytes)/(1024*1024*1024))
		report.RetrievalListNet = report.RetrievalListNet.Plus(rc.Total())
		report.RestoreRequestsListNet = report.RestoreRequestsListNet.Plus(rc.Requests)
		report.RestoreRequests += b.requests
		report.DiscountsApplied = pricing.MergeNames(report.DiscountsApplied, rc.Applied...)
	}
	report.EstimatedCostUSD = report.RetrievalListNet.NetCost

	return report, nil
}

// RequestRestore issues RestoreObject at the given tier for every frozen key in
// report that has not been requested yet, recording each in JustRequested. This
// is the step that is billed, so callers apply their dry-run and cost checks to
// the report from Check first (#973). On error, JustRequested holds the keys
// that were requested before the failure.
func (gr *GlacierRestorer) RequestRestore(ctx context.Context, bucket string, report *AccessibilityReport, tier RestoreTier) error {
	if tier == "" {
		tier = DefaultRestoreTier
	}
	if err := report.CheckTier(tier); err != nil {
		return err
	}
	requested := make(map[string]bool, len(report.JustRequested))
	for _, k := range report.JustRequested {
		requested[k] = true
	}
	tiering := make(map[string]bool)
	for i := range report.Objects {
		if report.Objects[i].intelligentTiering() {
			tiering[report.Objects[i].Key] = true
		}
	}
	for _, key := range report.Frozen {
		if requested[key] {
			continue
		}
		if err := gr.requestRestore(ctx, bucket, key, tier, tiering[key]); err != nil {
			return fmt.Errorf("RestoreObject %q: %w", key, err)
		}
		report.JustRequested = append(report.JustRequested, key)
		requested[key] = true
	}
	return nil
}

// CheckAndRestore runs Check and then RequestRestore, requesting every frozen
// key with no chance to look at the estimate in between. Use it only where the
// retrieval was already approved — `restore jobs check` re-requesting a job's
// chunks. A command with --dry-run or a cost cap must call Check, apply them,
// and then RequestRestore (#973).
//
// A key whose restore is already in progress is reported in InProgress without
// a duplicate request.
func (gr *GlacierRestorer) CheckAndRestore(ctx context.Context, bucket string, keys []string, tier RestoreTier) (*AccessibilityReport, error) {
	report, err := gr.Check(ctx, bucket, keys, tier)
	if err != nil {
		return nil, err
	}
	if err := gr.RequestRestore(ctx, bucket, report, tier); err != nil {
		return nil, err
	}
	return report, nil
}

// WaitForRestore polls each key in keys until all are accessible or ctx is
// cancelled. It calls progressFn (if non-nil) before each sleep with the
// number of keys still pending.
func (gr *GlacierRestorer) WaitForRestore(ctx context.Context, bucket string, keys []string, pollInterval time.Duration, progressFn func(pending int)) error {
	if pollInterval <= 0 {
		pollInterval = DefaultGlacierPollInterval
	}
	pending := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		pending[k] = struct{}{}
	}

	for len(pending) > 0 {
		if progressFn != nil {
			progressFn(len(pending))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}

		for key := range pending {
			info, err := gr.headObject(ctx, bucket, key)
			if err != nil {
				return fmt.Errorf("HeadObject %q: %w", key, err)
			}
			if info.Status == GlacierObjectAccessible {
				delete(pending, key)
			}
		}
	}

	return nil
}

// locate runs headObject on key and, when it misses there, on each of
// AltKeys' locations for it in turn. A miss is a NotFound, or an AccessDenied,
// which S3 returns for a missing key to a caller without s3:ListBucket
// (#1637); a location that misses either way is passed over. When none holds
// the object, the first location that failed otherwise is reported, after
// key's AccessDenied when there was one (#1691), since the denial is then the
// likelier cause; failing that, a NotFound is reported against key, naming
// every location, and key's AccessDenied as it is.
func (gr *GlacierRestorer) locate(ctx context.Context, bucket, key string) (*GlacierObjectInfo, error) {
	info, err := gr.headObject(ctx, bucket, key)
	if err == nil {
		return info, nil
	}
	var alts []string
	if gr.AltKeys != nil && (isNotFound(err) || isAccessDenied(err)) {
		alts = gr.AltKeys(key)
	}
	if len(alts) == 0 {
		return nil, fmt.Errorf("HeadObject %q: %w", key, err)
	}
	var altErr error
	for _, alt := range alts {
		info, aerr := gr.headObject(ctx, bucket, alt)
		switch {
		case aerr == nil:
			return info, nil
		case isNotFound(aerr), isAccessDenied(aerr):
		case altErr == nil:
			altErr = fmt.Errorf("HeadObject %q (not at %q): %w", alt, key, aerr)
		}
	}
	switch {
	case altErr != nil && isAccessDenied(err):
		return nil, fmt.Errorf("HeadObject %q: %w; and %w", key, err, altErr)
	case altErr != nil:
		return nil, altErr
	case !isNotFound(err):
		return nil, fmt.Errorf("HeadObject %q: %w", key, err)
	}
	quoted := make([]string, len(alts))
	for i, alt := range alts {
		quoted[i] = fmt.Sprintf("%q", alt)
	}
	return nil, fmt.Errorf("HeadObject %q (and %s): %w", key, strings.Join(quoted, ", "), err)
}

// isAccessDenied reports whether err is S3 refusing the request, which is
// what a HeadObject of a missing key gets without s3:ListBucket.
func isAccessDenied(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "AccessDenied", "Forbidden":
			return true
		}
	}
	var respErr *awshttp.ResponseError
	return errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusForbidden
}

// isNotFound reports whether err is S3's "no such object". A HeadObject 404
// has no body to carry a NoSuchKey code, so the SDK reports it as NotFound.
func isNotFound(err error) bool {
	var nf *s3types.NotFound
	var nsk *s3types.NoSuchKey
	if errors.As(err, &nf) || errors.As(err, &nsk) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotFound", "NoSuchKey", "404":
			return true
		}
	}
	return false
}

// headObject calls HeadObject and parses the result into a GlacierObjectInfo.
func (gr *GlacierRestorer) headObject(ctx context.Context, bucket, key string) (*GlacierObjectInfo, error) {
	out, err := gr.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, err
	}

	// StorageClass is a typed string alias; convert to plain string for map lookup.
	sc := string(out.StorageClass)

	info := &GlacierObjectInfo{
		Key:                  key,
		StorageClass:         sc,
		ArchiveStatus:        string(out.ArchiveStatus),
		Status:               GlacierObjectAccessible,
		ServerSideEncryption: string(out.ServerSideEncryption),
		SSEKMSKeyID:          aws.ToString(out.SSEKMSKeyId),
		LastModified:         aws.ToTime(out.LastModified),
	}
	if out.ContentLength != nil {
		info.SizeBytes = *out.ContentLength
	}

	// #1434: INTELLIGENT_TIERING's archive tiers need a restore too. They
	// were taken for readable, so no retrieval was requested and the
	// download failed with InvalidObjectState.
	if isGlacierClass(sc) || (info.intelligentTiering() && info.ArchiveStatus != "") {
		if out.Restore == nil || *out.Restore == "" {
			info.Status = GlacierObjectFrozen
		} else {
			restore := *out.Restore
			switch {
			case strings.Contains(restore, `ongoing-request="true"`):
				info.Status = GlacierObjectRestoreInProgress
			case strings.Contains(restore, `ongoing-request="false"`):
				info.Status = GlacierObjectAccessible
				if t := parseRestoreExpiry(restore); t != nil {
					info.ExpiresAt = t
				}
			}
		}
	}

	return info, nil
}

// requestRestore issues a RestoreObject API call for a single key. tiering is
// true for an INTELLIGENT_TIERING object, whose request carries no Days (#1434):
// S3 doesn't take one for it, since a restored object moves back to the
// Frequent Access tier rather than being a copy that expires.
func (gr *GlacierRestorer) requestRestore(ctx context.Context, bucket, key string, tier RestoreTier, tiering bool) error {
	s3Tier := s3types.TierStandard
	switch tier {
	case RestoreTierExpedited:
		s3Tier = s3types.TierExpedited
	case RestoreTierBulk:
		s3Tier = s3types.TierBulk
	}

	req := &s3types.RestoreRequest{
		GlacierJobParameters: &s3types.GlacierJobParameters{
			Tier: s3Tier,
		},
	}
	if !tiering {
		req.Days = aws.Int32(gr.Days)
	}
	_, err := gr.s3Client.RestoreObject(ctx, &s3.RestoreObjectInput{
		Bucket:         aws.String(bucket),
		Key:            aws.String(key),
		RestoreRequest: req,
	})
	return err
}

// isGlacierClass returns true for storage classes that require a restore request.
func isGlacierClass(sc string) bool {
	return sc == "GLACIER" || sc == "DEEP_ARCHIVE"
}

// parseRestoreExpiry extracts the expiry time from a Restore header value like:
// ongoing-request="false", expiry-date="Fri, 21 Dec 2012 00:00:00 GMT"
func parseRestoreExpiry(header string) *time.Time {
	const prefix = `expiry-date="`
	idx := strings.Index(header, prefix)
	if idx < 0 {
		return nil
	}
	rest := header[idx+len(prefix):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		return nil
	}
	t, err := time.Parse(time.RFC1123, rest[:end])
	if err != nil {
		return nil
	}
	return &t
}

// EstimateRetrievalCost returns the approximate retrieval cost in USD for
// sizeGB bytes at the given storage class and tier.
func EstimateRetrievalCost(sizeGB float64, storageClass string, tier RestoreTier) float64 {
	return sizeGB * pricingfallback.RetrievalPricePerGB(config.StorageClass(storageClass), string(tier))
}

// FormatAccessibilityReport returns a human-readable summary of an
// AccessibilityReport for display in CLI output.
func FormatAccessibilityReport(report *AccessibilityReport, tier RestoreTier) string {
	var sb strings.Builder

	sc := ""
	if len(report.Objects) > 0 {
		sc = report.Objects[0].restoreClass() // #1434: an INTELLIGENT_TIERING archive tier waits like its archive class
	}
	eta := estimatedRestoreDuration(sc, tier)
	if len(report.JustRequested) > 0 {
		fmt.Fprintf(&sb, "🧊 Restore requested for %d chunk(s) — estimated ready in %s\n", len(report.JustRequested), eta)
	}
	if n := len(report.Frozen) - len(report.JustRequested); n > 0 {
		fmt.Fprintf(&sb, "🧊 %d chunk(s) are archived and need a retrieval request (none sent) — ready about %s after one is sent\n", n, eta)
	}
	if len(report.InProgress) > 0 {
		fmt.Fprintf(&sb, "⏳ %d chunk(s) already being restored (in-progress)\n", len(report.InProgress))
	}
	if report.EstimatedCostUSD > 0 || report.RetrievalListNet.Savings != 0 {
		note := ""
		if a := report.RetrievalListNet; a.Savings != 0 {
			// #1391: net of the contract pricing.
			note = fmt.Sprintf(" net (list $%.4f, savings $%.4f)", a.ListCost, a.Savings)
		}
		fmt.Fprintf(&sb, "💰 Estimated retrieval cost: $%.4f USD%s (%.2f GB at %s tier)\n",
			report.EstimatedCostUSD, note, report.TotalSizeGB, tier)
		// #1442: the restore requests are billed per object, whatever its size.
		if req := report.RestoreRequestsListNet; req.NetCost > 0 {
			fmt.Fprintf(&sb, "   including $%.4f for %d restore request(s)\n", req.NetCost, report.RestoreRequests)
		}
	}

	return sb.String()
}
