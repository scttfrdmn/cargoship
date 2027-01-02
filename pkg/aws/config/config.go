// Package config provides AWS configuration management for CargoShip
package config

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
)

// AWSConfig holds CargoShip-specific AWS configuration
type AWSConfig struct {
	// AWS Profile to use
	Profile string `yaml:"profile" json:"profile"`

	// AWS Region
	Region string `yaml:"region" json:"region"`

	// S3 Configuration
	S3 S3Config `yaml:"s3" json:"s3"`

	// Cost Control Configuration
	CostControl CostControlConfig `yaml:"cost_control" json:"cost_control"`
}

// S3Config holds S3-specific configuration
type S3Config struct {
	// Default bucket for uploads
	Bucket string `yaml:"bucket" json:"bucket"`

	// Default storage class
	StorageClass StorageClass `yaml:"storage_class" json:"storage_class"`

	// Multipart upload threshold (default: 100MB)
	MultipartThreshold int64 `yaml:"multipart_threshold" json:"multipart_threshold"`

	// Multipart chunk size (default: 10MB)
	MultipartChunkSize int64 `yaml:"multipart_chunk_size" json:"multipart_chunk_size"`

	// Upload concurrency (default: 8)
	Concurrency int `yaml:"concurrency" json:"concurrency"`

	// KMS Key ID for encryption
	KMSKeyID string `yaml:"kms_key_id" json:"kms_key_id"`

	// Enable transfer acceleration
	UseTransferAcceleration bool `yaml:"use_transfer_acceleration" json:"use_transfer_acceleration"`

	// HTTP transport configuration for network tuning (optional)
	HTTPTransport *HTTPTransportConfig `yaml:"http_transport,omitempty" json:"http_transport,omitempty"`
}

// GlobalBudget is a persisted organization/team-wide budget ceiling (#246
// Phase B PR2). It is distinct from a per-project ProjectBudget and from the
// legacy BudgetPeriods system: it caps aggregate spend/volume across ALL
// projects and is enforced as a ceiling in addition to any per-project cap.
// All fields are optional; a zero MaxBudget/MaxVolumeGB means "unlimited" for
// that dimension.
type GlobalBudget struct {
	// MaxBudget is the aggregate cost ceiling in USD across all projects
	// (0 = unlimited).
	MaxBudget float64 `yaml:"max_budget,omitempty" json:"max_budget,omitempty"`

	// MaxVolumeGB is the aggregate volume ceiling in GB across all projects
	// (0 = unlimited).
	MaxVolumeGB float64 `yaml:"max_volume_gb,omitempty" json:"max_volume_gb,omitempty"`

	// AlertThreshold is the cost alert fraction (0.0-1.0).
	AlertThreshold float64 `yaml:"alert_threshold,omitempty" json:"alert_threshold,omitempty"`

	// VolumeAlertThreshold is the volume alert fraction (0.0-1.0).
	VolumeAlertThreshold float64 `yaml:"volume_alert_threshold,omitempty" json:"volume_alert_threshold,omitempty"`

	// Description is an optional label (e.g. a grant or team name).
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
}

// CostControlConfig holds cost management settings
type CostControlConfig struct {
	// DEPRECATED: Maximum monthly budget (USD) - Use BudgetPeriods instead for flexible periods
	// Kept for backward compatibility. If set, creates a default monthly budget period.
	// 0 (the default) means no monthly budget: nothing is enforced (#988).
	MaxMonthlyBudget float64 `yaml:"max_monthly_budget,omitempty" json:"max_monthly_budget,omitempty"`

	// DEPRECATED: Alert threshold (0.0-1.0, percentage of budget) - Use BudgetPeriods instead
	// Kept for backward compatibility. Applied to default monthly budget if BudgetPeriods not set.
	AlertThreshold float64 `yaml:"alert_threshold,omitempty" json:"alert_threshold,omitempty"`

	// Budget periods with flexible time ranges (daily, weekly, monthly, quarterly, yearly, custom, fiscal_year, grant)
	// If not set, falls back to MaxMonthlyBudget for backward compatibility
	BudgetPeriods []BudgetPeriod `yaml:"budget_periods,omitempty" json:"budget_periods,omitempty"`

	// Active budget period index (defaults to 0 if multiple periods defined)
	ActiveBudgetPeriodIndex int `yaml:"active_budget_period_index,omitempty" json:"active_budget_period_index,omitempty"`

	// Project-specific budgets (keyed by project ID / manifest upload ID)
	// If not set, projects use the global budget period
	ProjectBudgets map[string]ProjectBudget `yaml:"project_budgets,omitempty" json:"project_budgets,omitempty"`

	// GlobalBudget is the persisted org/team-wide budget ceiling (#246 Phase B
	// PR2), enforced across all projects in addition to any per-project cap.
	// Nil means no global budget is set.
	GlobalBudget *GlobalBudget `yaml:"global_budget,omitempty" json:"global_budget,omitempty"`

	// UploadHistoryLocation opts into a durable, append-only per-upload outcome
	// history (#261) — the training corpus for future optimization analysis.
	// Empty (default) means OFF: no telemetry is written. "1"/"true" enables it
	// at the local default (~/.cargoship/upload_history.json); any other value
	// is an explicit file path. Overridden by the CARGOSHIP_UPLOAD_HISTORY env
	// var. Metadata only — no file content, names, or paths are recorded.
	UploadHistoryLocation string `yaml:"upload_history_location,omitempty" json:"upload_history_location,omitempty"`

	// Enable automatic cost optimization
	AutoOptimize bool `yaml:"auto_optimize" json:"auto_optimize"`

	// Require approval for uploads over this amount
	RequireApprovalOver float64 `yaml:"require_approval_over" json:"require_approval_over"`

	// RequireLivePricing is cost_control.require_live_pricing (default off): the
	// budget gate refuses to enforce a cost budget on a price from CargoShip's
	// fallback table, and refuses the upload instead (#1391).
	RequireLivePricing bool `yaml:"require_live_pricing,omitempty" json:"require_live_pricing,omitempty"`

	// Pricing configuration
	Pricing PricingConfig `yaml:"pricing" json:"pricing"`

	// Cost reporting settings
	Reporting CostReportingConfig `yaml:"reporting" json:"reporting"`
}

