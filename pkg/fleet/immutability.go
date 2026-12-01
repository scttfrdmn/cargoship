package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"
)

// Severity ranks an immutability finding. Higher is worse; Unknown (a check we
// couldn't complete, e.g. AccessDenied) ranks above Warn but below Critical — it is
// uncertainty, not a confirmed gap.
type Severity int

const (
	SevOK Severity = iota
	SevWarn
	SevUnknown
	SevCritical
)

func (s Severity) String() string {
	switch s {
	case SevOK:
		return "OK"
	case SevWarn:
		return "WARN"
	case SevCritical:
		return "CRITICAL"
	default:
		return "UNKNOWN"
	}
}

// MarshalJSON emits the label so --json output is human-readable.
func (s Severity) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// UnmarshalJSON parses the label form back (round-trips MarshalJSON).
func (s *Severity) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return err
	}
	switch str {
	case "OK":
		*s = SevOK
	case "WARN":
		*s = SevWarn
	case "CRITICAL":
		*s = SevCritical
	default:
		*s = SevUnknown
	}
	return nil
}

// ImmutabilityFinding is one check in the fleet-bucket posture audit (#616).
type ImmutabilityFinding struct {
	Check       string   `json:"check"`
	Severity    Severity `json:"severity"`
	Summary     string   `json:"summary"`
	Detail      string   `json:"detail,omitempty"`
	Remediation string   `json:"remediation,omitempty"`
}

// ImmutabilityReport is the immutability/hygiene posture of a fleet bucket: is
// history protected against a stolen delete-capable credential, and is
// failed-upload hygiene in place. Object Lock and versioning are bucket-level;
// the multipart-upload rule must cover the fleet's writers/ prefix (#1029).
type ImmutabilityReport struct {
	Bucket   string                `json:"bucket"`
	Findings []ImmutabilityFinding `json:"findings"`
}

// Worst returns the highest severity across the findings (SevOK for none).
func (r ImmutabilityReport) Worst() Severity {
	worst := SevOK
	for _, f := range r.Findings {
		if f.Severity > worst {
			worst = f.Severity
		}
	}
	return worst
}

// AtLeast returns the findings of severity min or worse, in report order: the
// ones that fail an audit run with that threshold (#1308).
func (r ImmutabilityReport) AtLeast(min Severity) []ImmutabilityFinding {
	var out []ImmutabilityFinding
	for _, f := range r.Findings {
		if f.Severity >= min {
			out = append(out, f)
		}
	}
	return out
}

// BucketPostureAPI is the minimal read-only S3 surface the audit needs; *s3.Client
// satisfies it. All three calls are GETs — the audit never mutates the bucket.
type BucketPostureAPI interface {
	GetBucketVersioning(ctx context.Context, in *s3.GetBucketVersioningInput, optFns ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error)
	GetObjectLockConfiguration(ctx context.Context, in *s3.GetObjectLockConfigurationInput, optFns ...func(*s3.Options)) (*s3.GetObjectLockConfigurationOutput, error)
	GetBucketLifecycleConfiguration(ctx context.Context, in *s3.GetBucketLifecycleConfigurationInput, optFns ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error)
}

// AuditBucketImmutability runs the versioning + Object Lock + lifecycle-hygiene checks
// against a fleet bucket and returns a posture report. base is the fleet's base
// prefix (the S3 URL the agents back up to; "" for the bucket root): the
// lifecycle check needs a rule that aborts multipart uploads under its writers/
// prefix. It never mutates the bucket and never returns a fatal error for a single
// denied/failed check — that check becomes an Unknown finding so the rest of the
// report still renders.
func AuditBucketImmutability(ctx context.Context, api BucketPostureAPI, bucket, base string) (ImmutabilityReport, error) {
	return ImmutabilityReport{
		Bucket: bucket,
		Findings: []ImmutabilityFinding{
			checkVersioning(ctx, api, bucket),
			checkObjectLock(ctx, api, bucket),
			checkLifecycleMPU(ctx, api, bucket, WritersPrefix(base)),
		},
	}, nil
}

