package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// NewFleetCmd is the control-side view over a ghostship fleet (#615). Agents write
// heartbeats (writers/<id>/status.json) on every backup cycle; these commands read
// them back. Read-only — it needs bucket read + list, never the agent's identity.
func NewFleetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fleet",
		Short: "Observe a ghostship fleet from the control side (read-only)",
		Long: `Inspect a fleet of unattended ghostship backup agents by reading the
heartbeats they write under writers/<id>/status.json.

These commands run on your control machine and only read the bucket — they do not
need any agent's write identity. See 'cargoship ghostship' for the agent side.`,
	}
	cmd.AddCommand(newFleetStatusCmd())
	cmd.AddCommand(newFleetMonitorCmd())
	cmd.AddCommand(newFleetLockStatusCmd())
	return cmd
}

func newFleetStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status S3_URL",
		Short: "Show the last-known status of every writer in a fleet",
		Long: `List every writer that has reported under the given fleet prefix, with the
cargoship version it runs (VERSION), the fleet config version it runs (CONFIG,
"-" for an agent run without a versioned config), how long ago it last checked
in, whether its most recent cycle was healthy, and its per-source counts. Upgrade
an agent whose VERSION is behind before re-signing its config with a newer
release.

S3_URL is the prefix the agents' writers/<id>/ prefixes are under, not a
writers/<id>/ sub-prefix itself. For agents run as 'ghostship run SOURCE_DIR
S3_URL' (or 'cargoship sync --writer-id'), that is the S3_URL they back up to.
Agents run with --config-url write their data and heartbeats at the bucket
root, s3://BUCKET/writers/<id>/, so give s3://BUCKET for them (#958). When a
prefix below the bucket root has no writers, the command says so and suggests
the bucket root (on stderr with --json).

A writer with objects under writers/<id>/ but no heartbeat, or one that
doesn't parse, is listed after the others as HEALTHY NO, with the reason, when
its newest object was written, and whether it has finished a backup. A new
writer is like this until its first backup ends; see 'fleet monitor' for when
it counts as stale. In --json such a writer has "heartbeat": "missing" or
"unparseable", "last_activity" and "completed_backup". These rows don't change
the exit code. A heartbeat that exists but can't be read (a fleet with a KMS
key needs kms:Decrypt on it) is reported after the others, and the command
exits 1.

Examples:
  cargoship fleet status s3://backups/nas
  cargoship fleet status s3://backups/nas --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, prefix, err := parseS3URL(args[0]) // #1118: the normalized prefix the agents write under
			if err != nil {
				return fmt.Errorf("%w: invalid S3 target %q: %w", ErrUsage, args[0], err) // #1309
			}
			profile, _ := cmd.Flags().GetString("profile")
			region, _ := cmd.Flags().GetString("region")

			// #986: --region, else AWS_REGION / the profile, else the bucket's.
			awsCfg, err := loadAWSConfigForProfile(cmd.Context(), profile, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}
			client := newS3Client(awsCfg)

			statuses, silent, unreadable, err := listWriterStatuses(cmd.Context(), client, bucket, prefix)
			if err != nil {
				return fmt.Errorf("list writer statuses: %w", err)
			}

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if err := enc.Encode(fleetStatusRows(statuses, silent)); err != nil {
					return err
				}
			} else if err := renderFleetTable(cmd, args[0], statuses, silent, time.Now()); err != nil {
				return err
			}
			writeEmptyFleetHint(cmd, asJSON, bucket, prefix, len(statuses)+len(silent), unreadable != nil)
			if unreadable != nil {
				return unreadable
			}
			return nil
		},
	}
	cmd.Flags().String("region", "", regionFlagUsage)
	cmd.Flags().String("profile", "", "AWS profile for the S3 target")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the fleet status as JSON")
	return cmd
}

// listWriterStatuses is fleet.ListWriterStatuses, each list sorted by writer
// id, with the writers whose heartbeat could not be read split out of the
// error, so the callers still show the ones that were read (#1212). unreadable
// is nil when every heartbeat was read.
func listWriterStatuses(ctx context.Context, client *s3.Client, bucket, prefix string) (
	statuses []fleet.WriterStatus, silent []fleet.SilentWriter, unreadable *fleet.UnreadableHeartbeatsError, err error) {
	statuses, silent, err = fleet.ListWriterStatuses(ctx, client, bucket, prefix)
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].WriterID < statuses[j].WriterID })
	sort.Slice(silent, func(i, j int) bool { return silent[i].WriterID < silent[j].WriterID })
	if errors.As(err, &unreadable) {
		return statuses, silent, unreadable, nil
	}
	return statuses, silent, nil, err
}

// fleetStatusRow is one writer in fleet status --json: its heartbeat as it
// was read, or, for a writer with no usable heartbeat (#1342), its id and what
// its objects show. The fields after the heartbeat's are omitted for a writer
// whose heartbeat was read, so those rows are as before.
type fleetStatusRow struct {
	fleet.WriterStatus
	// Heartbeat is "missing" or "unparseable" for a writer with no usable
	// heartbeat.
	Heartbeat string `json:"heartbeat,omitempty"`
	// LastActivity is when the writer's newest object was written.
	LastActivity *time.Time `json:"last_activity,omitempty"`
	// CompletedBackup reports whether the writer has finished a backup.
	CompletedBackup *bool `json:"completed_backup,omitempty"`
	// ListError is why the writer's objects couldn't be listed.
	ListError string `json:"list_error,omitempty"`
}

// fleetStatusRows returns the --json rows: the heartbeats, then the writers
// with no usable one.
func fleetStatusRows(statuses []fleet.WriterStatus, silent []fleet.SilentWriter) []fleetStatusRow {
	rows := make([]fleetStatusRow, 0, len(statuses)+len(silent))
	for _, st := range statuses {
		rows = append(rows, fleetStatusRow{WriterStatus: st})
	}
	for _, s := range silent {
		row := fleetStatusRow{WriterStatus: fleet.WriterStatus{WriterID: s.WriterID}, Heartbeat: "missing"}
		if s.Unparseable {
			row.Heartbeat = "unparseable"
		}
		if s.ListErr != nil {
			row.ListError = s.ListErr.Error()
		} else {
			last, completed := s.LastActivity, s.CompletedBackup
			row.LastActivity, row.CompletedBackup = &last, &completed
		}
		rows = append(rows, row)
	}
	return rows
}

// silentWriterDetail says, in one line, why a writer has no usable heartbeat
// and what its objects show: for the status table, the monitor's log and its
// alert.
func silentWriterDetail(s fleet.SilentWriter, now time.Time) string {
	what := "no heartbeat"
	switch {
	case s.WrongWriterID != "": // #1423
		what = fmt.Sprintf("unusable heartbeat: it names writer %q, not %q", s.WrongWriterID, s.WriterID)
	case s.Unparseable:
		what = "unparseable heartbeat"
	}
	if s.ListErr != nil {
		return fmt.Sprintf("%s; its objects could not be listed: %v", what, s.ListErr)
	}
	if !s.Unparseable && !s.CompletedBackup {
		what += ", no backup completed yet"
	}
	if s.LastActivity.IsZero() {
		return what + ", no objects found"
	}
	return fmt.Sprintf("%s, newest object written %s ago", what, humanizeAge(now.Sub(s.LastActivity)))
}

func newFleetMonitorCmd() *cobra.Command {
	var (
		threshold time.Duration
		interval  time.Duration
		once      bool
	)
	cmd := &cobra.Command{
		Use:   "monitor S3_URL",
		Short: "Watch a fleet and alert when a writer goes stale (#630)",
		Long: `Periodically read every writer's heartbeat under a fleet prefix and fire a