// BudgetPeriodType represents the type of budget period
type BudgetPeriodType string

const (
	// BudgetPeriodDaily represents a daily budget period
	BudgetPeriodDaily BudgetPeriodType = "daily"

	// BudgetPeriodWeekly represents a weekly budget period
	BudgetPeriodWeekly BudgetPeriodType = "weekly"

	// BudgetPeriodMonthly represents a monthly budget period (calendar month)
	BudgetPeriodMonthly BudgetPeriodType = "monthly"

	// BudgetPeriodQuarterly represents a quarterly budget period (3 calendar months)
	BudgetPeriodQuarterly BudgetPeriodType = "quarterly"

	// BudgetPeriodYearly represents a yearly budget period (calendar year)
	BudgetPeriodYearly BudgetPeriodType = "yearly"

	// BudgetPeriodCustom represents a custom date range budget period
	BudgetPeriodCustom BudgetPeriodType = "custom"

	// BudgetPeriodFiscalYear represents a fiscal year budget period (non-calendar year)
	BudgetPeriodFiscalYear BudgetPeriodType = "fiscal_year"

	// BudgetPeriodGrant represents a grant period budget (multi-year with rollover)
	BudgetPeriodGrant BudgetPeriodType = "grant"
)

// BudgetPeriod represents a flexible budget period with custom date ranges
type BudgetPeriod struct {
	// Type of budget period (daily, weekly, monthly, etc.)
	Type BudgetPeriodType `yaml:"type" json:"type"`

	// Start date of the budget period (required for custom, fiscal_year, grant types)
	StartDate *time.Time `yaml:"start_date,omitempty" json:"start_date,omitempty"`

	// End date of the budget period (required for custom, grant types)
	EndDate *time.Time `yaml:"end_date,omitempty" json:"end_date,omitempty"`

	// Fiscal year start month (1-12, required for fiscal_year type)
	// Example: 10 for October (fiscal year starting October 1)
	FiscalYearStartMonth int `yaml:"fiscal_year_start_month,omitempty" json:"fiscal_year_start_month,omitempty"`

	// Grant name or identifier (optional, for tracking grant budgets)
	GrantName string `yaml:"grant_name,omitempty" json:"grant_name,omitempty"`

	// Enable budget rollover (for grant periods that allow unspent funds to carry over)
	EnableRollover bool `yaml:"enable_rollover,omitempty" json:"enable_rollover,omitempty"`

	// Maximum budget amount for this period
	MaxBudget float64 `yaml:"max_budget" json:"max_budget"`

	// Maximum volume quota in GB (0 = unlimited)
	MaxVolumeGB float64 `yaml:"max_volume_gb,omitempty" json:"max_volume_gb,omitempty"`

	// Alert threshold (0.0-1.0, percentage of budget)
	AlertThreshold float64 `yaml:"alert_threshold" json:"alert_threshold"`

	// Volume alert threshold (0.0-1.0, a fraction of MaxVolumeGB). A volume
	// threshold alert is sent once the volume recorded in the period is past
	// it. 0 is no threshold alert; going over MaxVolumeGB still alerts, and
	// so does a projection past it at the period's end. It has no fallback:
	// AlertThreshold doesn't take its place.
	VolumeAlertThreshold float64 `yaml:"volume_alert_threshold,omitempty" json:"volume_alert_threshold,omitempty"`
}

// ProjectBudget represents a budget for a specific project (manifest upload ID)
type ProjectBudget struct {
	// Project ID (manifest upload ID, e.g., "20251206-abc123")
	ProjectID string `yaml:"project_id" json:"project_id"`

	// Budget period (references a BudgetPeriod by type, or uses custom dates)
	// If not set, inherits from the global active budget period
	BudgetPeriod *BudgetPeriod `yaml:"budget_period,omitempty" json:"budget_period,omitempty"`

	// Maximum budget for this project
	MaxBudget float64 `yaml:"max_budget" json:"max_budget"`

	// Maximum volume quota in GB (0 = unlimited)
	MaxVolumeGB float64 `yaml:"max_volume_gb,omitempty" json:"max_volume_gb,omitempty"`

	// Alert threshold (0.0-1.0, percentage of budget)
	// If not set, uses budget period's alert threshold
	AlertThreshold float64 `yaml:"alert_threshold,omitempty" json:"alert_threshold,omitempty"`

	// Volume alert threshold (0.0-1.0, a fraction of MaxVolumeGB). A volume
	// threshold alert is sent once the volume used is past it. 0 is no
	// threshold alert; going over MaxVolumeGB still alerts. It has no
	// fallback: neither AlertThreshold nor a budget period's threshold
	// takes its place.
	VolumeAlertThreshold float64 `yaml:"volume_alert_threshold,omitempty" json:"volume_alert_threshold,omitempty"`

	// Description of the project (optional)
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
}