// WritersPrefix is the key prefix a fleet's agents write under: <base>/writers/,
// or writers/ at the bucket root.
func WritersPrefix(base string) string {
	return path.Join(strings.Trim(base, "/"), "writers") + "/"
}

func checkVersioning(ctx context.Context, api BucketPostureAPI, bucket string) ImmutabilityFinding {
	out, err := api.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(bucket)})
	if err != nil {
		return unknownFinding("versioning", "s3:GetBucketVersioning", err)
	}
	switch out.Status {
	case s3types.BucketVersioningStatusEnabled:
		return ImmutabilityFinding{Check: "versioning", Severity: SevOK, Summary: "Enabled"}
	case s3types.BucketVersioningStatusSuspended:
		return ImmutabilityFinding{
			Check: "versioning", Severity: SevCritical, Summary: "Suspended",
			Detail:      "versioning was enabled then suspended; new overwrites and deletes are no longer versioned",
			Remediation: "re-enable bucket versioning (it is a prerequisite for the Object Lock backstop)",
		}
	default: // "" — never enabled
		return ImmutabilityFinding{
			Check: "versioning", Severity: SevCritical, Summary: "not enabled",
			Detail:      "without versioning an overwrite or delete is unrecoverable, and Object Lock cannot protect history",
			Remediation: "enable bucket versioning (prerequisite for the Object Lock backstop)",
		}
	}
}

func checkObjectLock(ctx context.Context, api BucketPostureAPI, bucket string) ImmutabilityFinding {
	const notConfigured = "not configured"
	out, err := api.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String(bucket)})
	if err != nil {
		if code := apiErrCode(err); code == "ObjectLockConfigurationNotFoundError" {
			return objectLockAbsent(notConfigured)
		}
		return unknownFinding("object-lock", "s3:GetObjectLockConfiguration", err)
	}
	cfg := out.ObjectLockConfiguration
	if cfg == nil || cfg.ObjectLockEnabled != s3types.ObjectLockEnabledEnabled {
		return objectLockAbsent(notConfigured)
	}
	if cfg.Rule == nil || cfg.Rule.DefaultRetention == nil {
		return ImmutabilityFinding{
			Check: "object-lock", Severity: SevWarn, Summary: "enabled, no default retention",
			Detail:      "Object Lock is on but no default retention is set, so newly written objects are not automatically protected",
			Remediation: "set a default retention (governance mode) covering your recovery window",
		}
	}
	dr := cfg.Rule.DefaultRetention
	period := retentionPeriod(dr)
	detail := fmt.Sprintf("%s mode, default retention %s", dr.Mode, period)
	if dr.Mode == s3types.ObjectLockRetentionModeGovernance {
		detail += "; note governance mode can be bypassed by a principal with s3:BypassGovernanceRetention"
	} else {
		detail += "; compliance mode cannot be bypassed by any principal, including root"
	}
	return ImmutabilityFinding{
		Check: "object-lock", Severity: SevOK,
		Summary: fmt.Sprintf("%s, %s", dr.Mode, period),
		Detail:  detail,
	}
}

func objectLockAbsent(summary string) ImmutabilityFinding {
	return ImmutabilityFinding{
		Check: "object-lock", Severity: SevCritical, Summary: summary,
		Detail:      "a stolen delete-capable credential can destroy backup history",
		Remediation: "enable S3 Versioning + Object Lock (governance mode) on the fleet bucket; see the fleet immutability guide",
	}
}

func retentionPeriod(dr *s3types.DefaultRetention) string {
	switch {
	case dr.Days != nil && *dr.Days > 0:
		return fmt.Sprintf("%d days", *dr.Days)
	case dr.Years != nil && *dr.Years > 0:
		return fmt.Sprintf("%d years", *dr.Years)
	default:
		return "unspecified"
	}
}

