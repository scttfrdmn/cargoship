// Package cost provides budget alert notification system
package cost

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// Alert secret environment variables (#630). Alert secrets are never persisted
// (they are json:"-" on BudgetAlertConfig); they are sourced from the environment at
// notifier-build time, matching how the fleet delivers credentials (env / secrets).
const (
	envSMTPPassword    = "CARGOSHIP_SMTP_PASSWORD"
	envSlackWebhookURL = "CARGOSHIP_SLACK_WEBHOOK_URL"
	envWebhookURL      = "CARGOSHIP_WEBHOOK_URL"
)

// withSecretsFromEnv returns a shallow copy of cfg with alert secrets filled from the
// environment when the corresponding variable is set and the field is not already set
// in-process (so an explicit flag still works for the current process). It never logs
// or persists secrets.
func withSecretsFromEnv(cfg *BudgetAlertConfig) *BudgetAlertConfig {
	if cfg == nil {
		return nil
	}
	c := *cfg
	if c.SMTPPassword == "" {
		if v := os.Getenv(envSMTPPassword); v != "" {
			c.SMTPPassword = v
		}
	}
	if c.SlackWebhookURL == "" {
		if v := os.Getenv(envSlackWebhookURL); v != "" {
			c.SlackWebhookURL = v
		}
	}
	if c.WebhookURL == "" {
		if v := os.Getenv(envWebhookURL); v != "" {
			c.WebhookURL = v
		}
	}
	return &c
}

