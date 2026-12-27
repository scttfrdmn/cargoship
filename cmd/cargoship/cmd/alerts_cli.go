package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// NewAlertsCmd creates the 'alerts' command for alert configuration
func NewAlertsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "alerts",
		Short: "Manage budget alert notifications",
		Long: `Configure and test budget alert notifications.

Budget alerts support multiple notification channels:
- Webhooks (HTTP POST with JSON payload)
- CloudWatch (AWS CloudWatch metrics and alarms)
- Email (SMTP with TLS encryption)
- Slack (webhook integration with rich formatting)

Features:
- Configure multiple notification channels
- Test alert delivery before enabling
- View current alert configuration
- Enable/disable specific channels

Examples:
  # Show current alert configuration
  cargoship alerts config

  # Configure email notifications. The SMTP password isn't saved: set
  # CARGOSHIP_SMTP_PASSWORD in the environment of every process that sends alerts
  cargoship alerts configure email \
    --smtp-host smtp.gmail.com \
    --smtp-port 587 \
    --smtp-username alerts@example.com \
    --smtp-from "cargoship@example.com" \
    --recipients admin@example.com,ops@example.com

  # Configure Slack notifications. The webhook URL isn't saved either: set
  # CARGOSHIP_SLACK_WEBHOOK_URL in the environment of every process that sends alerts
  cargoship alerts configure slack \
    --webhook-url "https://hooks.slack.com/services/T00/B00/abc123" \
    --channel "#cargoship-alerts" \
    --username "CargoShip Monitor"

  # Test alert delivery
  cargoship alerts test

  # Enable/disable specific channels
  cargoship alerts enable email
  cargoship alerts disable slack
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(newAlertsConfigCmd())
	cmd.AddCommand(newAlertsConfigureCmd())
	cmd.AddCommand(newAlertsTestCmd())
	cmd.AddCommand(newAlertsEnableCmd())
	cmd.AddCommand(newAlertsDisableCmd())

	return cmd
}

func newAlertsConfigCmd() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "config",
		Args:  cobra.NoArgs,
		Short: "Show current alert configuration",
		Long: `Display the current alert notification configuration.

Shows:
- Enabled notification channels
- Channel-specific configuration
- Alert thresholds and cooldown periods
- Last alert timestamps

Examples:
  # Show configuration
  cargoship alerts config

  # Show as JSON
  cargoship alerts config --json
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAlertsConfig(cmd.Context(), jsonOutput)
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")

	return cmd
}

func newAlertsConfigureCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "configure <channel>",
		Short: "Configure alert notification channels",
		Long: `Configure specific alert notification channels.

Supported channels:
- email:    SMTP email notifications with TLS
- slack:    Slack webhook notifications
- webhook:  Custom HTTP webhook
- cloudwatch: AWS CloudWatch integration

Each channel takes only its own flags: --smtp-* and --recipients are email's,
--webhook-url slack's and webhook's, --channel and --username slack's, and
--namespace cloudwatch's. Another channel's flag exits 2.

Secrets aren't saved. --smtp-password and --webhook-url are used only by this
command; every process that sends alerts reads them from its environment:
CARGOSHIP_SMTP_PASSWORD (email), CARGOSHIP_SLACK_WEBHOOK_URL (slack) and
CARGOSHIP_WEBHOOK_URL (webhook).

Examples:
  # Configure email (the password comes from CARGOSHIP_SMTP_PASSWORD)
  cargoship alerts configure email \
    --smtp-host smtp.gmail.com \
    --smtp-port 587 \
    --smtp-username alerts@example.com \
    --smtp-from "cargoship@example.com" \
    --recipients admin@example.com,ops@example.com

  # Configure Slack
  cargoship alerts configure slack \
    --webhook-url "https://hooks.slack.com/services/..." \
    --channel "#cargoship-alerts"

  # Configure a custom webhook
  cargoship alerts configure webhook --webhook-url "https://alerts.example.com/hook"
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			channel := args[0]
			if err := validateAlertChannel(channel); err != nil {
				return err
			}
			if err := refuseOtherChannelsFlags(cmd, channel); err != nil { // #2316
				return err
			}
			// #1651: 0 and 70000 were saved, and every email alert then failed.
			if p, _ := cmd.Flags().GetInt("smtp-port"); p < 1 || p > 65535 {
				return fmt.Errorf("%w: --smtp-port must be 1-65535, got %d", ErrUsage, p)
			}
			return runAlertsConfigure(cmd.Context(), channel, cmd)
		},
	}

	// Email flags
	cmd.Flags().String("smtp-host", "", "SMTP server hostname")
	cmd.Flags().Int("smtp-port", 587, "SMTP server port")
	cmd.Flags().String("smtp-username", "", "SMTP username")
	cmd.Flags().String("smtp-password", "", "SMTP password, for this command only: not saved, so set CARGOSHIP_SMTP_PASSWORD where alerts are sent (a password on the command line also lands in shell history)")
	cmd.Flags().String("smtp-from", "", "From email address")
	cmd.Flags().Bool("smtp-use-tls", true, "Use TLS encryption")
	cmd.Flags().StringSlice("recipients", nil, "Email recipients (comma-separated)")

	// Slack and webhook flags
	cmd.Flags().String("webhook-url", "", "Webhook URL, required for slack and webhook; for this command only: not saved, so set CARGOSHIP_SLACK_WEBHOOK_URL (slack) or CARGOSHIP_WEBHOOK_URL (webhook) where alerts are sent")
	cmd.Flags().String("channel", "", "Slack channel (e.g., #cargoship-alerts)")
	cmd.Flags().String("username", "CargoShip Monitor", "Slack bot username")

	// CloudWatch flags
	cmd.Flags().String("namespace", "CargoShip/Budget", "CloudWatch namespace")

	return cmd
}

func newAlertsTestCmd() *cobra.Command {
	var (
		channel  string
		severity string
	)

	cmd := &cobra.Command{
		Use:   "test",
		Args:  cobra.NoArgs,
		Short: "Test alert notification delivery",
		Long: `Send a test alert to verify notification configuration.

Tests all enabled channels or a specific channel if specified.
The test alert uses sample budget data to demonstrate formatting.

Examples:
  # Test all enabled channels
  cargoship alerts test

  # Test specific channel
  cargoship alerts test --channel email

  # Test with specific severity
  cargoship alerts test --severity critical
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if channel != "" {
				if err := validateAlertChannel(channel); err != nil {
					return err
				}
			}
			return runAlertsTest(cmd.Context(), channel, severity)
		},
	}

	cmd.Flags().StringVar(&channel, "channel", "", "Test specific channel (email, slack, webhook, cloudwatch)")
	cmd.Flags().StringVar(&severity, "severity", "warning", "Alert severity (info, warning, critical)")

	return cmd
}

func newAlertsEnableCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enable <channel>",
		Short: "Enable alert notification channel",
		Long: `Enable a specific alert notification channel.

Supported channels:
- email
- slack
- webhook
- cloudwatch

Examples:
  # Enable email notifications
  cargoship alerts enable email

  # Enable Slack notifications
  cargoship alerts enable slack
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			channel := args[0]
			if err := validateAlertChannel(channel); err != nil {
				return err
			}
			return runAlertsEnable(cmd.Context(), channel)
		},
	}

	return cmd
}

func newAlertsDisableCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "disable <channel>",
		Short: "Disable alert notification channel",
		Long: `Disable a specific alert notification channel.

Supported channels:
- email
- slack
- webhook
- cloudwatch

Examples:
  # Disable email notifications
  cargoship alerts disable email

  # Disable Slack notifications
  cargoship alerts disable slack
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			channel := args[0]
			if err := validateAlertChannel(channel); err != nil {
				return err
			}
			return runAlertsDisable(cmd.Context(), channel)
		},
	}

	return cmd
}

// Implementation functions

