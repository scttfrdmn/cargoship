// Package lifecycle provides S3 lifecycle policy management for CargoShip
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// S3Client defines the interface for S3 lifecycle operations
type S3Client interface {
	PutBucketLifecycleConfiguration(ctx context.Context, params *s3.PutBucketLifecycleConfigurationInput, optFns ...func(*s3.Options)) (*s3.PutBucketLifecycleConfigurationOutput, error)
	GetBucketLifecycleConfiguration(ctx context.Context, params *s3.GetBucketLifecycleConfigurationInput, optFns ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error)
	DeleteBucketLifecycle(ctx context.Context, params *s3.DeleteBucketLifecycleInput, optFns ...func(*s3.Options)) (*s3.DeleteBucketLifecycleOutput, error)
}

// Manager handles S3 lifecycle policies for automated cost optimization
type Manager struct {
	s3Client S3Client
	bucket   string
	// pricer prices EstimateSavings; nil is the fallback table at list.
	pricer StoragePricer
}

// StoragePricer prices a storage class in USD per GB-month, at list and net
// of the user's contract pricing. costs.Calculator is one: live from the
// Price List where it can be, else the canonical table, saying so (#1443).
type StoragePricer interface {
	StorageRate(ctx context.Context, class config.StorageClass) pricing.Rate
}

// WithPricer makes m's EstimateSavings price storage with p, and returns m.
func (m *Manager) WithPricer(p StoragePricer) *Manager {
	m.pricer = p
	return m
}

// MonitoringPricer prices INTELLIGENT_TIERING's monitoring fee on monitored
// objects, at list and net of the user's contract pricing. costs.Calculator
// is one. A StoragePricer that is one prices EstimateSavingsOf's fee too
// (#2444).
type MonitoringPricer interface {
	MonitoringAmount(class config.StorageClass, monitored int64) pricing.Amount
}

// monitoringAmount is class's monitoring fee on monitored objects a month,
// at list and net: m's pricer's, when it is a MonitoringPricer, else the
// canonical table's at list.
func (m *Manager) monitoringAmount(class config.StorageClass, monitored int64) pricing.Amount {
	if p, ok := m.pricer.(MonitoringPricer); ok {
		return p.MonitoringAmount(class, monitored)
	}
	fee := pricingfallback.MonitoringCostOf(class, monitored)
	return pricing.NewAmount(fee, fee)
}

// storageRate is class's storage price per GB-month, at list and net: m's
// pricer's, else the canonical table's at list (#237).
func (m *Manager) storageRate(ctx context.Context, class config.StorageClass) pricing.Rate {
	if m.pricer != nil {
		return m.pricer.StorageRate(ctx, class)
	}
	p := pricingfallback.StoragePrice(class)
	return pricing.Rate{List: p, Net: p}
}

// NewManager creates a new lifecycle policy manager
func NewManager(s3Client S3Client, bucket string) *Manager {
	return &Manager{
		s3Client: s3Client,
		bucket:   bucket,
	}
}

// PolicyTemplate defines a lifecycle policy template
type PolicyTemplate struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Rules       []LifecycleRule  `json:"rules"`
	Savings     EstimatedSavings `json:"estimated_savings"`
}

// LifecycleRule represents a single lifecycle rule
type LifecycleRule struct {
	ID                     string       `json:"id"`
	Status                 string       `json:"status"` // "Enabled" or "Disabled"
	Filter                 RuleFilter   `json:"filter"`
	Transitions            []Transition `json:"transitions"`
	Expiration             *Expiration  `json:"expiration,omitempty"`
	AbortIncompleteUploads *int         `json:"abort_incomplete_uploads,omitempty"`
	NoncurrentTransitions  []Transition `json:"noncurrent_transitions,omitempty"`
}

// RuleFilter defines which objects the rule applies to
type RuleFilter struct {
	Prefix string            `json:"prefix,omitempty"`
	Tags   map[string]string `json:"tags,omitempty"`
}

// Transition defines a storage class transition
type Transition struct {
	Days         int    `json:"days"`
	StorageClass string `json:"storage_class"`
}

// Expiration defines object expiration settings
type Expiration struct {
	Days int `json:"days"`
}

// EstimatedSavings shows potential cost savings
type EstimatedSavings struct {
	MonthlyPercent float64 `json:"monthly_percent"`
	AnnualUSD      float64 `json:"annual_usd"`
}