stale-writer alert for any writer that has not checked in within the freshness
threshold — a writer that is down, stuck, or offline can't report on itself, so this
runs on the control side. Each pass also evaluates budgets, so both fleet-freshness
and budget alerts go out through the same configured channels (see 'cargoship alerts').

S3_URL is as for 'fleet status': s3://BUCKET for agents run with --config-url.

A writer with objects under writers/<id>/ but no usable heartbeat (none, or one
that doesn't parse) can't report its freshness, so it is stale too, with one
exception. An agent writes its first heartbeat when its first backup ends, so a
new writer is in its first backup, not stale, while it has no heartbeat, no
completed backup, and has written an object within the threshold. Once its
uploads stop for longer than the threshold, it is stale.

Alerts are de-duplicated per writer by the alert cooldown; a writer alerts at most
once per cooldown window. With no alert channel configured, this still logs the fleet
state on every pass. Runs on an interval; --once does a single pass (for cron), and
exits 1 when a writer is stale or an alert or budget check fails.

Examples:
  cargoship fleet monitor s3://backups/nas --threshold 2h --interval 15m
  cargoship fleet monitor s3://backups/nas --once`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, prefix, err := parseS3URL(args[0]) // #1118: the normalized prefix the agents write under
			if err != nil {
				return fmt.Errorf("%w: invalid S3 target %q: %w", ErrUsage, args[0], err) // #1309
			}
			profile, _ := cmd.Flags().GetString("profile")
			region, _ := cmd.Flags().GetString("region")

			// #986: --region, else AWS_REGION / the profile, else the bucket's.
			awsCfg, err := loadAWSConfigForProfile(cmd.Context(), profile, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}
			client := newS3Client(awsCfg)

			// The Manager owns the notifier (built from the persisted alert config,
			// #634); alerting is its whole purpose here, so a load failure is fatal.
			mgr, mErr := loadCostManagerWithRegion(cmd.Context(), awsCfg.Region)
			if mErr != nil {
				return fmt.Errorf("load cost manager (needed for alerting): %w", mErr)
			}

			logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil)).With("component", "fleet-monitor")

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			check := func(ctx context.Context) error {
				statuses, silent, unreadable, lErr := listWriterStatuses(ctx, client, bucket, prefix)
				if lErr != nil {
					logger.Error("failed to list writer statuses", "err", lErr)
					return lErr
				}
				// #1212: a writer whose heartbeat can't be read (no kms:Decrypt on
				// the fleet key) can't be checked for staleness; it fails the pass.
				var unreadableErr error
				if unreadable != nil {
					unreadableErr = unreadable
					for id, rerr := range unreadable.Writers {
						logger.Error("writer heartbeat unreadable", "writer_id", id, "err", rerr)
					}
				}
				now := time.Now()
				stale, alertFailures := 0, 0
				for _, st := range statuses {
					age := now.Sub(st.UpdatedAt)
					if age > threshold {
						stale++
						logger.Warn("writer stale", "writer_id", st.WriterID, "host", st.Hostname, "age", humanizeAge(age))
						if aErr := mgr.NotifyStaleWriter(ctx, st.WriterID, age, threshold); aErr != nil {
							alertFailures++
							logger.Error("failed to send stale-writer alert", "writer_id", st.WriterID, "err", aErr)
						}
						continue
					}
					logger.Info("writer ok", "writer_id", st.WriterID, "age", humanizeAge(age), "healthy", st.Healthy())
				}
				// #1342: a writer with data but no usable heartbeat can't show it
				// is fresh, so it is stale unless it is still in its first backup.
				for _, s := range silent {
					detail := silentWriterDetail(s, now)
					if s.InFirstBackup(now, threshold) {
						logger.Info("writer starting: first backup in progress, no heartbeat yet", "writer_id", s.WriterID, "detail", detail)
						continue
					}
					stale++
					logger.Warn("writer stale: no usable heartbeat", "writer_id", s.WriterID, "detail", detail)
					var age time.Duration
					if !s.LastActivity.IsZero() {
						age = now.Sub(s.LastActivity)
					}
					if aErr := mgr.NotifySilentWriter(ctx, s.WriterID, detail, age, threshold); aErr != nil {
						alertFailures++
						logger.Error("failed to send stale-writer alert", "writer_id", s.WriterID, "err", aErr)
					}
				}
				writers := len(statuses) + len(silent)
				logger.Info("fleet check complete", "writers", writers, "stale", stale)
				// Evaluate budgets through the same notifier so one monitor loop covers
				// both fleet-freshness and budget alerting.
				bErr := mgr.MonitorBudgets(ctx)
				if bErr != nil {
					logger.Error("budget monitoring failed", "err", bErr)
				}
				// #1045: --once is for cron, and it exited 0 whatever it found. A
				// pass that found a stale writer, or couldn't alert, fails. (The
				// interval loop logs and carries on.)
				return errors.Join(fleetCheckError(stale, writers, alertFailures, bErr), unreadableErr)
			}

			if !once {
				logger.Info("fleet monitor started", "threshold", threshold.String(), "interval", interval.String())
			}
			return runLoop(ctx, interval, once, check)
		},
	}
	cmd.Flags().DurationVar(&threshold, "threshold", 2*time.Hour, "Age since last check-in after which a writer is considered stale")
	cmd.Flags().DurationVar(&interval, "interval", 15*time.Minute, "How often to check the fleet")
	cmd.Flags().BoolVar(&once, "once", false, "Run a single check and exit (for cron / testing)")
	cmd.Flags().String("region", "", regionFlagUsage)
	cmd.Flags().String("profile", "", "AWS profile for the S3 target")
	return cmd
}