// checkLifecycleMPU looks for an enabled rule that aborts incomplete multipart
// uploads for every key under writers, the prefix the agents write to. Any such
// rule used to pass, so one scoped to archives/ reported OK while the writers'
// uploads were never aborted (#1029).
func checkLifecycleMPU(ctx context.Context, api BucketPostureAPI, bucket, writers string) ImmutabilityFinding {
	out, err := api.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(bucket)})
	if err != nil {
		if code := apiErrCode(err); code == "NoSuchLifecycleConfiguration" {
			return lifecycleMPUMissing("no lifecycle rules", writers)
		}
		return unknownFinding("lifecycle-mpu", "s3:GetBucketLifecycleConfiguration", err)
	}
	var elsewhere []string
	for _, r := range out.Rules {
		if r.AbortIncompleteMultipartUpload == nil || r.Status != s3types.ExpirationStatusEnabled {
			continue
		}
		if mpuRuleCovers(r, writers) {
			days := aws.ToInt32(r.AbortIncompleteMultipartUpload.DaysAfterInitiation)
			return ImmutabilityFinding{
				Check: "lifecycle-mpu", Severity: SevOK,
				Summary: fmt.Sprintf("AbortIncompleteMultipartUpload after %dd covers %s (rule %s)", days, writers, aws.ToString(r.ID)),
			}
		}
		elsewhere = append(elsewhere, aws.ToString(r.ID))
	}
	if len(elsewhere) > 0 {
		return lifecycleMPUMissing(fmt.Sprintf("no AbortIncompleteMultipartUpload rule covers %s (rule %s is filtered to other objects)",
			writers, strings.Join(elsewhere, ", ")), writers)
	}
	return lifecycleMPUMissing("no AbortIncompleteMultipartUpload rule", writers)
}

// mpuRuleCovers reports whether rule r applies to every key under prefix. An
// incomplete multipart upload has no tags and no size, so a rule filtered by
// tag or object size never aborts it; S3 rejects most of those combinations
// anyway. A rule with no filter, or an empty prefix, covers the whole bucket.
func mpuRuleCovers(r s3types.LifecycleRule, prefix string) bool {
	// The deprecated top-level Prefix is still how older rules are scoped.
	//lint:ignore SA1019 see above
	rulePrefix := aws.ToString(r.Prefix) //nolint:staticcheck // see above
	if f := r.Filter; f != nil {
		if f.Tag != nil || f.ObjectSizeGreaterThan != nil || f.ObjectSizeLessThan != nil {
			return false
		}
		rulePrefix = aws.ToString(f.Prefix)
		if a := f.And; a != nil {
			if len(a.Tags) > 0 || a.ObjectSizeGreaterThan != nil || a.ObjectSizeLessThan != nil {
				return false
			}
			rulePrefix = aws.ToString(a.Prefix)
		}
	}
	return strings.HasPrefix(prefix, rulePrefix)
}

func lifecycleMPUMissing(summary, writers string) ImmutabilityFinding {
	return ImmutabilityFinding{
		Check: "lifecycle-mpu", Severity: SevWarn, Summary: summary,
		Detail:      "the agent does not clean up failed multipart uploads (CleanupOnFailure is off), so incomplete uploads accrue storage cost indefinitely",
		Remediation: fmt.Sprintf("add a lifecycle rule with AbortIncompleteMultipartUpload (e.g. 7 days) covering %s, with no tag or size filter; ghostship init's bucket-lifecycle.json is one: cargoship lifecycle --bucket BUCKET --import bucket-lifecycle.json", writers),
	}
}

// unknownFinding is the graceful-degrade result for a check that couldn't complete —
// AccessDenied (missing read permission) or any other API error.
func unknownFinding(check, action string, err error) ImmutabilityFinding {
	if apiErrCode(err) == "AccessDenied" {
		return ImmutabilityFinding{
			Check: check, Severity: SevUnknown, Summary: "unknown (access denied)",
			Detail:      fmt.Sprintf("%s was denied, so this posture could not be determined", action),
			Remediation: fmt.Sprintf("grant read access for %s to the auditing principal", action),
		}
	}
	return ImmutabilityFinding{
		Check: check, Severity: SevUnknown, Summary: "unknown",
		Detail: fmt.Sprintf("%s failed: %v", action, err),
	}
}

func apiErrCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}