// StorageClass represents S3 storage classes
type StorageClass string

const (
	StorageClassStandard           StorageClass = "STANDARD"
	StorageClassStandardIA         StorageClass = "STANDARD_IA"
	StorageClassOneZoneIA          StorageClass = "ONEZONE_IA"
	StorageClassIntelligentTiering StorageClass = "INTELLIGENT_TIERING"
	StorageClassGlacier            StorageClass = "GLACIER"
	StorageClassGlacierIR          StorageClass = "GLACIER_IR" // Glacier Instant Retrieval: no restore step (#995)
	StorageClassDeepArchive        StorageClass = "DEEP_ARCHIVE"
)

// PricingConfig holds how CargoShip prices. Discounts and PriceOverrides are
// the user's contract pricing, cost_control.pricing in the config file
// (#1391): they apply on top of AWS's list prices, which come from the Price
// List API when it answers, so a discount never goes stale with them.
type PricingConfig struct {
	// Use AWS Pricing API for current rates
	UseAWSPricingAPI bool `yaml:"use_aws_pricing_api" json:"use_aws_pricing_api"`

	// Discounts are percentage discounts off list prices: an EDP across the
	// account, or a PPA on some storage classes or parts of the bill. They
	// apply one after another, in the order listed.
	Discounts []Discount `yaml:"discounts,omitempty" json:"discounts,omitempty"`

	// PriceOverrides are fixed negotiated rates, per storage class, that
	// replace the list price of that class's part of the bill. An override is
	// taken as already net: no discount applies on top of it.
	PriceOverrides map[StorageClass]PriceOverride `yaml:"price_overrides,omitempty" json:"price_overrides,omitempty"`

	// EgressWaiver is a data-egress waiver the account is covered by, such as
	// AWS's Global Data Egress Waiver for research and education (#1391). It
	// takes its percent off internet egress, after any egress discount. nil is
	// none.
	EgressWaiver *EgressWaiver `yaml:"egress_waiver,omitempty" json:"egress_waiver,omitempty"`

	// Currency for cost calculations (default: USD)
	Currency string `yaml:"currency" json:"currency"`

	// AWS Pricing API cache duration (default: 24h)
	PricingCacheDuration string `yaml:"pricing_cache_duration" json:"pricing_cache_duration"`
}

// The parts of the bill a discount can name (Discount.Components): the
// components pricingfallback names prices by.
const (
	PriceComponentStorage    = "storage"
	PriceComponentRequests   = "requests"
	PriceComponentRetrieval  = "retrieval"
	PriceComponentEgress     = "egress"
	PriceComponentMonitoring = "monitoring"
)

// PriceComponents returns every component a discount can name, in a fixed
// order.
func PriceComponents() []string {
	return []string{PriceComponentStorage, PriceComponentRequests, PriceComponentRetrieval, PriceComponentEgress, PriceComponentMonitoring}
}

// Discount is one percentage discount off list prices (#1391).
type Discount struct {
	// Name identifies the discount in estimates and in each recorded cost
	// record: "EDP", "PPA glacier".
	Name string `yaml:"name" json:"name"`

	// Percent is the discount, in [0, 100): 10 takes 10% off.
	Percent float64 `yaml:"percent" json:"percent"`

	// StorageClasses limits the discount to the prices of these classes; empty
	// means every class. Internet egress has no storage class, so a discount
	// that names classes never applies to it.
	StorageClasses []StorageClass `yaml:"storage_classes,omitempty" json:"storage_classes,omitempty"`

	// Components limits the discount to these parts of the bill
	// (PriceComponents); empty means all of them.
	Components []string `yaml:"components,omitempty" json:"components,omitempty"`
}

// AppliesTo reports whether d discounts class's component price. class is ""
// for internet egress, which has none.
func (d Discount) AppliesTo(class StorageClass, component string) bool {
	if len(d.Components) > 0 && !slices.Contains(d.Components, component) {
		return false
	}
	if len(d.StorageClasses) == 0 {
		return true
	}
	return class != "" && slices.Contains(d.StorageClasses, class)
}

// PriceOverride is a storage class's fixed negotiated rates (#1391). A nil
// rate isn't overridden: it is the list price, after any discounts.
type PriceOverride struct {
	// StoragePerGBMonth is USD per GB-month of storage.
	StoragePerGBMonth *float64 `yaml:"storage_per_gb_month,omitempty" json:"storage_per_gb_month,omitempty"`
	// PutPer1000 is USD per 1,000 PUT, COPY, POST and LIST requests.
	PutPer1000 *float64 `yaml:"put_per_1000,omitempty" json:"put_per_1000,omitempty"`
	// GetPer1000 is USD per 1,000 GET and SELECT requests.
	GetPer1000 *float64 `yaml:"get_per_1000,omitempty" json:"get_per_1000,omitempty"`
	// RetrievalPerGB is USD per GB restored from an archive class, every tier.
	RetrievalPerGB *float64 `yaml:"retrieval_per_gb,omitempty" json:"retrieval_per_gb,omitempty"`
	// MonitoringPer1000Objects is USD per 1,000 monitored objects a month
	// (INTELLIGENT_TIERING).
	MonitoringPer1000Objects *float64 `yaml:"monitoring_per_1000_objects,omitempty" json:"monitoring_per_1000_objects,omitempty"`
}