func runAlertsConfig(ctx context.Context, jsonOutput bool) error {
	manager, err := loadCostManager(ctx)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	config := manager.GetAlertConfig()
	if config == nil && !jsonOutput {
		termsafe.Println("No alert configuration found")
		return nil
	}

	// #894: with --json, stdout is JSON even with no configuration (null).
	if jsonOutput {
		data, err := json.MarshalIndent(config, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal JSON: %w", err)
		}
		termsafe.Println(string(data))
		return nil
	}

	// Format output
	termsafe.Println("Budget Alert Configuration")
	termsafe.Println("==========================")
	termsafe.Println()

	// Overall status
	if config.Enabled {
		termsafe.Println("Status:           ✅ Enabled")
	} else {
		termsafe.Println("Status:           ⏸️  Disabled")
	}
	termsafe.Printf("Cooldown Period:  %v\n", config.CooldownPeriod)
	termsafe.Println()

	// Email configuration
	termsafe.Println("=== Email Notifications ===")
	if config.EmailEnabled {
		termsafe.Println("  Status:         ✅ Enabled")
		termsafe.Printf("  SMTP Host:      %s:%d\n", config.SMTPHost, config.SMTPPort)
		termsafe.Printf("  From Address:   %s\n", config.SMTPFrom)
		termsafe.Printf("  Recipients:     %s\n", strings.Join(config.EmailRecipients, ", "))
		if config.SMTPUseTLS {
			termsafe.Println("  TLS:            ✅ Enabled")
		} else {
			termsafe.Println("  TLS:            ⚠️  Disabled")
		}
	} else {
		termsafe.Println("  Status:         ⏸️  Disabled")
	}
	termsafe.Println()

	// Slack configuration
	termsafe.Println("=== Slack Notifications ===")
	if config.SlackEnabled {
		termsafe.Println("  Status:         ✅ Enabled")
		if config.SlackChannel != "" {
			termsafe.Printf("  Channel:        %s\n", config.SlackChannel)
		}
		if config.SlackUsername != "" {
			termsafe.Printf("  Username:       %s\n", config.SlackUsername)
		}
		// #1651: the URL is never stored, so this said "(configured)" with
		// nothing to send to. GetAlertConfig fills it from the environment.
		if config.SlackWebhookURL != "" {
			termsafe.Println("  Webhook:        set by CARGOSHIP_SLACK_WEBHOOK_URL here (not stored: each process that sends alerts needs it)")
		} else {
			termsafe.Println("  Webhook:        ⚠️  not set: set CARGOSHIP_SLACK_WEBHOOK_URL where alerts are sent; the URL isn't stored, and without it Slack alerts are skipped")
		}
	} else {
		termsafe.Println("  Status:         ⏸️  Disabled")
	}
	termsafe.Println()

	// Webhook configuration
	termsafe.Println("=== Webhook Notifications ===")
	if config.WebhookEnabled {
		termsafe.Println("  Status:         ✅ Enabled")
		termsafe.Printf("  Timeout:        %v\n", config.WebhookTimeout)
		if config.WebhookURL != "" {
			termsafe.Printf("  URL:            %s/... (path hidden: it can carry the credential)\n", cost.RedactURL(config.WebhookURL))
		} else { // #1651
			termsafe.Println("  URL:            ⚠️  not set: set CARGOSHIP_WEBHOOK_URL where alerts are sent; the URL isn't stored, and without it webhook alerts are skipped")
		}
	} else {
		termsafe.Println("  Status:         ⏸️  Disabled")
	}
	termsafe.Println()

	// CloudWatch configuration
	termsafe.Println("=== CloudWatch Integration ===")
	if config.CloudWatchEnabled {
		termsafe.Println("  Status:         ✅ Enabled")
		termsafe.Printf("  Namespace:      %s\n", config.CloudWatchNamespace)
	} else {
		termsafe.Println("  Status:         ⏸️  Disabled")
	}

	return nil
}