// Object tag that marks CargoShip archive data (#993). Lifecycle transitions
// select objects by this tag, never by prefix alone: a manifest
// (<prefix>/uploads/<id>/manifest*.json[.gz]) sits under the same prefix as its
// chunks, and S3 lifecycle filters have no suffix match, so a prefix-only rule
// moved manifests to GLACIER/DEEP_ARCHIVE too and left every upload unreadable
// without a thaw. The uploader sets this tag on chunk objects only.
const (
	// ChunkTagKey is the object tag key CargoShip sets on archive chunks.
	ChunkTagKey = "cargoship-object"
	// ChunkTagValue is the ChunkTagKey value for an archive chunk.
	ChunkTagValue = "chunk"
	// ChunkTagging is the chunk tag in the URL-encoded form the x-amz-tagging
	// header takes (PutObjectInput.Tagging, CreateMultipartUploadInput.Tagging).
	// Every write of a CargoShip data object (packed chunks and direct-mode
	// objects) sets it; manifest writes never do (#1077). The key and value are
	// URL-safe, so no escaping is needed.
	ChunkTagging = ChunkTagKey + "=" + ChunkTagValue
)

// ComplianceRetentionDays is how long the compliance-retention template keeps
// objects before S3 deletes them: 2,555 days, about 7 years.
const ComplianceRetentionDays = 2555

// templateCompliance is the template whose rules delete data.
const templateCompliance = "compliance-retention"

// NormalizePrefix turns an upload prefix (the part after the bucket in
// s3://bucket/prefix) into a lifecycle filter prefix: surrounding slashes are
// trimmed and one trailing "/" is added, so "backup" cannot also match
// "backup2/". An empty prefix means the whole bucket.
func NormalizePrefix(prefix string) string {
	p := strings.Trim(prefix, "/")
	if p == "" {
		return ""
	}
	return p + "/"
}

// dataRules builds a template's rules for one prefix. Transitions go in a rule
// that matches only tagged chunks under the prefix. Multipart-upload cleanup and
// any expiration go in a second rule that matches by prefix only: S3 rejects
// AbortIncompleteMultipartUpload in a tag-filtered rule, and an expiration must
// remove an upload's manifests together with its chunks, not strand them.
func dataRules(id, prefix string, transitions []Transition, expiration *Expiration, abortDays int) []LifecycleRule {
	return []LifecycleRule{
		{
			ID:          managedRulePrefix + id,
			Status:      "Enabled",
			Filter:      RuleFilter{Prefix: prefix, Tags: map[string]string{ChunkTagKey: ChunkTagValue}},
			Transitions: transitions,
		},
		{
			ID:                     managedRulePrefix + id + "-cleanup",
			Status:                 "Enabled",
			Filter:                 RuleFilter{Prefix: prefix},
			Expiration:             expiration,
			AbortIncompleteUploads: aws.Int(abortDays),
		},
	}
}

// PredefinedTemplates returns the built-in lifecycle templates scoped to an
// upload prefix (see NormalizePrefix; "" is the whole bucket). Each template
// transitions only CargoShip chunks (objects tagged ChunkTagKey=ChunkTagValue);
// manifests stay in the class they were uploaded in, so sync, list, info,
// verify and restore keep working (#993).
func PredefinedTemplates(prefix string) []PolicyTemplate {
	p := NormalizePrefix(prefix)
	return []PolicyTemplate{
		{
			ID:          "archive-optimization",
			Name:        "Archive Optimization",
			Description: "Aggressive cost optimization for long-term archival data",
			Rules: dataRules("archive-optimization", p, []Transition{
				{Days: 30, StorageClass: "STANDARD_IA"},
				{Days: 90, StorageClass: "GLACIER"},
				{Days: 365, StorageClass: "DEEP_ARCHIVE"},
			}, nil, 7), // clean up failed uploads after 7 days
			Savings: EstimatedSavings{
				MonthlyPercent: 60.0,
				AnnualUSD:      1200.0, // Example based on 100GB
			},
		},
		{
			ID:          "intelligent-tiering",
			Name:        "Intelligent Tiering",
			Description: "Automatic optimization with S3 Intelligent Tiering",
			Rules: dataRules("intelligent-tiering", p, []Transition{
				{Days: 0, StorageClass: "INTELLIGENT_TIERING"},
			}, nil, 7),
			Savings: EstimatedSavings{
				MonthlyPercent: 25.0,
				AnnualUSD:      600.0,
			},
		},
		{
			ID:   templateCompliance,
			Name: "Compliance Retention",
			Description: fmt.Sprintf("Archive tiering, then DELETES every object under the prefix (chunks and manifests) "+
				"%d days (about 7 years) after it was written", ComplianceRetentionDays),
			Rules: dataRules(templateCompliance, p, []Transition{
				{Days: 30, StorageClass: "STANDARD_IA"},
				{Days: 90, StorageClass: "GLACIER"},
				{Days: 365, StorageClass: "DEEP_ARCHIVE"},
			}, &Expiration{Days: ComplianceRetentionDays}, 1),
			Savings: EstimatedSavings{
				MonthlyPercent: 65.0,
				AnnualUSD:      1500.0,
			},
		},
		{
			ID:          "fast-access",
			Name:        "Fast Access",
			Description: "Optimized for data that needs quick retrieval",
			Rules: dataRules("fast-access", p, []Transition{
				{Days: 90, StorageClass: "STANDARD_IA"},
				{Days: 365, StorageClass: "GLACIER"},
			}, nil, 3),
			Savings: EstimatedSavings{
				MonthlyPercent: 30.0,
				AnnualUSD:      400.0,
			},
		},
	}
}