func newFleetLockStatusCmd() *cobra.Command {
	var (
		asJSON bool
		failOn string // #1308
	)
	cmd := &cobra.Command{
		Use:   "lock-status S3_URL",
		Short: "Audit a fleet bucket's immutability posture (versioning, Object Lock, lifecycle hygiene)",
		Long: `Report whether a fleet bucket can resist a stolen delete-capable credential and
whether failed-upload hygiene is in place — read-only, it never changes the bucket.

Because the ghostship agent is delete-free by design, the ransomware backstop lives in
the bucket itself: S3 Versioning + Object Lock protect history even if a delete-capable
credential is compromised, and a lifecycle AbortIncompleteMultipartUpload rule cleans up
failed uploads the agent won't. This command checks all three and suggests remediation.

S3_URL is as for 'fleet status' (s3://BUCKET for --config-url agents). Object Lock and versioning are
bucket-level. The lifecycle check passes only for an enabled AbortIncompleteMultipartUpload
rule that covers the agents' <base>/writers/ prefix, with no tag or size filter; a rule
scoped to other objects doesn't clean up the writers' uploads.

Exit codes, for cron and CI: 0 when no finding is CRITICAL, 1 when one is (or the
audit can't run at all), 2 for a usage error. WARN and UNKNOWN (a check that couldn't
complete, e.g. access denied) exit 0 unless --fail-on lowers the bar: --fail-on unknown
also fails on UNKNOWN, and --fail-on warn on any finding that isn't OK. The report is
printed, or written to stdout with --json, whatever the exit code.

Examples:
  cargoship fleet lock-status s3://backups/nas
  cargoship fleet lock-status s3://backups/nas --json
  cargoship fleet lock-status s3://backups/nas --fail-on warn   # CI: fail on anything not OK`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			threshold, ok := lockStatusFailOn(failOn)
			if !ok {
				return fmt.Errorf("%w: --fail-on must be critical, unknown or warn, got %q", ErrUsage, failOn)
			}
			bucket, base, err := parseS3URL(args[0]) // #1029: the lifecycle check is scoped to <base>/writers/
			if err != nil {
				return fmt.Errorf("%w: invalid S3 target %q: %w", ErrUsage, args[0], err) // #1309
			}
			profile, _ := cmd.Flags().GetString("profile")
			region, _ := cmd.Flags().GetString("region")

			// #986: --region, else AWS_REGION / the profile, else the bucket's.
			awsCfg, err := loadAWSConfigForProfile(cmd.Context(), profile, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}
			client := newS3Client(awsCfg)

			report, err := fleet.AuditBucketImmutability(cmd.Context(), client, bucket, base)
			if err != nil {
				return fmt.Errorf("audit bucket immutability: %w", err)
			}

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if err := enc.Encode(report); err != nil {
					return fmt.Errorf("write report: %w", err)
				}
			} else {
				renderLockStatus(cmd, report)
			}
			return lockStatusVerdict(report, threshold, failOn)
		},
	}
	cmd.Flags().String("region", "", regionFlagUsage)
	cmd.Flags().String("profile", "", "AWS profile for the S3 target")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the posture report as JSON")
	cmd.Flags().StringVar(&failOn, "fail-on", "critical",
		"Lowest severity that exits 1: critical, unknown (a check that couldn't complete) or warn")
	return cmd
}