// The keys of a price override, as the config file spells them.
const (
	OverrideStoragePerGBMonth        = "storage_per_gb_month"
	OverridePutPer1000               = "put_per_1000"
	OverrideGetPer1000               = "get_per_1000"
	OverrideRetrievalPerGB           = "retrieval_per_gb"
	OverrideMonitoringPer1000Objects = "monitoring_per_1000_objects"
)

// PriceOverrideKeys returns the keys of a price override, in a fixed order.
func PriceOverrideKeys() []string {
	return []string{OverrideStoragePerGBMonth, OverridePutPer1000, OverrideGetPer1000, OverrideRetrievalPerGB, OverrideMonitoringPer1000Objects}
}

// field returns the rate key names, or nil for an unknown key.
func (o *PriceOverride) field(key string) **float64 {
	switch key {
	case OverrideStoragePerGBMonth:
		return &o.StoragePerGBMonth
	case OverridePutPer1000:
		return &o.PutPer1000
	case OverrideGetPer1000:
		return &o.GetPer1000
	case OverrideRetrievalPerGB:
		return &o.RetrievalPerGB
	case OverrideMonitoringPer1000Objects:
		return &o.MonitoringPer1000Objects
	}
	return nil
}

// Rate returns the override for key (one of PriceOverrideKeys) and whether it
// is set.
func (o PriceOverride) Rate(key string) (float64, bool) {
	f := o.field(key)
	if f == nil || *f == nil {
		return 0, false
	}
	return **f, true
}

// SetRate sets the override for key (one of PriceOverrideKeys); it reports
// false for any other key.
func (o *PriceOverride) SetRate(key string, rate float64) bool {
	f := o.field(key)
	if f == nil {
		return false
	}
	*f = &rate
	return true
}

// HasContract reports whether p holds any contract pricing: a discount, a
// price override or an egress waiver.
func (p PricingConfig) HasContract() bool {
	return len(p.Discounts) > 0 || len(p.PriceOverrides) > 0 || p.EgressWaiver.Active()
}

// The egress waiver programs (EgressWaiver.Program).
const (
	// EgressWaiverNone is no waiver.
	EgressWaiverNone = "none"
	// EgressWaiverGDEW is AWS's Global Data Egress Waiver for research and
	// education. AWS applies it at the master payer (management) account, as
	// a credit on the next month's bill, and may not allocate it back to the
	// account. CargoShip can't check eligibility or the cap: the setting is
	// the user's word that the account is covered.
	EgressWaiverGDEW = "gdew"
)

// EgressWaiver is cost_control.pricing.egress_waiver (#1391).
type EgressWaiver struct {
	// Program is EgressWaiverNone or EgressWaiverGDEW.
	Program string `yaml:"program" json:"program"`
	// Percent is the share of internet egress waived, 0 to 100. nil is 100:
	// a covered account's egress is waived in full. Set it lower when the
	// payer passes on only part of the credit.
	Percent *float64 `yaml:"percent,omitempty" json:"percent,omitempty"`
}

// Active reports whether w waives anything: a program other than none.
func (w *EgressWaiver) Active() bool {
	return w != nil && w.Program != "" && w.Program != EgressWaiverNone
}

// WaivedPercent is the share of internet egress w waives: 0 when it isn't
// Active, its Percent, else 100.
func (w *EgressWaiver) WaivedPercent() float64 {
	switch {
	case !w.Active():
		return 0
	case w.Percent != nil:
		return *w.Percent
	default:
		return 100
	}
}

// pricingKey is the config-file path of cost_control.pricing, for error
// messages.
const pricingKey = "cost_control.pricing"