func runAlertsConfigure(ctx context.Context, channel string, cmd *cobra.Command) error {
	manager, err := loadCostManager(ctx)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	config := manager.GetAlertConfig()
	if config == nil {
		config = cost.DefaultBudgetAlertConfig()
	}

	// #1461: what was configured, printed once it's saved. "✅ configured"
	// used to print first, and then the save could fail.
	var done strings.Builder
	switch strings.ToLower(channel) {
	case "email":
		// Get email configuration from flags
		smtpHost, _ := cmd.Flags().GetString("smtp-host")
		smtpPort, _ := cmd.Flags().GetInt("smtp-port")
		smtpUsername, _ := cmd.Flags().GetString("smtp-username")
		smtpPassword, _ := cmd.Flags().GetString("smtp-password")
		smtpFrom, _ := cmd.Flags().GetString("smtp-from")
		smtpUseTLS, _ := cmd.Flags().GetBool("smtp-use-tls")
		recipients, _ := cmd.Flags().GetStringSlice("recipients")

		if smtpHost == "" {
			return fmt.Errorf("%w: --smtp-host is required", ErrUsage)
		}
		if smtpFrom == "" {
			return fmt.Errorf("%w: --smtp-from is required", ErrUsage)
		}
		if len(recipients) == 0 {
			return fmt.Errorf("%w: --recipients is required", ErrUsage)
		}

		config.EmailEnabled = true
		config.SMTPHost = smtpHost
		config.SMTPPort = smtpPort
		config.SMTPUsername = smtpUsername
		config.SMTPPassword = smtpPassword
		config.SMTPFrom = smtpFrom
		config.SMTPUseTLS = smtpUseTLS
		config.EmailRecipients = recipients

		_, _ = fmt.Fprintln(&done, "✅ Email notifications configured")
		_, _ = fmt.Fprintf(&done, "   SMTP Host:      %s:%d\n", smtpHost, smtpPort)
		_, _ = fmt.Fprintf(&done, "   From:           %s\n", smtpFrom)
		_, _ = fmt.Fprintf(&done, "   Recipients:     %s\n", strings.Join(recipients, ", "))
		if smtpUseTLS {
			_, _ = fmt.Fprintln(&done, "   TLS:            ✅ Enabled")
		}

	case "slack":
		webhookURL, _ := cmd.Flags().GetString("webhook-url")
		slackChannel, _ := cmd.Flags().GetString("channel")
		username, _ := cmd.Flags().GetString("username")

		if webhookURL == "" {
			return fmt.Errorf("%w: --webhook-url is required", ErrUsage)
		}

		config.SlackEnabled = true
		config.SlackWebhookURL = webhookURL
		config.SlackChannel = slackChannel
		config.SlackUsername = username

		_, _ = fmt.Fprintln(&done, "✅ Slack notifications configured")
		if slackChannel != "" {
			_, _ = fmt.Fprintf(&done, "   Channel:        %s\n", slackChannel)
		}
		if username != "" {
			_, _ = fmt.Fprintf(&done, "   Username:       %s\n", username)
		}

	case "webhook":
		webhookURL, _ := cmd.Flags().GetString("webhook-url")
		if webhookURL == "" {
			return fmt.Errorf("%w: --webhook-url is required", ErrUsage)
		}

		config.WebhookEnabled = true
		config.WebhookURL = webhookURL

		_, _ = fmt.Fprintln(&done, "✅ Webhook notifications configured")
		// #1461: its userinfo, path and query can hold the token, so the
		// scheme and host only.
		_, _ = fmt.Fprintf(&done, "   URL:            %s\n", cost.RedactURL(webhookURL))

	case "cloudwatch":
		namespace, _ := cmd.Flags().GetString("namespace")
		config.CloudWatchEnabled = true
		config.CloudWatchNamespace = namespace

		_, _ = fmt.Fprintln(&done, "✅ CloudWatch integration configured")
		_, _ = fmt.Fprintf(&done, "   Namespace:      %s\n", namespace)

	default:
		return fmt.Errorf("unknown channel: %s (supported: email, slack, webhook, cloudwatch)", channel)
	}

	// Save updated configuration
	if err := manager.UpdateAlertConfig(config); err != nil {
		return fmt.Errorf("failed to save alert configuration: %w", err)
	}
	termsafe.Print(done.String())

	// #630: secrets are deliberately not persisted (they're json:"-"). Tell the user
	// to provide them to the daemon via the environment so delivery actually works.
	if pw, _ := cmd.Flags().GetString("smtp-password"); pw != "" {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "note: --smtp-password is not persisted; set CARGOSHIP_SMTP_PASSWORD in the daemon's environment for delivery")
	}
	if wh, _ := cmd.Flags().GetString("webhook-url"); wh != "" {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "note: --webhook-url is not persisted; set CARGOSHIP_SLACK_WEBHOOK_URL / CARGOSHIP_WEBHOOK_URL in the daemon's environment for delivery")
	}

	return nil
}