// lockStatusFailOn returns the lowest severity that fails the audit for a
// --fail-on level (#1308), and whether the level is one.
func lockStatusFailOn(level string) (fleet.Severity, bool) {
	switch level {
	case "critical":
		return fleet.SevCritical, true
	case "unknown":
		return fleet.SevUnknown, true
	case "warn":
		return fleet.SevWarn, true
	default:
		return fleet.SevOK, false
	}
}

// lockStatusVerdict is lock-status's exit status: an error naming every
// finding at threshold or worse, or nil. It used to exit 0 whatever the
// report said, so a cron or CI job never saw a CRITICAL bucket (#1308).
func lockStatusVerdict(report fleet.ImmutabilityReport, threshold fleet.Severity, failOn string) error {
	failing := report.AtLeast(threshold)
	if len(failing) == 0 {
		return nil
	}
	parts := make([]string, len(failing))
	for i, f := range failing {
		parts[i] = fmt.Sprintf("%s is %s (%s)", f.Check, f.Severity, f.Summary)
	}
	what := fmt.Sprintf("%d CRITICAL finding(s)", len(failing))
	if threshold != fleet.SevCritical {
		what = fmt.Sprintf("%d finding(s) at %s or worse (--fail-on %s)", len(failing), threshold, failOn)
	}
	return fmt.Errorf("fleet bucket %s: %s: %s", report.Bucket, what, strings.Join(parts, "; "))
}