// Validate checks the contract pricing (#1391). Each discount needs a name no
// other discount has and a percent in [0, 100); its storage classes and
// components must be known, and a discount that names storage classes can't
// name egress, which has none. Each price override must be for a known class,
// with no negative rate. An error names the key, as cost_control.pricing.….
func (p PricingConfig) Validate() error {
	names := map[string]bool{}
	for i, d := range p.Discounts {
		at := fmt.Sprintf("%s.discounts[%d]", pricingKey, i)
		if strings.TrimSpace(d.Name) == "" {
			return fmt.Errorf("%s needs a name", at)
		}
		if names[d.Name] {
			return fmt.Errorf("%s: two discounts are named %q; each needs its own name, which estimates and cost records show", at, d.Name)
		}
		names[d.Name] = true
		if !(d.Percent >= 0 && d.Percent < 100) { // also refuses NaN
			return fmt.Errorf("%s (%s): percent must be at least 0 and below 100, not %v", at, d.Name, d.Percent)
		}
		for _, c := range d.StorageClasses {
			if !IsValidStorageClass(c) {
				return fmt.Errorf("%s (%s): unknown storage class %q", at, d.Name, c)
			}
		}
		for _, c := range d.Components {
			if !slices.Contains(PriceComponents(), c) {
				return fmt.Errorf("%s (%s): unknown component %q (one of: %s)", at, d.Name, c, strings.Join(PriceComponents(), ", "))
			}
			if c == PriceComponentEgress && len(d.StorageClasses) > 0 {
				return fmt.Errorf("%s (%s): egress has no storage class, so a discount with storage_classes never applies to it; "+
					"give egress a discount of its own, without storage_classes", at, d.Name)
			}
		}
	}
	if w := p.EgressWaiver; w != nil {
		at := pricingKey + ".egress_waiver"
		if w.Program != EgressWaiverNone && w.Program != EgressWaiverGDEW {
			return fmt.Errorf("%s.program must be %s or %s, not %q", at, EgressWaiverGDEW, EgressWaiverNone, w.Program)
		}
		if w.Percent != nil && !(*w.Percent >= 0 && *w.Percent <= 100) { // also refuses NaN
			return fmt.Errorf("%s.percent must be from 0 to 100, not %v", at, *w.Percent)
		}
	}
	for class, o := range p.PriceOverrides {
		at := fmt.Sprintf("%s.price_overrides.%s", pricingKey, class)
		if !IsValidStorageClass(class) {
			return fmt.Errorf("%s: unknown storage class %q", at, class)
		}
		for _, k := range PriceOverrideKeys() {
			if r, ok := o.Rate(k); ok && !(r >= 0 && !math.IsInf(r, 1)) {
				return fmt.Errorf("%s.%s must be a price of 0 or more, not %v", at, k, r)
			}
		}
	}
	return nil
}

// CostReportingConfig holds cost reporting settings
type CostReportingConfig struct {
	// Enable cost reporting
	Enabled bool `yaml:"enabled" json:"enabled"`

	// Report frequency (daily, weekly, monthly)
	Frequency string `yaml:"frequency" json:"frequency"`

	// Email recipients for cost reports
	EmailRecipients []string `yaml:"email_recipients" json:"email_recipients"`

	// Include detailed breakdowns
	DetailedBreakdown bool `yaml:"detailed_breakdown" json:"detailed_breakdown"`

	// Export format (json, csv, pdf)
	ExportFormat string `yaml:"export_format" json:"export_format"`

	// S3 bucket for report storage
	ReportBucket string `yaml:"report_bucket" json:"report_bucket"`
}

// DefaultAWSConfig returns a sensible default configuration
func DefaultAWSConfig() *AWSConfig {
	return &AWSConfig{
		Region: "us-east-1",
		S3: S3Config{
			StorageClass:       StorageClassIntelligentTiering,
			MultipartThreshold: 100 * 1024 * 1024, // 100MB
			MultipartChunkSize: 10 * 1024 * 1024,  // 10MB
			Concurrency:        8,
		},
		CostControl: CostControlConfig{
			// No monthly budget by default: an unset budget is unlimited, so an
			// upload is never refused unless the user set a cap (#988).
			MaxMonthlyBudget:    0,
			AlertThreshold:      0.8,
			AutoOptimize:        true,
			RequireApprovalOver: 500.0,
			Pricing: PricingConfig{
				UseAWSPricingAPI:     true,
				Currency:             "USD",
				PricingCacheDuration: "24h",
			},
			Reporting: CostReportingConfig{
				Enabled:           false,
				Frequency:         "monthly",
				DetailedBreakdown: true,
				ExportFormat:      "json",
			},
		},
	}
}

// Validate checks the configuration for required fields and valid values
func (c *AWSConfig) Validate() error {
	if c.Region == "" {
		return fmt.Errorf("AWS region is required")
	}

	if c.S3.Bucket == "" {
		return fmt.Errorf("S3 bucket is required")
	}

	if c.S3.Concurrency < 1 {
		return fmt.Errorf("S3 concurrency must be at least 1")
	}

	if c.S3.MultipartThreshold < 5*1024*1024 {
		return fmt.Errorf("multipart threshold must be at least 5MB")
	}

	if c.S3.UseTransferAcceleration { // #1493
		return ErrTransferAccelerationUnsupported
	}

	if c.CostControl.AlertThreshold < 0 || c.CostControl.AlertThreshold > 1 {
		return fmt.Errorf("alert threshold must be between 0.0 and 1.0")
	}

	return nil
}

// isEmulatorEndpoint checks if the current configuration uses a local AWS emulator.
// Matches any localhost or 127.0.0.1 endpoint regardless of port.
func isEmulatorEndpoint() bool {
	endpointURL := os.Getenv("AWS_ENDPOINT_URL")
	return strings.Contains(endpointURL, "localhost:") ||
		strings.Contains(endpointURL, "127.0.0.1:")
}

// ErrLocalstackEndpoint is CheckEndpointEnv's refusal, as errors.Is finds it.
var ErrLocalstackEndpoint = errors.New("LOCALSTACK_ENDPOINT is set without AWS_ENDPOINT_URL")

// CheckEndpointEnv refuses LOCALSTACK_ENDPOINT set without AWS_ENDPOINT_URL
// (#3171). LoadAWSConfig took it for the endpoint then, and no longer reads
// it: ignored, every request would go to AWS rather than to the endpoint it
// names. The loaders check it before they load anything, so a run that sets
// it makes no request.
func CheckEndpointEnv() error {
	if os.Getenv("LOCALSTACK_ENDPOINT") == "" || os.Getenv("AWS_ENDPOINT_URL") != "" {
		return nil
	}
	return fmt.Errorf("%w, and CargoShip no longer reads it (#3171), so every request would go to AWS rather than "+
		"to that endpoint: set AWS_ENDPOINT_URL to it instead, or unset LOCALSTACK_ENDPOINT", ErrLocalstackEndpoint)
}