// GetPredefinedTemplates returns the built-in templates scoped to the whole
// bucket. Use PredefinedTemplates or TemplateFor to scope them to the prefix an
// upload was written to.
func GetPredefinedTemplates() []PolicyTemplate {
	return PredefinedTemplates("")
}

// TemplateFor returns the built-in template id scoped to prefix. A template
// that deletes data (compliance-retention) requires a non-empty prefix, so it
// can't expire every object in the bucket by accident.
func TemplateFor(id, prefix string) (PolicyTemplate, error) {
	for _, t := range PredefinedTemplates(prefix) {
		if t.ID != id {
			continue
		}
		if id == templateCompliance && NormalizePrefix(prefix) == "" {
			return PolicyTemplate{}, fmt.Errorf("template %q deletes data after %d days, so it needs the prefix your uploads use, not the whole bucket", id, ComplianceRetentionDays)
		}
		return t, nil
	}
	return PolicyTemplate{}, fmt.Errorf("template '%s' not found. Use --list-templates to see available templates", id)
}

// ApplyPolicy applies a lifecycle policy to the S3 bucket
func (m *Manager) ApplyPolicy(ctx context.Context, template PolicyTemplate) error {
	// Convert our policy template to AWS S3 lifecycle rules
	awsRules := make([]types.LifecycleRule, 0, len(template.Rules))

	for _, rule := range template.Rules {
		awsRule, err := m.convertToAWSRule(rule)
		if err != nil {
			return fmt.Errorf("failed to convert rule %s: %w", rule.ID, err)
		}
		awsRules = append(awsRules, awsRule)
	}

	return m.applyRules(ctx, awsRules, "", true)
}

// applyRules writes rules into the bucket's lifecycle configuration.
//
// #920: it merges into the existing configuration instead of replacing it.
// PutBucketLifecycleConfiguration replaces the WHOLE configuration, so applying
// a template deleted every other team's rules on a shared bucket. Rules with
// the same ID as one being applied are replaced, and with replaceManaged so are
// the rules CargoShip manages (ID prefix "cargoship-"), so a bucket carries one
// template at a time. Everything else is kept. So is the bucket's
// TransitionDefaultMinimumObjectSize, unless minSize sets a new one.
func (m *Manager) applyRules(ctx context.Context, rules []types.LifecycleRule, minSize types.TransitionDefaultMinimumObjectSize, replaceManaged bool) error {
	cur, err := m.currentConfiguration(ctx)
	if err != nil {
		return err
	}
	applying := make(map[string]bool, len(rules))
	for _, r := range rules {
		applying[aws.ToString(r.ID)] = true
	}
	merged := make([]types.LifecycleRule, 0, len(cur.Rules)+len(rules))
	for _, r := range cur.Rules {
		id := aws.ToString(r.ID)
		if applying[id] || (replaceManaged && isManagedRule(id)) {
			continue
		}
		merged = append(merged, r)
	}
	merged = append(merged, rules...)
	if minSize == "" {
		minSize = cur.TransitionDefaultMinimumObjectSize
	}

	_, err = m.s3Client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket:                             aws.String(m.bucket),
		LifecycleConfiguration:             &types.BucketLifecycleConfiguration{Rules: merged},
		TransitionDefaultMinimumObjectSize: minSize,
	})
	if err != nil {
		return fmt.Errorf("failed to apply lifecycle policy: %w", err)
	}
	return nil
}