// BudgetAlert represents a budget threshold alert
type BudgetAlert struct {
	// Alert identification
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`

	// Alert type
	Type     BudgetAlertType     `json:"type"`     // cost_threshold, volume_threshold, cost_over_budget, volume_over_quota
	Severity BudgetAlertSeverity `json:"severity"` // info, warning, critical

	// Budget/Project context
	ProjectID   string `json:"project_id,omitempty"` // Empty if global budget
	Description string `json:"description"`          // Human-readable description
	IsGlobal    bool   `json:"is_global"`            // True if global budget alert

	// Cost metrics (if cost alert). CurrentSpend is net of the contract
	// pricing (#1391), what the budget is enforced on; CurrentSpendListNet is
	// it at list prices and net, and the savings. ThresholdPercent is the
	// alert threshold the budget's status used (BudgetStatus.AlertThreshold)
	// as a percent, 80 for 0.8, and 0 (omitted) for none. It was
	// MaxBudget*0.8, a dollar amount at a fixed fraction (#1609, the
	// review's round 6). VolumeThresholdPercent is the same for volume.
	MaxBudget           float64           `json:"max_budget,omitempty"`
	CurrentSpend        float64           `json:"current_spend,omitempty"`
	CurrentSpendListNet *pricelist.Amount `json:"current_spend_list_net,omitempty"`
	BudgetRemaining     float64           `json:"budget_remaining,omitempty"`
	BudgetUsedPercent   float64           `json:"budget_used_percent,omitempty"`
	ThresholdPercent    float64           `json:"threshold_percent,omitempty"`
	ProjectedSpend      float64           `json:"projected_spend,omitempty"` // budget_projection: the projected spend

	// Volume metrics (if volume alert)
	MaxVolumeGB            float64 `json:"max_volume_gb,omitempty"`
	CurrentVolumeGB        float64 `json:"current_volume_gb,omitempty"`
	VolumeRemaining        float64 `json:"volume_remaining,omitempty"`
	VolumeUsedPercent      float64 `json:"volume_used_percent,omitempty"`
	VolumeThresholdPercent float64 `json:"volume_threshold_percent,omitempty"`
	ProjectedVolumeGB      float64 `json:"projected_volume_gb,omitempty"` // volume_projection: the projected volume

	// Fleet metrics (if stale-writer alert, #615/#630). For a stale_writer alert the
	// writer id is carried in ProjectID, and the cooldown is per writer, apart
	// from the budget project of the same name (#1605). StaleSeconds is how long
	// since the writer last checked in.
	StaleSeconds float64 `json:"stale_seconds,omitempty"`

	// Actions and recommendations
	Recommendation string `json:"recommendation,omitempty"`
	ActionRequired bool   `json:"action_required"`

	// condition tells apart alerts that share a Type, for the cooldown: fleet
	// monitor's stale, silent, unhealthy, unreadable and warned writer, empty
	// fleet and failed listing alerts are all stale_writer (#1605, #2304,
	// #2327). It isn't sent, so the wire format is unchanged.
	condition string

	// scope is which global budget a global alert is about, for its cooldown
	// (the #1679 review): "global:team", "global:monthly:<yyyy-mm>" or
	// "global:period:<type>:<start>" (globalBudgets). Empty for every other
	// alert. It isn't sent.
	scope string
}

// BudgetAlertType represents the type of budget alert
type BudgetAlertType string

const (
	// AlertTypeCostThreshold indicates cost has exceeded the alert threshold
	AlertTypeCostThreshold BudgetAlertType = "cost_threshold"

	// AlertTypeVolumeThreshold indicates volume has exceeded the alert threshold
	AlertTypeVolumeThreshold BudgetAlertType = "volume_threshold"

	// AlertTypeCostOverBudget indicates cost has exceeded the maximum budget
	AlertTypeCostOverBudget BudgetAlertType = "cost_over_budget"

	// AlertTypeVolumeOverQuota indicates volume has exceeded the maximum quota
	AlertTypeVolumeOverQuota BudgetAlertType = "volume_over_quota"

	// AlertTypeBudgetProjection indicates projected costs will exceed budget
	AlertTypeBudgetProjection BudgetAlertType = "budget_projection"

	// AlertTypeVolumeProjection indicates projected volume will exceed quota
	AlertTypeVolumeProjection BudgetAlertType = "volume_projection"

	// AlertTypeStaleWriter indicates a ghostship fleet writer has not checked in
	// within its freshness threshold — it may be down, stuck, or offline (#615/#630).
	AlertTypeStaleWriter BudgetAlertType = "stale_writer"
)

// BudgetAlertSeverity represents the severity of a budget alert
type BudgetAlertSeverity string

const (
	// SeverityInfo is for informational alerts (< threshold)
	SeverityInfo BudgetAlertSeverity = "info"

	// SeverityWarning is for warning alerts (> threshold, < max)
	SeverityWarning BudgetAlertSeverity = "warning"

	// SeverityCritical is for critical alerts (> max)
	SeverityCritical BudgetAlertSeverity = "critical"
)

// BudgetAlertConfig configures the budget alert system
type BudgetAlertConfig struct {
	// Enable/disable alert system
	Enabled bool `yaml:"enabled" json:"enabled"`

	// Alert cooldown period (prevents spam)
	CooldownPeriod time.Duration `yaml:"cooldown_period" json:"cooldown_period"`

	// Webhook configuration
	WebhookEnabled bool              `yaml:"webhook_enabled" json:"webhook_enabled"`
	WebhookURL     string            `yaml:"webhook_url" json:"-"`     // excluded from JSON: contains secret URL
	WebhookHeaders map[string]string `yaml:"webhook_headers" json:"-"` // may contain auth headers
	WebhookTimeout time.Duration     `yaml:"webhook_timeout" json:"webhook_timeout"`

	// CloudWatch alarm configuration
	CloudWatchEnabled   bool   `yaml:"cloudwatch_enabled" json:"cloudwatch_enabled"`
	CloudWatchNamespace string `yaml:"cloudwatch_namespace" json:"cloudwatch_namespace"`
	CloudWatchRegion    string `yaml:"cloudwatch_region" json:"cloudwatch_region"`

	// Email notification configuration (Issue #147 Phase 4)
	EmailEnabled    bool     `yaml:"email_enabled" json:"email_enabled"`
	EmailRecipients []string `yaml:"email_recipients" json:"email_recipients,omitempty"`
	SMTPHost        string   `yaml:"smtp_host" json:"smtp_host,omitempty"`
	SMTPPort        int      `yaml:"smtp_port" json:"smtp_port,omitempty"`
	SMTPUsername    string   `yaml:"smtp_username" json:"smtp_username,omitempty"`
	SMTPPassword    string   `yaml:"smtp_password" json:"-"` // excluded from JSON: credential
	SMTPFrom        string   `yaml:"smtp_from" json:"smtp_from,omitempty"`
	SMTPUseTLS      bool     `yaml:"smtp_use_tls" json:"smtp_use_tls"`

	// Slack notification configuration (Issue #147 Phase 4)
	SlackEnabled    bool   `yaml:"slack_enabled" json:"slack_enabled"`
	SlackWebhookURL string `yaml:"slack_webhook_url" json:"-"`                     // excluded from JSON: secret webhook URL
	SlackChannel    string `yaml:"slack_channel" json:"slack_channel,omitempty"`   // Optional override
	SlackUsername   string `yaml:"slack_username" json:"slack_username,omitempty"` // Optional bot name

	// Alert delivery options
	SendProjectAlerts bool `yaml:"send_project_alerts" json:"send_project_alerts"`
	SendGlobalAlerts  bool `yaml:"send_global_alerts" json:"send_global_alerts"`
}

// cloudWatchAPI is the part of the CloudWatch client the notifier uses, so
// tests can fake it (Substrate doesn't emulate CloudWatch). *cloudwatch.Client
// satisfies it.
type cloudWatchAPI interface {
	PutMetricData(ctx context.Context, params *cloudwatch.PutMetricDataInput, optFns ...func(*cloudwatch.Options)) (*cloudwatch.PutMetricDataOutput, error)
}

// BudgetAlertNotifier manages budget alert notifications
type BudgetAlertNotifier struct {
	config        *BudgetAlertConfig
	awsConfig     aws.Config
	cloudwatchSvc cloudWatchAPI
	httpClient    *http.Client
	cooldowns     *alertCooldowns // set when a channel delivers; shared with a rebuilt notifier
}

// cooldownKey is what one alert cooldown holds back (#1605): one type of alert
// (and condition, within the type), for one scope, on one channel. It used to
// be the project (or "global") and the channel alone, so any alert silenced
// every other for that project: an 80% warning held back the over-budget
// critical, and a stale-writer alert held back the budget alerts of the
// project named like the writer (a ghostship writer's budget project is its
// writer id).
type cooldownKey struct {
	scope     string // alertScope's
	kind      BudgetAlertType
	condition string // BudgetAlert.condition
	channel   string
}

// Fleet monitor's conditions, which share AlertTypeStaleWriter (#1605): each
// has a cooldown of its own, so an unhealthy alert for a writer doesn't hold
// back its stale alert once its host dies.
const (
	conditionStaleWriter      = "stale"
	conditionSilentWriter     = "silent"
	conditionUnhealthyWriter  = "unhealthy"
	conditionEmptyFleet       = "empty_fleet"
	conditionUnreadableWriter = "unreadable"  // #2304
	conditionFleetListFailed  = "list_failed" // #2304
	conditionWarnedWriter     = "warned"      // #2327
	// conditionBudgetCheckFailed is fleet monitor's budget check that failed
	// (#2352).
	conditionBudgetCheckFailed = "budget_check_failed"
)

// alertScope is what an alert is about, for its cooldown (#1605): "fleet:"
// and the writer (or fleet) for a fleet health alert, which carries that in
// ProjectID; the global budget's own scope (BudgetAlert.scope: the team
// ceiling, the legacy monthly budget or a budget period) for a global budget
// alert, else "global"; "project:" and the project for a project budget. The
// prefixes keep a writer apart from the budget project of the same name, and
// a project named "global" apart from the global budgets. Each global budget
// has a scope of its own (the #1679 review): they shared "global", so the
// first to alert silenced the others' alerts of the same type for 24h.
func alertScope(a *BudgetAlert) string {
	switch {
	case a.Type == AlertTypeStaleWriter:
		return "fleet:" + a.ProjectID
	case a.scope != "":
		return a.scope
	case a.ProjectID == "":
		return "global"
	default:
		return "project:" + a.ProjectID
	}
}

// severityRank orders severities, info < warning < critical. An unknown
// severity ranks below info.
func severityRank(s BudgetAlertSeverity) int {
	switch s {
	case SeverityInfo:
		return 1
	case SeverityWarning:
		return 2
	case SeverityCritical:
		return 3
	default:
		return 0
	}
}

// NewBudgetAlertNotifier creates a new budget alert notifier. Its cooldowns are
// kept in memory; a Manager's notifier keeps them in a file as well (#1680).
func NewBudgetAlertNotifier(config *BudgetAlertConfig, awsConfig aws.Config) *BudgetAlertNotifier {
	if config == nil {
		config = DefaultBudgetAlertConfig()
	}

	notifier := &BudgetAlertNotifier{
		config:    config,
		awsConfig: awsConfig,
		cooldowns: newAlertCooldowns(),
		httpClient: &http.Client{
			Timeout: config.WebhookTimeout,
		},
	}

	// Initialize CloudWatch client if enabled
	if config.CloudWatchEnabled {
		notifier.cloudwatchSvc = cloudwatch.NewFromConfig(awsConfig, func(o *cloudwatch.Options) {
			if config.CloudWatchRegion != "" {
				o.Region = config.CloudWatchRegion
			}
		})
	}

	return notifier
}

// DefaultBudgetAlertConfig returns default budget alert configuration
func DefaultBudgetAlertConfig() *BudgetAlertConfig {
	return &BudgetAlertConfig{
		Enabled:             true,
		CooldownPeriod:      24 * time.Hour, // Don't spam alerts
		WebhookEnabled:      false,
		WebhookTimeout:      10 * time.Second,
		CloudWatchEnabled:   false,
		CloudWatchNamespace: "CargoShip/Budget",
		EmailEnabled:        false, // Issue #147 Phase 4
		SMTPPort:            587,   // Default SMTP port with STARTTLS
		SMTPUseTLS:          true,  // Enable TLS by default
		SlackEnabled:        false, // Issue #147 Phase 4
		SendProjectAlerts:   true,
		SendGlobalAlerts:    true,
	}
}

// SendAlert sends a budget alert through configured channels
func (n *BudgetAlertNotifier) SendAlert(ctx context.Context, alert *BudgetAlert) error {
	_, _, err := n.send(ctx, alert)
	return err
}

// send is SendAlert, reporting what it did (#1461): `alerts test` reported
// success with nothing delivered. delivered names the channels that
// delivered; skipped says why each enabled channel that didn't wasn't tried.
func (n *BudgetAlertNotifier) send(ctx context.Context, alert *BudgetAlert) (delivered, skipped []string, err error) {
	if !n.config.Enabled {
		skipped = append(skipped, "alerts are disabled")
		return delivered, skipped, nil
	}

	// Check if alert should be sent based on type
	if alert.IsGlobal && !n.config.SendGlobalAlerts {
		skipped = append(skipped, "global alerts are off (send_global_alerts)")
		return delivered, skipped, nil
	}
	if !alert.IsGlobal && !n.config.SendProjectAlerts {
		skipped = append(skipped, "project alerts are off (send_project_alerts)")
		return delivered, skipped, nil
	}

	// Cooldown is per (scope, alert type, channel) (#1605), and starts only
	// when that channel delivers (#1041). A failed delivery used to start it
	// anyway, so one network blip silenced the alert for 24h; and a channel
	// that failed while another succeeded is retried without re-sending on the
	// one that worked. (A more severe alert of the same type used to pass the
	// cooldown, but each type has one severity, so that never happened; the
	// #1679 review dropped the rule.)
	scope := alertScope(alert)

	var lastErr error
	deliver := func(channel string, send func() error) {
		ck := cooldownKey{scope: scope, kind: alert.Type, condition: alert.condition, channel: channel}
		// Reserved until the send ends, so a check running at once in
		// another goroutine doesn't deliver it too (the #1679 review).
		if why := n.cooldowns.reserve(ck, n.config.CooldownPeriod); why != "" {
			skipped = append(skipped, channel+": "+why)
			return
		}
		if err := send(); err != nil {
			n.cooldowns.release(ck)
			if lastErr != nil {
				lastErr = fmt.Errorf("%v; %s alert failed: %w", lastErr, channel, err)
			} else {
				lastErr = fmt.Errorf("%s alert failed: %w", channel, err)
			}
			return
		}
		n.cooldowns.delivered(ck, n.config.CooldownPeriod)
		delivered = append(delivered, channel)
	}
	// unusable records an enabled channel that can't be tried.
	unusable := func(why string) { skipped = append(skipped, why) }

	switch {
	case !n.config.WebhookEnabled:
	case n.config.WebhookURL == "":
		unusable("webhook: enabled with no URL (it isn't stored; set " + envWebhookURL + ")")
	default:
		deliver("webhook", func() error { return n.sendWebhookAlert(ctx, alert) })
	}
	switch {
	case !n.config.CloudWatchEnabled:
	case n.cloudwatchSvc == nil:
		unusable("cloudwatch: enabled with no client")
	default:
		deliver("cloudwatch", func() error { return n.sendCloudWatchAlert(ctx, alert) })
	}
	// Issue #147 Phase 4: email and Slack
	switch {
	case !n.config.EmailEnabled:
	case len(n.config.EmailRecipients) == 0 || n.config.SMTPHost == "":
		unusable("email: enabled with no SMTP host or no recipients")
	default:
		deliver("email", func() error { return n.sendEmailAlert(ctx, alert) })
	}
	switch {
	case !n.config.SlackEnabled:
	case n.config.SlackWebhookURL == "":
		unusable("slack: enabled with no webhook URL (it isn't stored; set " + envSlackWebhookURL + ")")
	default:
		deliver("slack", func() error { return n.sendSlackAlert(ctx, alert) })
	}

	// The send paths already redact; scrub once more so no wrapped error can
	// carry a webhook or Slack URL out.
	return delivered, skipped, redactAlertSecrets(lastErr, n.config.WebhookURL, n.config.SlackWebhookURL)
}

// RedactURL returns only the scheme and host of raw, without userinfo, path,
// query or fragment, for use in messages. Webhook and Slack URLs carry their
// secret in the path (#1041). A URL that does not parse is "<redacted URL>".
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<redacted URL>"
	}
	return u.Scheme + "://" + u.Host
}

// redactURLError describes err without rawURL's secret parts. A *url.Error
// (building or sending the request) embeds the whole URL, so it becomes its
// operation, the redacted URL and the underlying cause.
func redactURLError(err error, rawURL string) error {
	if err == nil {
		return nil
	}
	out := err
	var ue *url.Error
	if errors.As(err, &ue) {
		out = fmt.Errorf("%s %s: %w", ue.Op, RedactURL(rawURL), ue.Err)
	}
	return redactAlertSecrets(out, rawURL)
}

// redactAlertSecrets removes every copy of the given URLs, and of their path,
// query, fragment and userinfo, from err's message. It returns err unchanged
// (keeping its wrap chain) when nothing needed removing.
func redactAlertSecrets(err error, rawURLs ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	scrubbed := msg
	for _, raw := range rawURLs {
		if raw == "" {
			continue
		}
		scrubbed = strings.ReplaceAll(scrubbed, raw, RedactURL(raw))
		u, pErr := url.Parse(raw)
		if pErr != nil {
			continue
		}
		parts := []string{u.EscapedPath(), u.Path, u.RawQuery, u.Fragment}
		if u.User != nil {
			parts = append(parts, u.User.String())
			if pw, ok := u.User.Password(); ok {
				parts = append(parts, pw)
			}
		}
		for _, p := range parts {
			if len(p) > 1 {
				scrubbed = strings.ReplaceAll(scrubbed, p, "<redacted>")
			}
		}
	}
	if scrubbed == msg {
		return err
	}
	return errors.New(scrubbed)
}

// sendWebhookAlert sends an alert via webhook
func (n *BudgetAlertNotifier) sendWebhookAlert(ctx context.Context, alert *BudgetAlert) error {
	// Marshal alert to JSON
	payload, err := json.Marshal(alert)
	if err != nil {
		return fmt.Errorf("failed to marshal alert: %w", err)
	}

	// Create HTTP request
	req, err := http.NewRequestWithContext(ctx, "POST", n.config.WebhookURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("failed to create webhook request: %w", redactURLError(err, n.config.WebhookURL))
	}

	// Add headers
	req.Header.Set("Content-Type", "application/json")
	for key, value := range n.config.WebhookHeaders {
		req.Header.Set(key, value)
	}

	// Send request
	resp, err := n.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send webhook: %w", redactURLError(err, n.config.WebhookURL))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// Check response status
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned non-success status: %d", resp.StatusCode)
	}

	return nil
}

// projectDimensions returns a budget alert's CloudWatch dimensions: its type,
// and its project unless it is global.
func projectDimensions(alert *BudgetAlert) []types.Dimension {
	dimensions := []types.Dimension{{
		Name:  aws.String("AlertType"),
		Value: aws.String(string(alert.Type)),
	}}
	if alert.ProjectID != "" {
		dimensions = append(dimensions, types.Dimension{
			Name:  aws.String("ProjectID"),
			Value: aws.String(alert.ProjectID),
		})
	}
	return dimensions
}

// sendCloudWatchAlert sends an alert to CloudWatch as a custom metric alarm
func (n *BudgetAlertNotifier) sendCloudWatchAlert(ctx context.Context, alert *BudgetAlert) error {
	// Determine metric name based on alert type
	var metricName string
	var metricValue float64
	var dimensions []types.Dimension

	switch alert.Type {
	case AlertTypeCostThreshold, AlertTypeCostOverBudget:
		metricName = "BudgetUsagePercent"
		metricValue = alert.BudgetUsedPercent
		dimensions = projectDimensions(alert)

	case AlertTypeVolumeThreshold, AlertTypeVolumeOverQuota:
		metricName = "VolumeUsagePercent"
		metricValue = alert.VolumeUsedPercent
		dimensions = projectDimensions(alert)

	// #1248: the projection alerts had no case, so CloudWatch refused every
	// one. Each publishes the projected total as a percentage of the limit, so
	// an alarm on > 100 fires when the projection passes it.
	case AlertTypeBudgetProjection:
		metricName = "BudgetProjectedPercent"
		if alert.MaxBudget > 0 {
			metricValue = alert.ProjectedSpend / alert.MaxBudget * 100
		}
		dimensions = projectDimensions(alert)

	case AlertTypeVolumeProjection:
		metricName = "VolumeProjectedPercent"
		if alert.MaxVolumeGB > 0 {
			metricValue = alert.ProjectedVolumeGB / alert.MaxVolumeGB * 100
		}
		dimensions = projectDimensions(alert)

	case AlertTypeStaleWriter:
		metricName = "WriterStaleSeconds"
		metricValue = alert.StaleSeconds
		dimensions = []types.Dimension{
			{
				Name:  aws.String("AlertType"),
				Value: aws.String(string(alert.Type)),
			},
		}
		if alert.ProjectID != "" {
			dimensions = append(dimensions, types.Dimension{
				Name:  aws.String("WriterID"),
				Value: aws.String(alert.ProjectID),
			})
		}
		// A duration metric, not a percentage — put it and return here so the shared
		// PutMetricData below (which uses StandardUnitPercent) doesn't mislabel it.
		if _, err := n.cloudwatchSvc.PutMetricData(ctx, &cloudwatch.PutMetricDataInput{
			Namespace: aws.String(n.config.CloudWatchNamespace),
			MetricData: []types.MetricDatum{
				{
					MetricName: aws.String(metricName),
					Value:      aws.Float64(metricValue),
					Timestamp:  aws.Time(alert.Timestamp),
					Unit:       types.StandardUnitSeconds,
					Dimensions: dimensions,
				},
			},
		}); err != nil {
			return fmt.Errorf("failed to put CloudWatch metric: %w", err)
		}
		return nil

	default:
		return fmt.Errorf("unsupported alert type for CloudWatch: %s", alert.Type)
	}

	// Put metric data
	_, err := n.cloudwatchSvc.PutMetricData(ctx, &cloudwatch.PutMetricDataInput{
		Namespace: aws.String(n.config.CloudWatchNamespace),
		MetricData: []types.MetricDatum{
			{
				MetricName: aws.String(metricName),
				Value:      aws.Float64(metricValue),
				Timestamp:  aws.Time(alert.Timestamp),
				Unit:       types.StandardUnitPercent,
				Dimensions: dimensions,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to put CloudWatch metric: %w", err)
	}

	return nil
}

// sendEmailAlert sends an alert via email (Issue #147 Phase 4)
func (n *BudgetAlertNotifier) sendEmailAlert(ctx context.Context, alert *BudgetAlert) error {
	// Validate configuration
	if len(n.config.EmailRecipients) == 0 {
		return fmt.Errorf("no email recipients configured")
	}
	if n.config.SMTPHost == "" {
		return fmt.Errorf("SMTP host not configured")
	}
	if n.config.SMTPFrom == "" {
		return fmt.Errorf("SMTP from address not configured")
	}

	// Build email subject. #2305: a fleet alert's ProjectID is a writer id
	// from an S3 key, which nothing checks, so a CR or LF in it added a
	// header to the message (net/smtp makes a bare LF a CRLF).
	subject := fmt.Sprintf("[CargoShip Budget Alert] %s - %s", alert.Severity, alert.Type)
	if alert.ProjectID != "" {
		subject = fmt.Sprintf("%s - Project: %s", subject, alert.ProjectID)
	}
	subject = oneLine(subject)

	// Build email body
	body := n.formatEmailBody(alert)

	// Construct email message
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\n\r\n%s",
		n.config.SMTPFrom,
		strings.Join(n.config.EmailRecipients, ", "),
		subject,
		body)

	// Send via SMTP
	addr := fmt.Sprintf("%s:%d", n.config.SMTPHost, n.config.SMTPPort)

	// Determine authentication
	var auth smtp.Auth
	if n.config.SMTPUsername != "" && n.config.SMTPPassword != "" {
		auth = smtp.PlainAuth("", n.config.SMTPUsername, n.config.SMTPPassword, n.config.SMTPHost)
	}

	// Send with or without TLS
	if n.config.SMTPUseTLS {
		return n.sendEmailTLS(addr, auth, n.config.SMTPFrom, n.config.EmailRecipients, []byte(msg))
	}

	return smtp.SendMail(addr, auth, n.config.SMTPFrom, n.config.EmailRecipients, []byte(msg))
}

// sendEmailTLS sends email with TLS encryption
func (n *BudgetAlertNotifier) sendEmailTLS(addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	// Connect with TLS
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: n.config.SMTPHost,
	}

	conn, err := tls.Dial("tcp", addr, tlsConfig)
	if err != nil {
		return fmt.Errorf("failed to connect with TLS: %w", err)
	}
	defer func() {
		_ = conn.Close()
	}()

	client, err := smtp.NewClient(conn, n.config.SMTPHost)
	if err != nil {
		return fmt.Errorf("failed to create SMTP client: %w", err)
	}
	defer func() {
		_ = client.Close()
	}()

	// Authenticate if configured
	if auth != nil {
		if err = client.Auth(auth); err != nil {
			return fmt.Errorf("SMTP authentication failed: %w", err)
		}
	}

	// Set sender
	if err = client.Mail(from); err != nil {
		return fmt.Errorf("failed to set sender: %w", err)
	}

	// Set recipients
	for _, addr := range to {
		if err = client.Rcpt(addr); err != nil {
			return fmt.Errorf("failed to set recipient %s: %w", addr, err)
		}
	}

	// Send message body
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("failed to initiate data transfer: %w", err)
	}

	_, err = w.Write(msg)
	if err != nil {
		return fmt.Errorf("failed to write message: %w", err)
	}

	err = w.Close()
	if err != nil {
		return fmt.Errorf("failed to close data writer: %w", err)
	}

	return client.Quit()
}

// oneLine is s made safe for one line of an email, a header's above all
// (#2305): whitespace, a CR or LF among it, becomes a space, and other
// characters that don't print, such as a terminal escape, are dropped. A
// fleet alert's ProjectID is a writer id from an S3 key, which nothing
// checks.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsPrint(r):
			return r
		case unicode.IsSpace(r):
			return ' '
		default:
			return -1
		}
	}, s)
}

// formatEmailBody formats the alert as an email body
func (n *BudgetAlertNotifier) formatEmailBody(alert *BudgetAlert) string {
	var buf bytes.Buffer

	buf.WriteString("CargoShip Budget Alert\n")
	buf.WriteString("======================\n\n")
	fmt.Fprintf(&buf, "Severity: %s\n", alert.Severity)
	fmt.Fprintf(&buf, "Type: %s\n", alert.Type)
	fmt.Fprintf(&buf, "Time: %s\n\n", alert.Timestamp.Format(time.RFC3339))

	if alert.ProjectID != "" {
		fmt.Fprintf(&buf, "Project: %s\n", oneLine(alert.ProjectID)) // #2305: as in the Subject
	} else {
		buf.WriteString("Scope: Global\n")
	}

	fmt.Fprintf(&buf, "\n%s\n\n", alert.Description)

	// Cost details
	if alert.MaxBudget > 0 {
		buf.WriteString("Budget Details:\n")
		fmt.Fprintf(&buf, "  Maximum Budget: $%.2f\n", alert.MaxBudget)
		fmt.Fprintf(&buf, "  Current Spend: $%.2f%s\n", alert.CurrentSpend, listNetNote(alert.CurrentSpendListNet))
		fmt.Fprintf(&buf, "  Remaining: $%.2f\n", alert.BudgetRemaining)
		fmt.Fprintf(&buf, "  Used: %.1f%%\n\n", alert.BudgetUsedPercent)
	}

	// Volume details
	if alert.MaxVolumeGB > 0 {
		buf.WriteString("Volume Details:\n")
		fmt.Fprintf(&buf, "  Maximum Quota: %.2f GB\n", alert.MaxVolumeGB)
		fmt.Fprintf(&buf, "  Current Volume: %.2f GB\n", alert.CurrentVolumeGB)
		fmt.Fprintf(&buf, "  Remaining: %.2f GB\n", alert.VolumeRemaining)
		fmt.Fprintf(&buf, "  Used: %.1f%%\n\n", alert.VolumeUsedPercent)
	}

	if alert.Recommendation != "" {
		fmt.Fprintf(&buf, "Recommendation:\n%s\n\n", alert.Recommendation)
	}

	if alert.ActionRequired {
		buf.WriteString("⚠️ IMMEDIATE ACTION REQUIRED ⚠️\n\n")
	}

	buf.WriteString("--\nCargoShip Budget Alert System\n")
	buf.WriteString("https://github.com/scttfrdmn/cargoship\n")

	return buf.String()
}

// sendSlackAlert sends an alert via Slack webhook (Issue #147 Phase 4)
func (n *BudgetAlertNotifier) sendSlackAlert(ctx context.Context, alert *BudgetAlert) error {
	if n.config.SlackWebhookURL == "" {
		return fmt.Errorf("slack webhook URL not configured")
	}

	// Build Slack message payload
	payload := n.buildSlackPayload(alert)

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal Slack payload: %w", err)
	}

	// Create HTTP request
	req, err := http.NewRequestWithContext(ctx, "POST", n.config.SlackWebhookURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return fmt.Errorf("failed to create Slack request: %w", redactURLError(err, n.config.SlackWebhookURL))
	}

	req.Header.Set("Content-Type", "application/json")

	// Send request
	resp, err := n.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send Slack webhook: %w", redactURLError(err, n.config.SlackWebhookURL))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("slack API returned status %d", resp.StatusCode)
	}

	return nil
}

// buildSlackPayload builds a Slack message payload
func (n *BudgetAlertNotifier) buildSlackPayload(alert *BudgetAlert) map[string]interface{} {
	// Determine color based on severity
	var color string
	var emoji string
	switch alert.Severity {
	case SeverityCritical:
		color = "danger"
		emoji = ":rotating_light:"
	case SeverityWarning:
		color = "warning"
		emoji = ":warning:"
	default:
		color = "good"
		emoji = ":information_source:"
	}

	// Build attachment fields
	fields := []map[string]interface{}{
		{
			"title": "Severity",
			"value": string(alert.Severity),
			"short": true,
		},
		{
			"title": "Alert Type",
			"value": string(alert.Type),
			"short": true,
		},
	}

	if alert.ProjectID != "" {
		fields = append(fields, map[string]interface{}{
			"title": "Project",
			"value": oneLine(alert.ProjectID), // #2352: as the email's (#2305)
			"short": true,
		})
	} else {
		fields = append(fields, map[string]interface{}{
			"title": "Scope",
			"value": "Global",
			"short": true,
		})
	}

	// Add budget details
	if alert.MaxBudget > 0 {
		fields = append(fields,
			map[string]interface{}{
				"title": "Current Spend",
				"value": fmt.Sprintf("$%.2f%s", alert.CurrentSpend, listNetNote(alert.CurrentSpendListNet)),
				"short": true,
			},
			map[string]interface{}{
				"title": "Budget",
				"value": fmt.Sprintf("$%.2f", alert.MaxBudget),
				"short": true,
			},
			map[string]interface{}{
				"title": "Budget Used",
				"value": fmt.Sprintf("%.1f%%", alert.BudgetUsedPercent),
				"short": true,
			},
		)
	}

	// Add volume details
	if alert.MaxVolumeGB > 0 {
		fields = append(fields,
			map[string]interface{}{
				"title": "Current Volume",
				"value": fmt.Sprintf("%.2f GB", alert.CurrentVolumeGB),
				"short": true,
			},
			map[string]interface{}{
				"title": "Quota",
				"value": fmt.Sprintf("%.2f GB", alert.MaxVolumeGB),
				"short": true,
			},
			map[string]interface{}{
				"title": "Volume Used",
				"value": fmt.Sprintf("%.1f%%", alert.VolumeUsedPercent),
				"short": true,
			},
		)
	}

	// Build payload
	payload := map[string]interface{}{
		"username":   n.getSlackUsername(),
		"icon_emoji": ":moneybag:",
		"attachments": []map[string]interface{}{
			{
				"color":       color,
				"title":       fmt.Sprintf("%s %s", emoji, alert.Description),
				"text":        alert.Recommendation,
				"fields":      fields,
				"footer":      "CargoShip",
				"footer_icon": "https://github.com/scttfrdmn/cargoship/raw/main/docs/logo.png",
				"ts":          alert.Timestamp.Unix(),
			},
		},
	}

	if n.config.SlackChannel != "" {
		payload["channel"] = n.config.SlackChannel
	}

	if alert.ActionRequired {
		payload["text"] = "<!here> *IMMEDIATE ACTION REQUIRED*"
	}

	return payload
}

// getSlackUsername returns the configured Slack username or default
func (n *BudgetAlertNotifier) getSlackUsername() string {
	if n.config.SlackUsername != "" {
		return n.config.SlackUsername
	}
	return "CargoShip Budget Alerts"
}

// CheckBudgetStatus returns the most severe alert CheckBudgetAlerts returns,
// or nil when there is none.
func (m *Manager) CheckBudgetStatus(ctx context.Context, projectID string) (*BudgetAlert, error) {
	alerts, err := m.CheckBudgetAlerts(ctx, projectID)
	if err != nil || len(alerts) == 0 {
		return nil, err
	}
	return alerts[0], nil
}

// CheckBudgetAlerts returns every alert a budget's status calls for, the most
// severe first (#1606): for each budget, its worst cost alert and its worst
// volume alert. It used to return the first one it found, and it checked cost
// first, so a cost warning hid a volume critical.
//
// An empty projectID checks the global budgets (#1079): the team ceiling
// (`budget set --global`), then the legacy monthly budget or budget periods.
// It used to ask GetProjectBudgetStatus for project "", which always errors,
// so no global alert could ever be sent. No global budget configured means no
// alert.
func (m *Manager) CheckBudgetAlerts(_ context.Context, projectID string) ([]*BudgetAlert, error) {
	if projectID == "" {
		var alerts []*BudgetAlert
		for _, gb := range m.globalBudgets() {
			for _, a := range budgetAlertsFor("", gb.status) {
				a.scope = gb.scope
				alerts = append(alerts, a)
			}
		}
		sortBySeverity(alerts)
		return alerts, nil
	}
	status, err := m.GetProjectBudgetStatus(projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to get budget status: %w", err)
	}
	return budgetAlertsFor(projectID, status), nil
}

// sortBySeverity sorts alerts most severe first, keeping the order of alerts
// that are as severe as each other.
func sortBySeverity(alerts []*BudgetAlert) {
	slices.SortStableFunc(alerts, func(a, b *BudgetAlert) int {
		return severityRank(b.Severity) - severityRank(a.Severity)
	})
}

// globalBudget is one configured global budget's status, and the scope its
// alerts' cooldowns have.
type globalBudget struct {
	scope  string
	status *BudgetStatus
}

// globalBudgets returns each global budget that is configured: the team
// ceiling ("global:team"), then the active budget period
// ("global:period:<type>:<start>") or else the legacy monthly budget
// ("global:monthly:<yyyy-mm>"). Each has a cooldown scope of its own (the
// #1679 review): they shared "global", so the first to alert held back the
// other's alerts of the same type for the cooldown period. A period's scope
// has the period's start, so an alert sent at the end of one period doesn't
// hold back the next period's (round 5). The team ceiling has no period.
func (m *Manager) globalBudgets() []globalBudget {
	var out []globalBudget
	if gb := m.config.GlobalBudget; gb != nil && (gb.MaxBudget > 0 || gb.MaxVolumeGB > 0) {
		out = append(out, globalBudget{scope: "global:team", status: m.GetGlobalTeamBudgetStatus()})
	}
	switch {
	case len(m.config.BudgetPeriods) > 0:
		i := m.config.ActiveBudgetPeriodIndex
		if i < 0 || i >= len(m.config.BudgetPeriods) {
			i = 0 // as GetBudgetStatus picks it
		}
		status := m.GetGlobalBudgetStatus()
		scope := "global:period:" + string(m.config.BudgetPeriods[i].Type) + ":" + status.PeriodStart
		out = append(out, globalBudget{scope: scope, status: status})
	case m.config.MaxMonthlyBudget > 0:
		// The month GetCurrentMonthCosts totals.
		scope := "global:monthly:" + time.Now().Format("2006-01")
		out = append(out, globalBudget{scope: scope, status: m.GetGlobalBudgetStatus()})
	}
	return out
}

// projectionWhen names the point a status projects to: ProjectionDays ahead
// for a cumulative project budget (#1247), else the end of the budget period.
func projectionWhen(status *BudgetStatus) string {
	if status.ProjectionDays > 0 {
		return fmt.Sprintf("in %d days", status.ProjectionDays)
	}
	return "at the end of the period"
}

// listNetNote is the list and savings note an alert puts after a net spend
// (#1391): "" when nothing was saved.
func listNetNote(a *pricelist.Amount) string {
	if a == nil || a.Savings == 0 {
		return ""
	}
	return fmt.Sprintf(" net (list $%.2f, savings $%.2f)", a.ListCost, a.Savings)
}

// budgetAlertsFor returns the alerts status calls for, the most severe first
// (#1606): its worst cost alert, over budget before the threshold before the
// projection, and its worst volume alert, likewise. An empty projectID is the
// global budget. A cost alert carries the spend at list prices and net
// (#1391).
func budgetAlertsFor(projectID string, status *BudgetStatus) []*BudgetAlert {
	subject := fmt.Sprintf("Project %s", projectID)
	if projectID == "" {
		subject = "Spending across all projects"
	}
	var alerts []*BudgetAlert
	if alert := costAlertFor(projectID, subject, status); alert != nil {
		spend := status.CurrentSpendListNet
		alert.CurrentSpendListNet = &spend
		alerts = append(alerts, alert)
	}
	if alert := volumeAlertFor(projectID, subject, status); alert != nil {
		alerts = append(alerts, alert)
	}
	sortBySeverity(alerts)
	return alerts
}

// budgetAlertFor returns the most severe alert status calls for, or nil.
func budgetAlertFor(projectID string, status *BudgetStatus) *BudgetAlert {
	if alerts := budgetAlertsFor(projectID, status); len(alerts) > 0 {
		return alerts[0]
	}
	return nil
}

// costAlertFor returns the worst cost alert status calls for, or nil. subject
// names the budget in the description.
func costAlertFor(projectID, subject string, status *BudgetStatus) *BudgetAlert {
	if status.MaxBudget > 0 {
		// Check if over budget (critical)
		if status.OverBudget {
			return &BudgetAlert{
				ID:                fmt.Sprintf("cost-over-%s-%d", projectID, time.Now().Unix()),
				Timestamp:         time.Now(),
				Type:              AlertTypeCostOverBudget,
				Severity:          SeverityCritical,
				ProjectID:         projectID,
				Description:       fmt.Sprintf("%s has exceeded its budget", subject),
				IsGlobal:          projectID == "",
				MaxBudget:         status.MaxBudget,
				CurrentSpend:      status.CurrentSpend,
				BudgetRemaining:   status.BudgetRemaining,
				BudgetUsedPercent: status.BudgetUsed * 100,
				ThresholdPercent:  status.AlertThreshold * 100,
				Recommendation:    "Immediate action required: Budget exceeded. Consider pausing uploads or requesting additional budget.",
				ActionRequired:    true,
			}
		}

		// Check if alert threshold reached (warning)
		if status.AlertTriggered {
			return &BudgetAlert{
				ID:                fmt.Sprintf("cost-threshold-%s-%d", projectID, time.Now().Unix()),
				Timestamp:         time.Now(),
				Type:              AlertTypeCostThreshold,
				Severity:          SeverityWarning,
				ProjectID:         projectID,
				Description:       fmt.Sprintf("%s has reached its budget alert threshold", subject),
				IsGlobal:          projectID == "",
				MaxBudget:         status.MaxBudget,
				CurrentSpend:      status.CurrentSpend,
				BudgetRemaining:   status.BudgetRemaining,
				BudgetUsedPercent: status.BudgetUsed * 100,
				ThresholdPercent:  status.AlertThreshold * 100,
				Recommendation:    fmt.Sprintf("Budget threshold reached. %.2f%% of budget consumed. Consider optimizing uploads or requesting additional budget.", status.BudgetUsed*100),
				ActionRequired:    false,
			}
		}

		// Check if projected to exceed (warning)
		if status.WillExceedBudget {
			return &BudgetAlert{
				ID:                fmt.Sprintf("cost-projection-%s-%d", projectID, time.Now().Unix()),
				Timestamp:         time.Now(),
				Type:              AlertTypeBudgetProjection,
				ProjectedSpend:    status.ProjectedEOPSpend,
				Severity:          SeverityWarning,
				ProjectID:         projectID,
				Description:       fmt.Sprintf("%s is projected to exceed its budget", subject),
				IsGlobal:          projectID == "",
				MaxBudget:         status.MaxBudget,
				CurrentSpend:      status.CurrentSpend,
				BudgetRemaining:   status.BudgetRemaining,
				BudgetUsedPercent: status.BudgetUsed * 100,
				ThresholdPercent:  status.AlertThreshold * 100,
				Recommendation:    fmt.Sprintf("Current burn rate ($%.2f/day) will exceed budget. Projected spend %s: $%.2f", status.DailyBurnRate, projectionWhen(status), status.ProjectedEOPSpend),
				ActionRequired:    false,
			}
		}
	}
	return nil
}

// volumeAlertFor returns the worst volume alert status calls for, or nil.
// subject names the budget in the description.
func volumeAlertFor(projectID, subject string, status *BudgetStatus) *BudgetAlert {
	if status.MaxVolumeGB > 0 {
		// Check if over quota (critical)
		if status.OverVolume {
			return &BudgetAlert{
				ID:                     fmt.Sprintf("volume-over-%s-%d", projectID, time.Now().Unix()),
				Timestamp:              time.Now(),
				Type:                   AlertTypeVolumeOverQuota,
				Severity:               SeverityCritical,
				ProjectID:              projectID,
				Description:            fmt.Sprintf("%s has exceeded its volume quota", subject),
				IsGlobal:               projectID == "",
				MaxVolumeGB:            status.MaxVolumeGB,
				CurrentVolumeGB:        status.CurrentVolumeGB,
				VolumeRemaining:        status.VolumeRemaining,
				VolumeUsedPercent:      status.VolumeUsed * 100,
				VolumeThresholdPercent: status.VolumeAlertThreshold * 100,
				Recommendation:         "Immediate action required: Volume quota exceeded. Consider pausing uploads or requesting additional quota.",
				ActionRequired:         true,
			}
		}

		// Check if alert threshold reached (warning)
		if status.VolumeAlertTriggered {
			return &BudgetAlert{
				ID:                     fmt.Sprintf("volume-threshold-%s-%d", projectID, time.Now().Unix()),
				Timestamp:              time.Now(),
				Type:                   AlertTypeVolumeThreshold,
				Severity:               SeverityWarning,
				ProjectID:              projectID,
				Description:            fmt.Sprintf("%s has reached its volume alert threshold", subject),
				IsGlobal:               projectID == "",
				MaxVolumeGB:            status.MaxVolumeGB,
				CurrentVolumeGB:        status.CurrentVolumeGB,
				VolumeRemaining:        status.VolumeRemaining,
				VolumeUsedPercent:      status.VolumeUsed * 100,
				VolumeThresholdPercent: status.VolumeAlertThreshold * 100,
				Recommendation:         fmt.Sprintf("Volume threshold reached. %.2f%% of quota consumed. Consider optimizing data volume or requesting additional quota.", status.VolumeUsed*100),
				ActionRequired:         false,
			}
		}

		// Check if projected to exceed (warning)
		if status.WillExceedVolume {
			return &BudgetAlert{
				ID:                     fmt.Sprintf("volume-projection-%s-%d", projectID, time.Now().Unix()),
				Timestamp:              time.Now(),
				Type:                   AlertTypeVolumeProjection,
				ProjectedVolumeGB:      status.ProjectedEOPVolume,
				Severity:               SeverityWarning,
				ProjectID:              projectID,
				Description:            fmt.Sprintf("%s is projected to exceed its volume quota", subject),
				IsGlobal:               projectID == "",
				MaxVolumeGB:            status.MaxVolumeGB,
				CurrentVolumeGB:        status.CurrentVolumeGB,
				VolumeRemaining:        status.VolumeRemaining,
				VolumeUsedPercent:      status.VolumeUsed * 100,
				VolumeThresholdPercent: status.VolumeAlertThreshold * 100,
				Recommendation:         fmt.Sprintf("Current volume rate (%.2f GB/day) will exceed quota. Projected volume %s: %.2f GB", status.DailyVolumeBurnRate, projectionWhen(status), status.ProjectedEOPVolume),
				ActionRequired:         false,
			}
		}
	}
	return nil
}

// CheckAndNotifyBudgetStatus checks a budget's status and sends each alert it
// calls for, the most severe first (#1606). Each alert has a cooldown of its
// own (#1605), and one that fails to send doesn't stop the others.
func (m *Manager) CheckAndNotifyBudgetStatus(ctx context.Context, projectID string, notifier *BudgetAlertNotifier) error {
	alerts, err := m.CheckBudgetAlerts(ctx, projectID)
	if err != nil {
		return fmt.Errorf("failed to check budget status: %w", err)
	}
	return sendAlerts(ctx, notifier, alerts)
}

// sendAlerts sends each of alerts through notifier, and returns every send's
// error. A nil notifier sends nothing.
func sendAlerts(ctx context.Context, notifier *BudgetAlertNotifier, alerts []*BudgetAlert) error {
	// Nowhere to send them. #1079: the global alert used to error before it
	// got here, so a nil notifier was never reached.
	if notifier == nil {
		return nil
	}

	var errs []error
	for _, alert := range alerts {
		if err := notifier.SendAlert(ctx, alert); err != nil {
			errs = append(errs, fmt.Errorf("failed to send %s alert: %w", alert.Type, err))
		}
	}
	return errors.Join(errs...)
}

// MonitorAllBudgets monitors all project budgets and sends alerts as needed. It
// first re-reads the budget store (#1441), so each pass of a long-lived monitor
// checks the budgets and spend other processes saved since the last; a store
// that can't be read fails the pass.
func (m *Manager) MonitorAllBudgets(ctx context.Context, notifier *BudgetAlertNotifier) error {
	if err := m.Reload(); err != nil {
		return fmt.Errorf("monitor budgets: %w", err)
	}
	return m.monitorLoaded(ctx, notifier)
}

// monitorLoaded is MonitorAllBudgets on the state already loaded.
//
// #2352: a budget it can't check, or whose alert fails to send, doesn't stop
// it checking the rest, but it is returned with them. It was only logged, so
// fleet monitor --once exited 0 with a budget alert lost, and nothing alerted.
func (m *Manager) monitorLoaded(ctx context.Context, notifier *BudgetAlertNotifier) error {
	var errs []error
	// Check global budget
	if err := m.CheckAndNotifyBudgetStatus(ctx, "", notifier); err != nil {
		m.logger.Error("failed to check global budget", "error", err)
		errs = append(errs, fmt.Errorf("global budget: %w", err))
	}

	// Check all project budgets, in a stable order for the errors
	for _, projectID := range slices.Sorted(maps.Keys(m.config.ProjectBudgets)) {
		if err := m.CheckAndNotifyBudgetStatus(ctx, projectID, notifier); err != nil {
			m.logger.Error("failed to check project budget", "project_id", projectID, "error", err)
			errs = append(errs, fmt.Errorf("project %s: %w", projectID, err))
		}

		// Respect context cancellation
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}

	return errors.Join(errs...)
}

// MonitorBudgets checks every budget and sends alerts through the Manager's own
// configured notifier (the one built from the persisted alert config, #630). It is
// the notifier-less convenience wrapper over MonitorAllBudgets for callers that hold
// a Manager but not its notifier (e.g. `cargoship fleet monitor`). Like
// MonitorAllBudgets it re-reads the store first (#1441), and it alerts through
// the notifier for the alert config it read.
func (m *Manager) MonitorBudgets(ctx context.Context) error {
	if err := m.Reload(); err != nil {
		return fmt.Errorf("monitor budgets: %w", err)
	}
	return m.monitorLoaded(ctx, m.notifier)
}

// NotifyStaleWriter sends a stale-writer alert (#615/#630) for a ghostship fleet
// writer that has not checked in within its freshness threshold, through the
// Manager's configured notifier. The writer id is carried in the alert's ProjectID,
// and the notifier's cooldown is per writer and condition, apart from the
// writer's budget project (#1605). Each fleet alert has its own condition, one
// of the constants from conditionStaleWriter on: stale, silent, unhealthy,
// unreadable and warned for a writer, and empty_fleet, list_failed and
// budget_check_failed for the fleet.
// A no-op (nil) when alerting is disabled or no channel is configured.
func (m *Manager) NotifyStaleWriter(ctx context.Context, writerID string, age, threshold time.Duration) error {
	alert := &BudgetAlert{
		ID:             fmt.Sprintf("stale-%s-%d", writerID, time.Now().Unix()),
		Timestamp:      time.Now(),
		Type:           AlertTypeStaleWriter,
		Severity:       SeverityCritical,
		ProjectID:      writerID,
		Description:    fmt.Sprintf("writer %q has not checked in for %s (threshold %s)", writerID, age.Round(time.Second), threshold),
		StaleSeconds:   age.Seconds(),
		Recommendation: "Check the agent host: the ghostship process, its network egress, and its credentials.",
		ActionRequired: true,
		condition:      conditionStaleWriter,
	}
	return m.notifier.SendAlert(ctx, alert)
}

// NotifySilentWriter sends a stale-writer alert for a ghostship fleet writer
// that has data under writers/<id>/ but no usable heartbeat (#1342), so it
// can't be checked against its freshness threshold. detail says what is wrong
// ("no heartbeat, newest object written 3h ago"). It is delivered like
// NotifyStaleWriter's alerts, with a cooldown of its own (#1605). StaleSeconds
// is age, the age of the writer's newest object, but at least threshold: such
// a writer is stale however recently it wrote data, and an alarm on
// WriterStaleSeconds must see that.
func (m *Manager) NotifySilentWriter(ctx context.Context, writerID, detail string, age, threshold time.Duration) error {
	alert := &BudgetAlert{
		ID:             fmt.Sprintf("stale-%s-%d", writerID, time.Now().Unix()),
		Timestamp:      time.Now(),
		Type:           AlertTypeStaleWriter,
		Severity:       SeverityCritical,
		ProjectID:      writerID,
		Description:    fmt.Sprintf("writer %q has no usable heartbeat, so it can't be checked against the %s threshold: %s", writerID, threshold, detail),
		StaleSeconds:   max(age, threshold).Seconds(),
		Recommendation: "Check the agent host: the ghostship process, its credentials, and that it can write writers/<id>/status.json.",
		ActionRequired: true,
		condition:      conditionSilentWriter,
	}
	return m.notifier.SendAlert(ctx, alert)
}