func runAlertsTest(ctx context.Context, channel, severity string) error {
	sev, err := parseSeverity(severity)
	if err != nil {
		return err
	}
	manager, err := loadCostManager(ctx)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	// Create test alert
	alert := &cost.BudgetAlert{
		Type:              cost.AlertTypeCostThreshold,
		Severity:          sev,
		Description:       "This is a test alert from CargoShip",
		Timestamp:         time.Now(),
		ProjectID:         "test-project",
		IsGlobal:          false,
		MaxBudget:         1000.00,
		CurrentSpend:      850.00,
		BudgetRemaining:   150.00,
		BudgetUsedPercent: 85.0,
		ThresholdPercent:  80.0,
		ActionRequired:    true,
		Recommendation:    "Consider reducing spending or increasing budget allocation",
	}

	termsafe.Println("Sending test alert...")
	termsafe.Printf("  Severity:       %s\n", severity)
	if channel != "" {
		termsafe.Printf("  Channel:        %s\n", channel)
	} else {
		termsafe.Println("  Channels:       all enabled")
	}
	termsafe.Println()

	// Send alert (filter by channel if specified). #1461: a test that
	// delivered nothing, or skipped an enabled channel, is a failure.
	delivered, err := manager.SendTestAlert(ctx, alert, channel)
	if err != nil {
		return fmt.Errorf("failed to send test alert: %w", err)
	}

	termsafe.Printf("✅ Test alert delivered on: %s\n", strings.Join(delivered, ", "))
	termsafe.Println()
	termsafe.Println("Check that it arrived on each.")

	return nil
}

func runAlertsEnable(ctx context.Context, channel string) error {
	manager, err := loadCostManager(ctx)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	config := manager.GetAlertConfig()
	if config == nil {
		return fmt.Errorf("no alert configuration found. Run 'cargoship alerts configure' first")
	}

	var done strings.Builder // printed once saved (#1461)
	switch strings.ToLower(channel) {
	case "email":
		if config.SMTPHost == "" {
			return fmt.Errorf("email not configured. Run 'cargoship alerts configure email' first")
		}
		config.EmailEnabled = true
		_, _ = fmt.Fprintln(&done, "✅ Email notifications enabled")

	case "slack":
		if config.SlackWebhookURL == "" {
			return fmt.Errorf("slack not configured. Run 'cargoship alerts configure slack' first")
		}
		config.SlackEnabled = true
		_, _ = fmt.Fprintln(&done, "✅ Slack notifications enabled")

	case "webhook":
		if config.WebhookURL == "" {
			return fmt.Errorf("webhook not configured. Run 'cargoship alerts configure webhook' first")
		}
		config.WebhookEnabled = true
		_, _ = fmt.Fprintln(&done, "✅ Webhook notifications enabled")

	case "cloudwatch":
		config.CloudWatchEnabled = true
		_, _ = fmt.Fprintln(&done, "✅ CloudWatch integration enabled")

	default:
		return fmt.Errorf("unknown channel: %s (supported: email, slack, webhook, cloudwatch)", channel)
	}

	if err := manager.UpdateAlertConfig(config); err != nil {
		return fmt.Errorf("failed to save alert configuration: %w", err)
	}
	termsafe.Print(done.String())

	return nil
}