// managedRulePrefix marks the lifecycle rules CargoShip's templates create.
const managedRulePrefix = "cargoship-"

func isManagedRule(id string) bool { return strings.HasPrefix(id, managedRulePrefix) }

// isNoLifecycleConfiguration reports whether err is S3 saying the bucket has
// no lifecycle configuration.
func isNoLifecycleConfiguration(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchLifecycleConfiguration"
}

// GetCurrentPolicy retrieves the current lifecycle policy
func (m *Manager) GetCurrentPolicy(ctx context.Context) (*types.BucketLifecycleConfiguration, error) {
	result, err := m.s3Client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{
		Bucket: aws.String(m.bucket),
	})

	if err != nil {
		return nil, err
	}

	return &types.BucketLifecycleConfiguration{
		Rules: result.Rules,
	}, nil
}

// RemovePolicy removes the lifecycle policy from the bucket
//
// #920: only CargoShip's own rules (ID prefix "cargoship-") are removed. This
// used to delete the bucket's entire lifecycle configuration, including rules
// other teams depend on. The configuration is deleted only when no other rule
// remains.
func (m *Manager) RemovePolicy(ctx context.Context) error {
	cur, err := m.currentConfiguration(ctx)
	if err != nil {
		return err
	}
	existing := cur.Rules
	var kept []types.LifecycleRule
	for _, r := range existing {
		if !isManagedRule(aws.ToString(r.ID)) {
			kept = append(kept, r)
		}
	}
	if len(kept) == len(existing) && len(existing) > 0 {
		return nil // nothing of ours to remove
	}
	if len(kept) == 0 {
		_, err = m.s3Client.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String(m.bucket)})
		return err
	}
	_, err = m.s3Client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket:                             aws.String(m.bucket),
		LifecycleConfiguration:             &types.BucketLifecycleConfiguration{Rules: kept},
		TransitionDefaultMinimumObjectSize: cur.TransitionDefaultMinimumObjectSize,
	})
	return err
}

// ValidatePolicy validates a lifecycle policy template
func (m *Manager) ValidatePolicy(template PolicyTemplate) error {
	if template.ID == "" {
		return fmt.Errorf("policy ID cannot be empty")
	}

	if len(template.Rules) == 0 {
		return fmt.Errorf("policy must have at least one rule")
	}

	for _, rule := range template.Rules {
		if err := m.validateRule(rule); err != nil {
			return fmt.Errorf("invalid rule %s: %w", rule.ID, err)
		}
	}

	return nil
}

// GenerateCustomPolicy generates a custom lifecycle policy based on access patterns
func (m *Manager) GenerateCustomPolicy(patterns map[string]AccessPattern) PolicyTemplate {
	rules := make([]LifecycleRule, 0)
	ruleID := 1

	for prefix, pattern := range patterns {
		// Generate transitions based on access pattern
		var transitions []Transition
		switch pattern.Frequency {
		case "frequent":
			transitions = []Transition{
				{Days: 90, StorageClass: "STANDARD_IA"},
				{Days: 365, StorageClass: "GLACIER"},
			}
		case "infrequent":
			transitions = []Transition{
				{Days: 30, StorageClass: "STANDARD_IA"},
				{Days: 90, StorageClass: "GLACIER"},
				{Days: 365, StorageClass: "DEEP_ARCHIVE"},
			}
		case "archive":
			transitions = []Transition{
				{Days: 0, StorageClass: "GLACIER"},
				{Days: 90, StorageClass: "DEEP_ARCHIVE"},
			}
		default: // unknown
			transitions = []Transition{
				{Days: 0, StorageClass: "INTELLIGENT_TIERING"},
			}
		}

		// Add expiration if specified
		var expiration *Expiration
		if pattern.RetentionDays > 0 {
			expiration = &Expiration{Days: pattern.RetentionDays}
		}

		// Chunks transition; manifests don't (#993).
		rules = append(rules, dataRules(fmt.Sprintf("custom-%d", ruleID), prefix, transitions, expiration, 7)...)
		ruleID++
	}

	return PolicyTemplate{
		ID:          "cargoship-custom-generated",
		Name:        "Custom Generated Policy",
		Description: "Automatically generated based on access patterns",
		Rules:       rules,
		Savings: EstimatedSavings{
			MonthlyPercent: 45.0, // Conservative estimate
			AnnualUSD:      0,    // Would need actual data size to calculate
		},
	}
}