// fleetCheckError is the result of one monitor pass: nil when every writer is
// fresh and every alert and budget check went through.
func fleetCheckError(stale, writers, alertFailures int, budgetErr error) error {
	var problems []string
	if stale > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d writer(s) stale", stale, writers))
	}
	if alertFailures > 0 {
		problems = append(problems, fmt.Sprintf("%d stale-writer alert(s) failed to send", alertFailures))
	}
	if budgetErr != nil {
		problems = append(problems, fmt.Sprintf("budget monitoring failed: %v", budgetErr))
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("fleet check: %s", strings.Join(problems, "; "))
}

// renderLockStatus prints the posture table, an overall rollup, and remediation for
// any non-OK finding.
func renderLockStatus(cmd *cobra.Command, report fleet.ImmutabilityReport) {
	out := cmd.OutOrStdout()
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "CHECK\tSTATUS\tDETAIL")
	for _, f := range report.Findings {
		detail := f.Detail
		if detail == "" {
			detail = f.Summary
		} else {
			detail = f.Summary + " — " + detail
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", f.Check, f.Severity, detail)
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintf(out, "\nOverall: %s\n", report.Worst())

	var remediations []fleet.ImmutabilityFinding
	for _, f := range report.Findings {
		if f.Severity != fleet.SevOK && f.Remediation != "" {
			remediations = append(remediations, f)
		}
	}
	if len(remediations) > 0 {
		_, _ = fmt.Fprintln(out, "\nRemediation:")
		for _, f := range remediations {
			_, _ = fmt.Fprintf(out, "  %s: %s\n", f.Check, f.Remediation)
		}
	}
}

// renderFleetTable prints a one-row-per-writer table: the heartbeats, then the
// writers with no usable one (#1342). now is injectable so the age column is
// deterministic in tests.
func renderFleetTable(cmd *cobra.Command, target string, statuses []fleet.WriterStatus, silent []fleet.SilentWriter, now time.Time) error {
	out := cmd.OutOrStdout()
	if len(statuses) == 0 && len(silent) == 0 {
		_, _ = fmt.Fprintf(out, "No writers have reported under %s.\n", target)
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "WRITER\tHOST\tVERSION\tCONFIG\tAGE\tHEALTHY\tSOURCES\tLAST ERROR")
	for _, st := range statuses {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			orDash(st.WriterID), orDash(st.Hostname), orDash(st.CargoshipVersion), configVersionLabel(st.ConfigVersion),
			humanizeAge(now.Sub(st.UpdatedAt)), healthLabel(st.Healthy()), len(st.Sources), orDash(firstSourceError(st.Sources)))
	}
	// A writer with no usable heartbeat (#1342) has no known host, version,
	// config, age or sources.
	for _, s := range silent {
		_, _ = fmt.Fprintf(tw, "%s\t-\t-\t-\t-\t%s\t-\t%s\n", orDash(s.WriterID), healthLabel(false), silentWriterDetail(s, now))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("render fleet table: %w", err)
	}
	return nil
}