// LoadAWSConfig loads AWS configuration with CargoShip defaults. It refuses
// LOCALSTACK_ENDPOINT set alone (CheckEndpointEnv).
func LoadAWSConfig(ctx context.Context, profile, region string) (aws.Config, error) {
	if err := CheckEndpointEnv(); err != nil {
		return aws.Config{}, err
	}
	var opts []func(*awsconfig.LoadOptions) error

	if profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(profile))
	}

	if region != "" {
		opts = append(opts, awsconfig.WithRegion(region))
	}

	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		if profile != "" {
			return cfg, fmt.Errorf("failed to load AWS config with profile '%s' and region '%s': %w", profile, region, err)
		}
		return cfg, fmt.Errorf("failed to load AWS config for region '%s': %w", region, err)
	}

	// Configure for local emulator compatibility if detected
	if isEmulatorEndpoint() {
		// Point the SDK at the local emulator endpoint
		cfg.BaseEndpoint = aws.String(getEmulatorEndpoint())

		// Note: S3 UsePathStyle must be configured on the S3 client options.
		// See: IsEmulatorConfig().
	}

	return cfg, nil
}

// getEmulatorEndpoint returns the local AWS emulator endpoint URL:
// AWS_ENDPOINT_URL. #3171: LOCALSTACK_ENDPOINT, which it fell back to, is no
// longer read; set alone, it is refused (CheckEndpointEnv).
func getEmulatorEndpoint() string {
	endpointURL := os.Getenv("AWS_ENDPOINT_URL")
	if endpointURL == "" {
		endpointURL = "http://localhost:4566" // default (docker-compose Substrate)
	}
	return endpointURL
}

// IsEmulatorConfig returns true if the current configuration is using a local AWS emulator
// (Substrate, LocalStack, or any other emulator reachable on localhost).
func IsEmulatorConfig() bool {
	return isEmulatorEndpoint()
}

// GetPeriodBounds returns the start and end dates for the budget period
// relative to the given reference time (usually time.Now())
func (bp *BudgetPeriod) GetPeriodBounds(referenceTime time.Time) (start time.Time, end time.Time, err error) {
	switch bp.Type {
	case BudgetPeriodDaily:
		start = time.Date(referenceTime.Year(), referenceTime.Month(), referenceTime.Day(), 0, 0, 0, 0, referenceTime.Location())
		end = start.AddDate(0, 0, 1).Add(-time.Nanosecond)

	case BudgetPeriodWeekly:
		// Start on Sunday of the current week
		weekday := int(referenceTime.Weekday())
		start = time.Date(referenceTime.Year(), referenceTime.Month(), referenceTime.Day()-weekday, 0, 0, 0, 0, referenceTime.Location())
		end = start.AddDate(0, 0, 7).Add(-time.Nanosecond)

	case BudgetPeriodMonthly:
		// Start on first day of current month
		start = time.Date(referenceTime.Year(), referenceTime.Month(), 1, 0, 0, 0, 0, referenceTime.Location())
		end = start.AddDate(0, 1, 0).Add(-time.Nanosecond)

	case BudgetPeriodQuarterly:
		// Calculate quarter (Q1: Jan-Mar, Q2: Apr-Jun, Q3: Jul-Sep, Q4: Oct-Dec)
		month := int(referenceTime.Month())
		quarterStartMonth := ((month-1)/3)*3 + 1
		start = time.Date(referenceTime.Year(), time.Month(quarterStartMonth), 1, 0, 0, 0, 0, referenceTime.Location())
		end = start.AddDate(0, 3, 0).Add(-time.Nanosecond)

	case BudgetPeriodYearly:
		// Calendar year
		start = time.Date(referenceTime.Year(), 1, 1, 0, 0, 0, 0, referenceTime.Location())
		end = start.AddDate(1, 0, 0).Add(-time.Nanosecond)

	case BudgetPeriodFiscalYear:
		if bp.FiscalYearStartMonth < 1 || bp.FiscalYearStartMonth > 12 {
			return time.Time{}, time.Time{}, fmt.Errorf("fiscal_year_start_month must be between 1 and 12")
		}

		// Determine fiscal year start based on reference time
		fiscalStartMonth := time.Month(bp.FiscalYearStartMonth)
		if referenceTime.Month() < fiscalStartMonth {
			// Current fiscal year started last calendar year
			start = time.Date(referenceTime.Year()-1, fiscalStartMonth, 1, 0, 0, 0, 0, referenceTime.Location())
		} else {
			// Current fiscal year started this calendar year
			start = time.Date(referenceTime.Year(), fiscalStartMonth, 1, 0, 0, 0, 0, referenceTime.Location())
		}
		end = start.AddDate(1, 0, 0).Add(-time.Nanosecond)

	case BudgetPeriodCustom:
		if bp.StartDate == nil || bp.EndDate == nil {
			return time.Time{}, time.Time{}, fmt.Errorf("custom budget period requires both start_date and end_date")
		}
		start = *bp.StartDate
		end = *bp.EndDate

	case BudgetPeriodGrant:
		if bp.StartDate == nil || bp.EndDate == nil {
			return time.Time{}, time.Time{}, fmt.Errorf("grant budget period requires both start_date and end_date")
		}
		start = *bp.StartDate
		end = *bp.EndDate

	default:
		return time.Time{}, time.Time{}, fmt.Errorf("unknown budget period type: %s", bp.Type)
	}

	return start, end, nil
}