// AccessPattern defines how data is expected to be accessed
type AccessPattern struct {
	Frequency     string  `json:"frequency"`      // "frequent", "infrequent", "archive", "unknown"
	RetentionDays int     `json:"retention_days"` // 0 = no expiration
	SizeGB        float64 `json:"size_gb"`
}

// convertToAWSRule converts our lifecycle rule to AWS S3 format
func (m *Manager) convertToAWSRule(rule LifecycleRule) (types.LifecycleRule, error) {
	awsRule := types.LifecycleRule{
		ID:     aws.String(rule.ID),
		Status: types.ExpirationStatus(rule.Status),
	}

	// Convert filter
	if rule.Filter.Prefix != "" || len(rule.Filter.Tags) > 0 {
		filter := &types.LifecycleRuleFilter{}

		if rule.Filter.Prefix != "" && len(rule.Filter.Tags) == 0 {
			// Simple prefix filter
			filter = &types.LifecycleRuleFilter{
				Prefix: aws.String(rule.Filter.Prefix),
			}
		} else if rule.Filter.Prefix == "" && len(rule.Filter.Tags) == 1 {
			// Simple tag filter
			for key, value := range rule.Filter.Tags {
				filter = &types.LifecycleRuleFilter{
					Tag: &types.Tag{
						Key:   aws.String(key),
						Value: aws.String(value),
					},
				}
				break
			}
		} else {
			// Complex filter with AND
			and := &types.LifecycleRuleAndOperator{}

			if rule.Filter.Prefix != "" {
				and.Prefix = aws.String(rule.Filter.Prefix)
			}

			if len(rule.Filter.Tags) > 0 {
				tags := make([]types.Tag, 0, len(rule.Filter.Tags))
				for key, value := range rule.Filter.Tags {
					tags = append(tags, types.Tag{
						Key:   aws.String(key),
						Value: aws.String(value),
					})
				}
				and.Tags = tags
			}

			filter = &types.LifecycleRuleFilter{
				And: and,
			}
		}

		awsRule.Filter = filter
	} else {
		// No prefix and no tags: the whole bucket. S3 needs an explicit filter.
		awsRule.Filter = &types.LifecycleRuleFilter{Prefix: aws.String("")}
	}

	// Convert transitions
	if len(rule.Transitions) > 0 {
		transitions := make([]types.Transition, 0, len(rule.Transitions))
		for _, transition := range rule.Transitions {
			transitions = append(transitions, types.Transition{
				Days:         aws.Int32(int32(transition.Days)),
				StorageClass: types.TransitionStorageClass(transition.StorageClass),
			})
		}
		awsRule.Transitions = transitions
	}

	// Convert expiration
	if rule.Expiration != nil {
		awsRule.Expiration = &types.LifecycleExpiration{
			Days: aws.Int32(int32(rule.Expiration.Days)),
		}
	}

	// Convert abort incomplete uploads
	if rule.AbortIncompleteUploads != nil {
		awsRule.AbortIncompleteMultipartUpload = &types.AbortIncompleteMultipartUpload{
			DaysAfterInitiation: aws.Int32(int32(*rule.AbortIncompleteUploads)),
		}
	}

	return awsRule, nil
}

// validateRule validates a single lifecycle rule
func (m *Manager) validateRule(rule LifecycleRule) error {
	if rule.ID == "" {
		return fmt.Errorf("rule ID cannot be empty")
	}

	if rule.Status != "Enabled" && rule.Status != "Disabled" {
		return fmt.Errorf("rule status must be 'Enabled' or 'Disabled'")
	}

	// S3 rejects this combination; say so before the API call does.
	if len(rule.Filter.Tags) > 0 && rule.AbortIncompleteUploads != nil {
		return fmt.Errorf("a rule with a tag filter cannot abort incomplete multipart uploads; put that in a separate prefix-only rule")
	}

	// Validate transitions are in chronological order
	if len(rule.Transitions) > 1 {
		for i := 1; i < len(rule.Transitions); i++ {
			if rule.Transitions[i].Days <= rule.Transitions[i-1].Days {
				return fmt.Errorf("transitions must be in chronological order")
			}
		}
	}

	// Validate storage classes
	validClasses := map[string]bool{
		"STANDARD_IA":         true,
		"ONEZONE_IA":          true,
		"INTELLIGENT_TIERING": true,
		"GLACIER":             true,
		"DEEP_ARCHIVE":        true,
	}

	for _, transition := range rule.Transitions {
		if !validClasses[transition.StorageClass] {
			return fmt.Errorf("invalid storage class: %s", transition.StorageClass)
		}
	}

	return nil
}