// configVersionLabel renders a heartbeat's config_version for the CONFIG
// column: "v7", or a dash for an agent with no versioned fleet config (flag
// mode, or a config without a version field).
func configVersionLabel(v int) string {
	if v <= 0 {
		return "-"
	}
	return fmt.Sprintf("v%d", v)
}

// bucketRootHint is printed when fleet status finds no writers under a prefix
// below the bucket root (#706). Agents run with --config-url write their
// heartbeats at s3://BUCKET/writers/<id>/ whatever their config URL's prefix
// (#958), so `fleet status` given the URL from `ghostship init` finds nothing.
// Empty at the bucket root itself.
func bucketRootHint(bucket, prefix string) string {
	if strings.Trim(prefix, "/") == "" {
		return ""
	}
	return fmt.Sprintf("Agents run with --config-url report at the bucket root, not under the config URL's prefix (#958). To list them:\n  cargoship fleet status s3://%s\n", bucket)
}

// writeEmptyFleetHint prints bucketRootHint after a fleet status that listed
// no writers (#706): on stdout under the table, on stderr with --json so
// stdout stays parseable. Not when some heartbeats exist but couldn't be
// read: the prefix is right then.
func writeEmptyFleetHint(cmd *cobra.Command, asJSON bool, bucket, prefix string, listed int, unreadable bool) {
	if listed > 0 || unreadable {
		return
	}
	hint := bucketRootHint(bucket, prefix)
	if hint == "" {
		return
	}
	w := cmd.OutOrStdout()
	if asJSON {
		w = cmd.ErrOrStderr()
	}
	_, _ = fmt.Fprint(w, hint)
}

func healthLabel(ok bool) string {
	if ok {
		return "yes"
	}
	return "NO"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// firstSourceError returns the first non-OK source's error, for the summary column.
func firstSourceError(sources []fleet.SourceStatus) string {
	for _, s := range sources {
		if !s.OK && s.LastError != "" {
			return s.LastError
		}
	}
	return ""
}

// humanizeAge renders a heartbeat age compactly (2m, 3h, 5d). A negative age (clock
// skew: the writer's clock is ahead) collapses to "0s" rather than a confusing sign.
func humanizeAge(d time.Duration) string {
	if d < 0 {
		return "0s"
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