// CalendarDaysBetween returns the number of calendar days from from's date to
// to's date, reading to in from's location: 0 on the same date, 1 on the next,
// negative when to is earlier. It counts dates, as stepping with AddDate does,
// not 24-hour steps: a day that a DST change makes 23 or 25 hours long is still
// one day (#1247).
func CalendarDaysBetween(from, to time.Time) int {
	fy, fm, fd := from.Date()
	ty, tm, td := to.In(from.Location()).Date()
	// UTC has no DST, so its midnights are exactly 24 hours apart.
	a := time.Date(fy, fm, fd, 0, 0, 0, 0, time.UTC)
	b := time.Date(ty, tm, td, 0, 0, 0, 0, time.UTC)
	return int(b.Sub(a) / (24 * time.Hour))
}

// GetDaysElapsed returns the number of calendar days elapsed in the current
// budget period: 0 on its first day, reported as at least 1 so it can divide.
func (bp *BudgetPeriod) GetDaysElapsed(referenceTime time.Time) (int, error) {
	start, _, err := bp.GetPeriodBounds(referenceTime)
	if err != nil {
		return 0, err
	}

	days := CalendarDaysBetween(start, referenceTime)

	// Always return at least 1 day to avoid division by zero
	if days < 1 {
		days = 1
	}

	return days, nil
}

// GetDaysRemaining returns the number of calendar days left in the current
// budget period after the reference date: 0 on its last day.
func (bp *BudgetPeriod) GetDaysRemaining(referenceTime time.Time) (int, error) {
	_, end, err := bp.GetPeriodBounds(referenceTime)
	if err != nil {
		return 0, err
	}

	days := CalendarDaysBetween(referenceTime, end)

	// Return 0 if period has ended
	if days < 0 {
		days = 0
	}

	return days, nil
}

// GetTotalDays returns the number of calendar days in the current budget
// period, its first and last days included. It used to divide the period's
// duration by 24 hours, which DST and float rounding pushed a day over:
// November 2026 (DST ends on the 1st) had 31 days, and 2024 had 367 (#1247).
func (bp *BudgetPeriod) GetTotalDays(referenceTime time.Time) (int, error) {
	start, end, err := bp.GetPeriodBounds(referenceTime)
	if err != nil {
		return 0, err
	}

	return CalendarDaysBetween(start, end) + 1, nil
}

// CalculateBurnRate calculates the daily burn rate for the current budget period
// Returns daily burn rate in the same currency as maxBudget
func (bp *BudgetPeriod) CalculateBurnRate(currentSpend float64, referenceTime time.Time) (float64, error) {
	daysElapsed, err := bp.GetDaysElapsed(referenceTime)
	if err != nil {
		return 0, err
	}

	if daysElapsed == 0 {
		return 0, fmt.Errorf("cannot calculate burn rate: no days elapsed")
	}

	return currentSpend / float64(daysElapsed), nil
}

// ProjectEndOfPeriodSpend projects the total spending at the end of the budget period
// based on current burn rate
func (bp *BudgetPeriod) ProjectEndOfPeriodSpend(currentSpend float64, referenceTime time.Time) (float64, error) {
	burnRate, err := bp.CalculateBurnRate(currentSpend, referenceTime)
	if err != nil {
		return 0, err
	}

	daysRemaining, err := bp.GetDaysRemaining(referenceTime)
	if err != nil {
		return 0, err
	}

	projectedSpend := currentSpend + (burnRate * float64(daysRemaining))
	return projectedSpend, nil
}

// WillExceedBudget determines if current spending rate will exceed the budget
// Returns true if projected spending exceeds max budget, along with projected amount
func (bp *BudgetPeriod) WillExceedBudget(currentSpend float64, referenceTime time.Time) (bool, float64, error) {
	projectedSpend, err := bp.ProjectEndOfPeriodSpend(currentSpend, referenceTime)
	if err != nil {
		return false, 0, err
	}

	willExceed := ProjectionExceeds(projectedSpend, bp.MaxBudget)
	return willExceed, projectedSpend, nil
}

// ProjectionExceeds says projected, a projection worked in floating point,
// is over limit by more than its last bits: a billionth of limit, but never
// a millionth of a dollar or GB (#2556's review). A projection is a rate
// times the days ahead added to the total so far, and Go may fuse that
// multiplication into the sum, so a projection of exactly the limit, $0.10
// over 5 days carried 30 days on against $0.70, read 0.70000000000000007 on
// arm64, and others read over it on amd64.
func ProjectionExceeds(projected, limit float64) bool {
	return projected-limit > math.Min(1e-9*math.Max(1, math.Abs(limit)), 1e-6)
}