// EstimateSavings calculates potential savings from a lifecycle policy. It
// is EstimateSavingsOf with the objects not known, so INTELLIGENT_TIERING's
// monitoring fee isn't counted.
func (m *Manager) EstimateSavings(ctx context.Context, template PolicyTemplate, currentSizeGB float64) (*SavingsEstimate, error) {
	return m.EstimateSavingsOf(ctx, template, currentSizeGB, 0)
}

// EstimateSavingsOf is EstimateSavings of currentSizeGB stored as objects
// objects. A template whose last transition is to INTELLIGENT_TIERING is
// charged its monitoring fee, on as many of them as currentSizeGB can hold
// at 128 KB each (pricingfallback.MonitoredAtMost), which is each of them
// when none is smaller (#2444): S3 doesn't move an object smaller than that
// to the class with a lifecycle rule, and charges the fee on each it
// monitors. The fee was left out, so a bucket of such objects was estimated
// low.
//
// The objects' sizes aren't known, so the last class's cost is the most S3
// can bill them there (pricingfallback.TransitionedAtMost), whatever the
// bucket's TransitionDefaultMinimumObjectSize, and the savings the least
// (OptimizedAtMost, #2469): each object moved to GLACIER or DEEP_ARCHIVE
// pays 40 KB of overhead, and one moved to STANDARD_IA or ONEZONE_IA at
// least 128 KB, while one under 128 KB S3 doesn't move stays at STANDARD's
// price. They were priced by the GB alone, which was low for small objects.
// With objects 0 or less, they aren't known, and neither the fee nor the
// objects' own costs are counted.
func (m *Manager) EstimateSavingsOf(ctx context.Context, template PolicyTemplate, currentSizeGB float64,
	objects int64) (*SavingsEstimate, error) {
	// This is a simplified calculation - real implementation would consider:
	// - Current storage class distribution
	// - Access patterns
	// - Retrieval costs

	estimate := &SavingsEstimate{
		PolicyID:      template.ID,
		PolicyName:    template.Name,
		CurrentSizeGB: currentSizeGB,
	}

	// #1443: each price is m's pricer's (live where it can be, else the one
	// table, net of the contract pricing), not a table of this function's own:
	// it had GLACIER at $0.004, INTELLIGENT_TIERING at $0.0225 and GLACIER_IR
	// at STANDARD's price.
	// Calculate current monthly cost (assuming Standard storage)
	estimate.CurrentMonthly = m.storageRate(ctx, config.StorageClassStandard).Cost(currentSizeGB)

	// Calculate optimized cost based on lifecycle rules
	estimate.OptimizedMonthly = estimate.CurrentMonthly

	for _, rule := range template.Rules {
		// Apply transition savings based on timeline
		if len(rule.Transitions) > 0 {
			// Simplified: assume data follows the lifecycle transitions
			finalStorageClass := config.StorageClass(rule.Transitions[len(rule.Transitions)-1].StorageClass)
			estimate.FinalStorageClass = string(finalStorageClass)
			estimate.OptimizedMonthly = m.storageRate(ctx, finalStorageClass).Cost(currentSizeGB)
			estimate.MonitoredObjects, estimate.Monitoring, estimate.OptimizedAtMost = 0, pricing.Amount{}, false
			if objects <= 0 {
				continue
			}
			bytes := int64(math.Round(currentSizeGB * (1 << 30)))
			estimate.OptimizedMonthly = m.transitionedAtMost(ctx, finalStorageClass, objects, bytes)
			estimate.OptimizedAtMost = true
			if finalStorageClass == config.StorageClassIntelligentTiering {
				estimate.MonitoredObjects = pricingfallback.MonitoredAtMost(objects, bytes)
				estimate.Monitoring = m.monitoringAmount(finalStorageClass, estimate.MonitoredObjects)
				estimate.OptimizedMonthly = estimate.OptimizedMonthly.Plus(estimate.Monitoring)
			}
		}
	}
	estimate.Objects = max(objects, 0)

	estimate.CurrentMonthlyCost = estimate.CurrentMonthly.NetCost
	estimate.OptimizedMonthlyCost = estimate.OptimizedMonthly.NetCost
	estimate.MonthlySavings = estimate.CurrentMonthlyCost - estimate.OptimizedMonthlyCost
	estimate.AnnualSavings = estimate.MonthlySavings * 12
	if estimate.CurrentMonthlyCost > 0 { // a $0 price override, or no size
		estimate.SavingsPercent = (estimate.MonthlySavings / estimate.CurrentMonthlyCost) * 100
	}

	return estimate, nil
}