func runAlertsDisable(ctx context.Context, channel string) error {
	manager, err := loadCostManager(ctx)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	config := manager.GetAlertConfig()
	if config == nil {
		return fmt.Errorf("no alert configuration found")
	}

	var done strings.Builder // printed once saved (#1461)
	switch strings.ToLower(channel) {
	case "email":
		config.EmailEnabled = false
		_, _ = fmt.Fprintln(&done, "⏸️  Email notifications disabled")

	case "slack":
		config.SlackEnabled = false
		_, _ = fmt.Fprintln(&done, "⏸️  Slack notifications disabled")

	case "webhook":
		config.WebhookEnabled = false
		_, _ = fmt.Fprintln(&done, "⏸️  Webhook notifications disabled")

	case "cloudwatch":
		config.CloudWatchEnabled = false
		_, _ = fmt.Fprintln(&done, "⏸️  CloudWatch integration disabled")

	default:
		return fmt.Errorf("unknown channel: %s (supported: email, slack, webhook, cloudwatch)", channel)
	}

	if err := manager.UpdateAlertConfig(config); err != nil {
		return fmt.Errorf("failed to save alert configuration: %w", err)
	}
	termsafe.Print(done.String())

	return nil
}

// Helper functions

// parseSeverity returns the severity alerts test's --severity names. Any other
// value is a usage error (#1463); it used to send a warning-level alert.
func parseSeverity(severity string) (cost.BudgetAlertSeverity, error) {
	switch strings.ToLower(severity) {
	case "critical":
		return cost.SeverityCritical, nil
	case "warning":
		return cost.SeverityWarning, nil
	case "info":
		return cost.SeverityInfo, nil
	}
	return "", fmt.Errorf("%w: invalid --severity %q (must be info, warning or critical)", ErrUsage, severity)
}

// channelFlags are `alerts configure`'s flags, by the channels they configure.
var channelFlags = []struct {
	channels []string
	flags    []string
}{
	{[]string{"email"}, []string{"smtp-host", "smtp-port", "smtp-username", "smtp-password", "smtp-from", "smtp-use-tls", "recipients"}},
	{[]string{"slack", "webhook"}, []string{"webhook-url"}},
	{[]string{"slack"}, []string{"channel", "username"}},
	{[]string{"cloudwatch"}, []string{"namespace"}},
}

// refuseOtherChannelsFlags refuses, as a usage error, the flags given to
// `alerts configure channel` that configure only other channels (#2316).
// The command takes every channel's flags and reads only channel's, so the
// rest were dropped without a word: `alerts configure cloudwatch
// --smtp-host …` exited 0, and with --webhook-url said it isn't persisted.
func refuseOtherChannelsFlags(cmd *cobra.Command, channel string) error {
	channel = strings.ToLower(channel)
	for _, g := range channelFlags {
		if slices.Contains(g.channels, channel) {
			continue
		}
		if err := flagsApplyOnly(cmd, "to alerts configure "+strings.Join(g.channels, " or "),
			channelFlagsAsking(cmd, g.flags...)...); err != nil {
			return err
		}
	}
	return nil
}

// channelFlagsAsking returns those of names set on cmd's command line to a
// value other than the flag's default (#2893). A flag set to its default
// asks for nothing, so refuseOtherChannelsFlags takes it: --smtp-use-tls
// defaults to true, so --smtp-use-tls=true on cloudwatch is no request, and
// was refused, exit 2, while =false, plain SMTP, is one. askingFlags, which
// drops a boolean set to false, would have taken =false and refused =true.
func channelFlagsAsking(cmd *cobra.Command, names ...string) []string {
	var set []string
	for _, n := range names {
		if f := cmd.Flags().Lookup(n); f != nil && f.Changed && f.Value.String() != f.DefValue {
			set = append(set, n)
		}
	}
	return set
}

// validateAlertChannel refuses a channel the alerts commands don't have
// before the budget store is loaded (#1463). The refusal used to come after
// the load, and exited 1.
func validateAlertChannel(channel string) error {
	switch strings.ToLower(channel) {
	case "email", "slack", "webhook", "cloudwatch":
		return nil
	}
	return fmt.Errorf("%w: unknown channel %q (supported: email, slack, webhook, cloudwatch)", ErrUsage, channel)
}