// GetBudgetStatus returns comprehensive status information for the budget period
func (bp *BudgetPeriod) GetBudgetStatus(currentSpend float64, referenceTime time.Time) (map[string]interface{}, error) {
	start, end, err := bp.GetPeriodBounds(referenceTime)
	if err != nil {
		return nil, err
	}

	daysElapsed, err := bp.GetDaysElapsed(referenceTime)
	if err != nil {
		return nil, err
	}

	daysRemaining, err := bp.GetDaysRemaining(referenceTime)
	if err != nil {
		return nil, err
	}

	totalDays, err := bp.GetTotalDays(referenceTime)
	if err != nil {
		return nil, err
	}

	burnRate, err := bp.CalculateBurnRate(currentSpend, referenceTime)
	if err != nil {
		return nil, err
	}

	projectedSpend, err := bp.ProjectEndOfPeriodSpend(currentSpend, referenceTime)
	if err != nil {
		return nil, err
	}

	willExceed, _, err := bp.WillExceedBudget(currentSpend, referenceTime)
	if err != nil {
		return nil, err
	}

	budgetUsed := currentSpend / bp.MaxBudget
	remaining := bp.MaxBudget - currentSpend

	// Calculate target daily rate to stay within budget
	targetDailyRate := 0.0
	if daysRemaining > 0 {
		targetDailyRate = remaining / float64(daysRemaining)
	}

	status := map[string]interface{}{
		// Period information
		"period_type":    bp.Type,
		"period_start":   start.Format("2006-01-02"),
		"period_end":     end.Format("2006-01-02"),
		"days_elapsed":   daysElapsed,
		"days_remaining": daysRemaining,
		"total_days":     totalDays,

		// Budget information
		"max_budget":       bp.MaxBudget,
		"current_spend":    currentSpend,
		"budget_used":      budgetUsed,
		"budget_remaining": remaining,
		"alert_threshold":  bp.AlertThreshold,

		// Burn rate and projections
		"daily_burn_rate":     burnRate,
		"projected_eop_spend": projectedSpend,
		"will_exceed_budget":  willExceed,
		"target_daily_rate":   targetDailyRate,

		// Status flags
		"over_budget":     budgetUsed > 1.0,
		"alert_triggered": budgetUsed > bp.AlertThreshold,

		// Grant-specific information
		"grant_name":      bp.GrantName,
		"enable_rollover": bp.EnableRollover,
	}

	// Add overage/savings information
	if willExceed {
		overage := projectedSpend - bp.MaxBudget
		status["projected_overage"] = overage
		status["projected_overage_percent"] = (overage / bp.MaxBudget) * 100
	} else {
		savings := bp.MaxBudget - projectedSpend
		status["projected_savings"] = savings
		status["projected_savings_percent"] = (savings / bp.MaxBudget) * 100
	}

	return status, nil
}

// Validate validates the budget period configuration
func (bp *BudgetPeriod) Validate() error {
	// Check max budget
	if bp.MaxBudget <= 0 {
		return fmt.Errorf("max_budget must be greater than 0")
	}

	// Check alert threshold
	if bp.AlertThreshold < 0 || bp.AlertThreshold > 1 {
		return fmt.Errorf("alert_threshold must be between 0.0 and 1.0")
	}

	// Validate type-specific requirements
	switch bp.Type {
	case BudgetPeriodCustom:
		if bp.StartDate == nil || bp.EndDate == nil {
			return fmt.Errorf("custom budget period requires both start_date and end_date")
		}
		if bp.EndDate.Before(*bp.StartDate) {
			return fmt.Errorf("end_date must be after start_date")
		}

	case BudgetPeriodGrant:
		if bp.StartDate == nil || bp.EndDate == nil {
			return fmt.Errorf("grant budget period requires both start_date and end_date")
		}
		if bp.EndDate.Before(*bp.StartDate) {
			return fmt.Errorf("end_date must be after start_date")
		}
		if bp.GrantName == "" {
			return fmt.Errorf("grant budget period requires grant_name")
		}

	case BudgetPeriodFiscalYear:
		if bp.FiscalYearStartMonth < 1 || bp.FiscalYearStartMonth > 12 {
			return fmt.Errorf("fiscal_year_start_month must be between 1 and 12")
		}

	case BudgetPeriodDaily, BudgetPeriodWeekly, BudgetPeriodMonthly, BudgetPeriodQuarterly, BudgetPeriodYearly:
		// No additional validation needed for these types

	default:
		return fmt.Errorf("unknown budget period type: %s", bp.Type)
	}

	return nil
}

// String returns a human-readable string representation of the budget period
func (bp *BudgetPeriod) String() string {
	switch bp.Type {
	case BudgetPeriodDaily:
		return "Daily Budget"
	case BudgetPeriodWeekly:
		return "Weekly Budget"
	case BudgetPeriodMonthly:
		return "Monthly Budget"
	case BudgetPeriodQuarterly:
		return "Quarterly Budget"
	case BudgetPeriodYearly:
		return "Yearly Budget"
	case BudgetPeriodFiscalYear:
		return fmt.Sprintf("Fiscal Year Budget (starts %s)", time.Month(bp.FiscalYearStartMonth).String())
	case BudgetPeriodCustom:
		if bp.StartDate != nil && bp.EndDate != nil {
			return fmt.Sprintf("Custom Budget (%s to %s)",
				bp.StartDate.Format("2006-01-02"), bp.EndDate.Format("2006-01-02"))
		}
		return "Custom Budget"
	case BudgetPeriodGrant:
		if bp.GrantName != "" {
			return fmt.Sprintf("Grant Budget: %s", bp.GrantName)
		}
		return "Grant Budget"
	default:
		return string(bp.Type)
	}
}