// transitionedAtMost is the most S3 bills a month for objects objects
// totalling bytes in STANDARD that a lifecycle rule moves to class, at m's
// prices, at list and net: of each, the larger of
// pricingfallback.TransitionedAtMost's two bills (#2469).
func (m *Manager) transitionedAtMost(ctx context.Context, class config.StorageClass, objects, bytes int64) pricing.Amount {
	rate, standard := m.storageRate(ctx, class), m.storageRate(ctx, config.StorageClassStandard)
	var most pricing.Amount
	for i, b := range pricingfallback.TransitionedAtMost(class, objects, bytes) {
		a := rate.Cost(b.ClassGB).Plus(standard.Cost(b.StandardGB))
		if i > 0 {
			a = pricing.NewAmount(max(most.ListCost, a.ListCost), max(most.NetCost, a.NetCost))
		}
		most = a
	}
	return most
}

// SavingsEstimate contains lifecycle policy savings analysis
type SavingsEstimate struct {
	PolicyID             string  `json:"policy_id"`
	PolicyName           string  `json:"policy_name"`
	CurrentSizeGB        float64 `json:"current_size_gb"`
	CurrentMonthlyCost   float64 `json:"current_monthly_cost"`
	OptimizedMonthlyCost float64 `json:"optimized_monthly_cost"`
	MonthlySavings       float64 `json:"monthly_savings"`
	AnnualSavings        float64 `json:"annual_savings"`
	SavingsPercent       float64 `json:"savings_percent"`
	// FinalStorageClass is the class the template's last transition moves
	// chunks to, which OptimizedMonthlyCost prices; "" when it has none.
	FinalStorageClass string `json:"final_storage_class,omitempty"`
	// Objects is how many objects CurrentSizeGB is stored as, 0 when not
	// known (EstimateSavingsOf).
	Objects int64 `json:"objects,omitempty"`
	// MonitoredObjects are those of Objects INTELLIGENT_TIERING charges its
	// monitoring fee on, when FinalStorageClass is it, and Monitoring the
	// fee a month, which OptimizedMonthly includes (#2444).
	MonitoredObjects int64          `json:"monitored_objects,omitempty"`
	Monitoring       pricing.Amount `json:"monitoring_list_net"`
	// CurrentMonthly and OptimizedMonthly are CurrentMonthlyCost and
	// OptimizedMonthlyCost at list prices and net of the contract pricing
	// (#1391); those two, and the savings, are the net.
	CurrentMonthly   pricing.Amount `json:"current_monthly_list_net"`
	OptimizedMonthly pricing.Amount `json:"optimized_monthly_list_net"`
	// OptimizedAtMost says OptimizedMonthly is the most the Objects can
	// cost in FinalStorageClass, their sizes not known, and the savings the
	// least they can save (EstimateSavingsOf, #2469).
	OptimizedAtMost bool `json:"optimized_at_most,omitempty"`
}

// ExportPolicy exports a lifecycle policy to JSON
func (m *Manager) ExportPolicy(template PolicyTemplate) (string, error) {
	data, err := json.MarshalIndent(template, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ImportPolicy imports a lifecycle policy from JSON
func (m *Manager) ImportPolicy(jsonData string) (*PolicyTemplate, error) {
	var template PolicyTemplate
	if err := json.Unmarshal([]byte(jsonData), &template); err != nil {
		return nil, err
	}

	if err := m.ValidatePolicy(template); err != nil {
		return nil, err
	}

	return &template, nil
}
