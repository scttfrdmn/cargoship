package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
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

// fleetStatusLong is fleet status's help.
const fleetStatusLong = `List every writer that has reported under the given fleet prefix, with its
host (HOST), the start of the instance id its agent draws each time it starts
(INSTANCE; --json has the whole instance_id), the cargoship version it runs
(VERSION), the fleet config version it runs (CONFIG, "-" for an agent run
without a versioned config), how long ago it last checked in (AGE), whether it
is healthy (HEALTHY), how many sources it backs up (SOURCES), how many
unfinished uploads its failed cycles left (UNFINISHED, below), and how many
resume states of failed cycles it holds (HELD, below). Upgrade an
agent whose VERSION is behind before re-signing its config with a newer
release. An INSTANCE that changes between runs is a restart; one that flips
between two values is two agents running as one writer (see 'fleet monitor').

A writer is HEALTHY NO when a source failed its last cycle, its heartbeat lists
no sources, its last config pull was refused (a config_error: it runs the last
config it adopted), or its clock ran ahead of S3's (below). LAST ERROR is the
first that applies of: the clock skew, a failing source's error ("source PATH
failed" when it left none), the refused config pull, a source's warning
("warning: ...", for a writer that is still healthy, such as a cycle that left
files out, which 'fleet monitor' alerts on), and a source's note
("note: ..."). A note is a standing condition that needs no action now, such
as a manifest cache entry written before v0.52.0 that records no chain, until
it expires: it never makes a writer HEALTHY NO, and 'fleet monitor' doesn't
warn or alert on it. In --json a source's note is "note", kept beside its
"warning". The table shows what a writer wrote with characters that don't
print dropped; --json has it as written.

AGE is from the earlier of the heartbeat's updated_at, on the writer's clock,
and when S3 stored it, on S3's (#1418). A writer whose clock ran more than 5m
ahead of S3's is HEALTHY NO, with the skew as its LAST ERROR. In --json,
"stored_at" is when S3 stored the heartbeat.

A writer whose AGE is over --threshold (default 2h), or over twice the cycle
its heartbeat reports when that is longer, is stale, as 'fleet monitor' judges
it: HEALTHY "NO (stale)", whatever its last heartbeat says (#2207). In --json,
"stale" is true for it, and false for a writer that checked in on time.

A cycle that fails keeps what it stored, since a writer can't delete, and its
local resume state, which HELD counts: 'cargoship resume' can finish it. The
agent never resumes it. Once a later cycle of the same watch path completes,
or once more than 3 have failed in a row, the agent removes the older states,
but not one saved in the last 15m, as a resume that is running saves it, and
their uploads are UNFINISHED: each has no final manifest, and its objects stay
billed until 'cargoship delete s3://BUCKET/PREFIX/uploads/<id>' removes them.
In --json, "failed_cycle_states" is HELD, "unfinished_upload_count" counts the
UNFINISHED, and "unfinished_uploads" names the newest 100. The agent stops
reporting an upload once nothing is left under it, or it has a final manifest,
checking 25 at its first cycle and daily after (#1907). A writer with no
usable heartbeat reports neither: "-", with neither field in --json.

S3_URL is the prefix the agents' writers/<id>/ prefixes are under, not a
writers/<id>/ sub-prefix itself. For agents run as 'ghostship run SOURCE_DIR
S3_URL' (or 'cargoship sync --writer-id'), that is the S3_URL they back up to.
Agents run with --config-url write their data and heartbeats at the bucket
root, s3://BUCKET/writers/<id>/, so give s3://BUCKET for them (#958). When a
prefix below the bucket root has no writers, the command says so and suggests
the bucket root (on stderr with --json).

A writer with objects under writers/<id>/ but no heartbeat, or one that
doesn't parse or names another writer, is listed after the others as HEALTHY
NO, with the reason, when its newest object was written, and whether it has
finished a backup. A new writer is like this until its first backup ends; see
'fleet monitor' for when it counts as stale. In --json such a writer has
"heartbeat": "missing", "unparseable", or "wrong_writer_id" (with
"heartbeat_writer_id", the writer it names), "last_activity" and
"completed_backup", and no "updated_at". An object under a writer where a
release before v0.58.0 stored its uploads (writers/<id>//uploads/) is named,
as the format floor refuses it, and isn't counted a backup; in --json,
"pre_floor_upload" (#3167). A writer whose last cycle S3 denied the listing
of one key in those trees, or in its rooted twin (/writers/<id>/), has a
warning naming the s3:ListBucket grant it needs and the one statement of the
writer policy v0.58.0 emits that grants it, to add to the writer's policy, and
in --json "pre_floor_unchecked", the prefixes denied.
A writer id is the one its key names, and a key
under writers/ whose id no agent can have (one 'ghostship run --writer-id'
would refuse) is listed so too, as HEALTHY NO, with its id made printable and
why it was refused (#2305). Its heartbeat isn't used. In --json it has
"heartbeat": "invalid_writer_id" and "invalid_writer_id", the reason. These
rows don't change the exit code. A heartbeat that exists but can't be read (a
fleet with a KMS key needs kms:Decrypt on it) is reported after the others,
and the command exits 1.

Examples:
  cargoship fleet status s3://backups/nas
  cargoship fleet status s3://backups/nas --json`

func newFleetStatusCmd() *cobra.Command {
	var (
		asJSON    bool
		threshold time.Duration
	)
	cmd := &cobra.Command{
		Use:   "status S3_URL",
		Short: "Show the last-known status of every writer in a fleet",
		Long:  fleetStatusLong,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if threshold <= 0 { // as fleet monitor's (#1650)
				return fmt.Errorf("%w: --threshold must be positive, got %s", ErrUsage, threshold)
			}
			bucket, prefix, err := parseFleetURL(args[0]) // #1118, #1611: the normalized prefix the agents write under
			if err != nil {
				return fleetURLUsage(fmt.Sprintf("S3 target %q", args[0]), err) // #1309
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

			if err := writeFleetStatus(cmd, asJSON, args[0], statuses, silent, threshold); err != nil {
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
	cmd.Flags().String("profile", "", "AWS profile for the S3 target"+awsProfileNote)
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the fleet status as JSON")
	cmd.Flags().DurationVar(&threshold, "threshold", fleet.DefaultStaleThreshold,
		"Age since last check-in after which a writer is stale (HEALTHY NO (stale)), or twice the cycle its heartbeat reports when that is longer, as for fleet monitor")
	return cmd
}

// listWriterStatuses is fleet.ListWriterStatuses, each list sorted by writer
// id, with the writers whose heartbeat could not be read split out of the
// error, so the callers still show the ones that were read (#1212). unreadable
// is nil when every heartbeat was read.
func listWriterStatuses(ctx context.Context, client *s3.Client, bucket, prefix string) (
	statuses []fleet.WriterStatus, silent []fleet.SilentWriter, unreadable *fleet.UnreadableHeartbeatsError, err error) {
	statuses, silent, err = fleet.ListWriterStatuses(ctx, client, bucket, prefix)
	if errors.As(err, &unreadable) {
		err = nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	statuses, silent, unreadable = flagInvalidWriterIDs(statuses, silent, unreadable)
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].WriterID < statuses[j].WriterID })
	sort.Slice(silent, func(i, j int) bool { return silent[i].WriterID < silent[j].WriterID })
	return statuses, silent, unreadable, nil
}

// flagInvalidWriterIDs moves each writer whose id pipeline.SanitizeWriterID
// refuses to the writers with no usable heartbeat, with InvalidID set and
// its id made printable (#2305). A writer id is the S3 key's, and no agent
// can have such an id, so a principal that can write elsewhere under
// writers/ wrote the key. Listed as it was, its id reached the status table,
// with a terminal escape or a newline in it, and the Subject: of the alert
// email, where a newline added a header. Its heartbeat isn't used: it would
// show a writer that doesn't exist as healthy. unreadable is nil when no
// valid writer's heartbeat was unreadable.
func flagInvalidWriterIDs(statuses []fleet.WriterStatus, silent []fleet.SilentWriter,
	unreadable *fleet.UnreadableHeartbeatsError) ([]fleet.WriterStatus, []fleet.SilentWriter, *fleet.UnreadableHeartbeatsError) {
	invalid := func(id string) (fleet.SilentWriter, bool) {
		if _, err := pipeline.SanitizeWriterID(id); err != nil {
			return fleet.SilentWriter{WriterID: printable(id), InvalidID: err}, true
		}
		return fleet.SilentWriter{}, false
	}
	var flagged []fleet.SilentWriter
	keptStatuses := make([]fleet.WriterStatus, 0, len(statuses))
	for _, st := range statuses {
		if s, bad := invalid(st.WriterID); bad {
			flagged = append(flagged, s)
			continue
		}
		keptStatuses = append(keptStatuses, st)
	}
	keptSilent := make([]fleet.SilentWriter, 0, len(silent))
	for _, sw := range silent {
		if s, bad := invalid(sw.WriterID); bad {
			flagged = append(flagged, s)
			continue
		}
		keptSilent = append(keptSilent, sw)
	}
	if unreadable != nil {
		for id := range unreadable.Writers {
			if s, bad := invalid(id); bad {
				flagged = append(flagged, s)
				delete(unreadable.Writers, id)
			}
		}
		if len(unreadable.Writers) == 0 {
			unreadable = nil
		}
	}
	return keptStatuses, append(keptSilent, flagged...), unreadable
}

// fleetStatusRow is one writer in fleet status --json: its heartbeat as it
// was read, or, for a writer with no usable heartbeat (#1342), its id and what
// its objects show. The fields after the heartbeat's are omitted for a writer
// whose heartbeat was read, so those rows are as before.
type fleetStatusRow struct {
	fleet.WriterStatus
	// HeartbeatStoredAt is when S3 stored the heartbeat, its LastModified
	// (#1418): updated_at is on the writer's clock, this is on S3's.
	HeartbeatStoredAt *time.Time `json:"stored_at,omitempty"`
	// Stale reports whether the writer has gone longer than the stale
	// threshold without checking in, as fleet monitor judges it (#2207). It
	// is set for each writer whose heartbeat was read.
	Stale *bool `json:"stale,omitempty"`
	// Heartbeat is "missing", "unparseable" or "wrong_writer_id" for a writer
	// with no usable heartbeat.
	Heartbeat string `json:"heartbeat,omitempty"`
	// HeartbeatWriterID is the writer a "wrong_writer_id" heartbeat names: one
	// under writers/<id>/ that names another writer parses, but isn't used
	// (#1423, #1592).
	HeartbeatWriterID string `json:"heartbeat_writer_id,omitempty"`
	// LastActivity is when the writer's newest object was written.
	LastActivity *time.Time `json:"last_activity,omitempty"`
	// CompletedBackup reports whether the writer has finished a backup.
	CompletedBackup *bool `json:"completed_backup,omitempty"`
	// ListError is why the writer's objects couldn't be listed.
	ListError string `json:"list_error,omitempty"`
	// PreFloorUpload is the format floor's refusal of an object found under
	// the writer where a release before v0.58.0 stored its uploads and no
	// release since reads them (#3167).
	PreFloorUpload string `json:"pre_floor_upload,omitempty"`
	// InvalidWriterID is why the writer id its key names is one no agent
	// can have, for a "heartbeat": "invalid_writer_id" row (#2305).
	InvalidWriterID string `json:"invalid_writer_id,omitempty"`
	// UnfinishedUploadCount is the heartbeat's count of unfinished uploads,
	// 0 included, over the one it embeds. #3171 review: nil, and omitted,
	// for a writer with no usable heartbeat, which reported none: the
	// embedded count, a plain value, said 0 there, where the table shows a
	// dash.
	UnfinishedUploadCount *int `json:"unfinished_upload_count,omitempty"`
}

// fleetStatusRows returns the --json rows: the heartbeats, each stale or not
// as of now against threshold (#2207), then the writers with no usable one.
func fleetStatusRows(statuses []fleet.WriterStatus, silent []fleet.SilentWriter, now time.Time,
	threshold time.Duration) []fleetStatusRow {
	rows := make([]fleetStatusRow, 0, len(statuses)+len(silent))
	for _, st := range statuses {
		stale := st.Stale(now, threshold)
		count := st.UnfinishedUploadCount
		row := fleetStatusRow{WriterStatus: st, Stale: &stale, UnfinishedUploadCount: &count}
		if !st.StoredAt.IsZero() {
			stored := st.StoredAt
			row.HeartbeatStoredAt = &stored
		}
		rows = append(rows, row)
	}
	for _, s := range silent {
		row := fleetStatusRow{WriterStatus: fleet.WriterStatus{WriterID: s.WriterID}, Heartbeat: "missing"}
		if s.InvalidID != nil { // #2305: nothing under it was looked at
			row.Heartbeat, row.InvalidWriterID = "invalid_writer_id", s.InvalidID.Error()
			rows = append(rows, row)
			continue
		}
		switch {
		case s.WrongWriterID != "": // #1592: it parses, so it isn't "unparseable"
			row.Heartbeat, row.HeartbeatWriterID = "wrong_writer_id", s.WrongWriterID
		case s.Unparseable:
			row.Heartbeat = "unparseable"
		}
		if s.PreFloor != nil {
			row.PreFloorUpload = s.PreFloor.Error()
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
	if s.InvalidID != nil { // #2305
		return printable(fmt.Sprintf("not a valid writer id, so no agent wrote under it, and its heartbeat isn't used: %v", s.InvalidID))
	}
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
		if s.FirstBackupCrashLoop() { // #1614: a crash loop
			what += fmt.Sprintf(": its first backup started %d times and none finished, so the agent may be "+
				"crash-looping (check its log)", s.UnfinishedUploads)
		}
	}
	if s.LastActivity.IsZero() {
		return what + ", no objects found"
	}
	what = fmt.Sprintf("%s, newest object written %s ago", what, humanizeAge(now.Sub(s.LastActivity)))
	if s.PreFloor != nil { // #3167: not read, nor counted a backup
		what += "; " + printable(s.PreFloor.Error())
	}
	return what
}

func newFleetMonitorCmd() *cobra.Command {
	var (
		threshold   time.Duration
		interval    time.Duration
		minInterval time.Duration
		once        bool
		allowEmpty  bool
	)
	cmd := &cobra.Command{
		Use:   "monitor S3_URL",
		Short: "Watch a fleet and alert when a writer goes stale or unhealthy (#630)",
		Long: `Periodically read every writer's heartbeat under a fleet prefix and fire a
stale-writer alert for any writer that has not checked in within the freshness
threshold — a writer that is down, stuck, or offline can't report on itself, so this
runs on the control side. Each pass also evaluates budgets, so both fleet-freshness
and budget alerts go out through the same configured channels (see 'cargoship alerts').

S3_URL is as for 'fleet status': s3://BUCKET for agents run with --config-url.

A writer with objects under writers/<id>/ but no usable heartbeat (none, or one
that doesn't parse, or an id no agent can have, #2305) can't report its
freshness, so it is stale too, with one exception. An agent writes its first heartbeat when its first backup ends, so a
new writer is in its first backup, not stale, while it has no heartbeat, no
completed backup, and has written an object within the threshold. Once its
uploads stop for longer than the threshold, it is stale. A first backup can't
resume, so each restart starts another upload. Two restarts (a reboot and a
container update) are tolerated; a writer with four or more uploads and no
final manifest, the one in progress and three restarts, is stale whatever
their age, as the agent may be crash-looping (#1614).

A writer's age is taken from the earlier of the heartbeat's updated_at, on the
writer's clock, and when S3 stored it, on S3's, so a writer whose clock runs
ahead can't look fresh (#1418).

A writer whose heartbeat reports a cycle longer than half the threshold is
given twice its cycle instead, at most 7 days, so one that backs up every 6h
isn't stale between cycles (#1612). The cycle is its signed config's
scan_interval (scan_interval_seconds), or, for an agent with no signed
config, the cycle it runs (cycle_interval_seconds). An agent before v0.52.0
reports neither, so for such a fleet give --threshold more than its longest
scan_interval.

A writer that checks in on time can still be failing, so a fresh heartbeat is
checked too, and alerted on as unhealthy (#1420), when:
  - it reports a config_error: its last config pull was refused, and it runs
    the last config it adopted;
  - a source has had no successful backup for longer than the threshold, or
    has none recorded (an agent records successes only since it started);
  - it lists no sources;
  - its clock ran more than 5m ahead of S3's when it wrote the heartbeat.
A source that failed its last cycle but succeeded within the threshold is
logged as degraded, not alerted on.

A writer that isn't unhealthy, but whose last cycle warned, is alerted on as
warned (#2327): a source's cycle worked around a problem without failing, such
as files it left out because they vanished or changed while it read them
(#1766), which the next cycle stores unless they change again. 'fleet status'
shows such a writer HEALTHY yes, with the warning as its LAST ERROR (amber). A
writer's config_warning (#1612), which says why it doesn't cycle on the
interval it was given, is logged, not alerted on, and so is a source's note.

Without --once, the monitor remembers the instance_id each writer's heartbeat
carries, which an agent draws each time it starts (#1613). A new one is logged
as a restart. One that comes back after another is two agents running as one
writer, taking turns writing its heartbeat, so the writer is alerted on, and
stays unhealthy until the threshold has passed since one last came back. The
monitor sees only the heartbeat that is there when a pass reads it, so whether
it notices two agents depends on when it samples: it must read one agent's
heartbeat, then the other's, then the first's again. Two agents that write at
nearly the same time, or a monitor that checks much less often than they
cycle, can go unnoticed for a long time: an alert means two agents, but no
alert doesn't mean one.

--interval is how often the monitor checks the fleet, 1m or more: a shorter
one is raised to 1m, with a warning. A --once run makes one pass, so it
refuses --interval, exit 2 (#2316).

A pass that finds no writer at all fails and alerts too (#1421): the URL is
usually wrong. For a prefix below the bucket root it prints the bucket-root
URL that --config-url agents report under. --allow-empty accepts an empty
fleet, for one whose agents haven't reported yet.

The monitor can't check a writer it can't read, so it alerts on that too
(#2304), with or without --once:
  - a writer whose heartbeat exists but can't be read: for lack of
    s3:GetObject on writers/<id>/status.json or, for a fleet with a KMS key,
    kms:Decrypt on that key (#1212), or for another error, such as throttling;
  - a pass whose listing of the writers fails, such as with no s3:ListBucket.
    Such a pass still checks the budgets.
An alert names the permission only when AWS refused the request (AccessDenied);
for any other error it names the error. It alerts as well on a pass whose
budget check fails (#2352): the budget store can't be read, a budget can't be
checked, or a budget alert failed to send, so no budget alert would go out.
Each pass logs "fleet check complete" with how many writers it found, and how
many were stale, unhealthy, unreadable and warned.

Alerts are de-duplicated by the alert cooldown: a writer alerts at most once per
cooldown window for each condition. The cooldown is kept in a file in this host's
data directory, so --once runs from cron share it; it is per host or container, and
one whose data directory isn't kept starts each run with none. With no alert channel
configured, this still logs the fleet
state on every pass. Runs on an interval; --once does a single pass (for cron), and
exits 1 when a writer is stale, unhealthy, unreadable or warned, the writers
can't be listed, no writer is found, or an alert or budget check fails.

Examples:
  cargoship fleet monitor s3://backups/nas --threshold 2h --interval 15m
  cargoship fleet monitor s3://backups/nas --once`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, prefix, err := parseFleetURL(args[0]) // #1118, #1611: the normalized prefix the agents write under
			if err != nil {
				return fleetURLUsage(fmt.Sprintf("S3 target %q", args[0]), err) // #1309
			}
			profile, _ := cmd.Flags().GetString("profile")
			region, _ := cmd.Flags().GetString("region")
			// #2316: --once makes one pass, so an --interval given with it was
			// accepted and never used. It's refused, as ghostship run's is.
			if once {
				if err := flagsApplyOnly(cmd, "without --once: a --once run makes one pass, and doesn't repeat it (#2316)",
					"interval"); err != nil {
					return err
				}
			}
			// #1650: time.NewTicker panicked on a non-positive --interval after
			// the first pass, and a non-positive --threshold made every writer stale.
			// --threshold judges a --once pass too, so it is checked either way.
			if !once && interval <= 0 {
				return fmt.Errorf("%w: --interval must be positive, got %s (#1650)", ErrUsage, interval)
			}
			if threshold <= 0 {
				return fmt.Errorf("%w: --threshold must be positive, got %s (#1650)", ErrUsage, threshold)
			}
			// #1613 review: --interval 1ms ran each pass straight after the last.
			// One below the minimum is raised to it, as ghostship run's is
			// (#1612). The hidden --min-interval is for tests: below the
			// minimum, only the test harness may set it (#1663 review). Both
			// before AWS config and the cost manager load (#1664 review).
			if err := checkMinInterval(minInterval, minMonitorInterval); err != nil {
				return err
			}
			logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil)).With("component", "fleet-monitor")
			if !once && interval < minInterval {
				logger.Warn("--interval is below the minimum, so the fleet is checked at the minimum",
					"requested", interval.String(), "interval", minInterval.String())
				interval = minInterval
			}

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

			// #2613: signalHandler, as the uploads catch signals, reports the
			// one that stopped it, so a --once check it stopped exits 130 or
			// 143 (fleetMonitorStopped).
			ctx, caught, stopSignals := signalHandler(cmd.Context())
			defer stopSignals()

			// #1613: each writer's instance ids, across this monitor's passes.
			instances := newInstanceTracker()
			// Evaluate budgets through the same notifier so one monitor loop covers
			// both fleet-freshness and budget alerting.
			monitorBudgets := func(ctx context.Context) error {
				bErr := mgr.MonitorBudgets(ctx)
				if bErr == nil {
					// The #2352 review: a check that works cuts the failed
					// check's cooldown to an hour from its last alert, so a
					// new failure alerts within the hour.
					mgr.BudgetCheckRecovered(args[0])
					return nil
				}
				logger.Error("budget monitoring failed", "err", bErr)
				if ctx.Err() != nil || errors.Is(bErr, context.Canceled) {
					return bErr // stopping: it failed for that
				}
				// #2352: and it is alerted on, as a failed listing is (#2304):
				// without --once a pass's error is only logged, so a budget
				// store that stopped loading stopped every budget alert, and
				// nobody was told.
				if aErr := mgr.NotifyBudgetCheckFailed(ctx, args[0], bErr, threshold); aErr != nil {
					logger.Error("failed to send failed-budget-check alert", "target", args[0], "err", aErr)
					return fmt.Errorf("%w (and its alert failed to send: %w)", bErr, aErr)
				}
				return bErr
			}
			check := func(ctx context.Context) error {
				statuses, silent, unreadable, lErr := listWriterStatuses(ctx, client, bucket, prefix)
				if ctx.Err() != nil {
					if lErr != nil || unreadable != nil {
						// Stopping (SIGINT, SIGTERM): a read that failed failed for
						// that, so it isn't alerted on as the fleet's.
						return ctx.Err()
					}
					// #2304 review: the listing completed before the stop, so
					// the writers it read are still judged, and their alerts
					// sent on a context the stop doesn't cancel, for at most
					// fleetStopAlertTimeout.
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), fleetStopAlertTimeout)
					defer cancel()
				}
				if lErr != nil {
					// #2304: without --once a pass's error is only logged, so a
					// listing that failed on every pass (no s3:ListBucket) never
					// alerted, and it returned before the budgets were checked.
					logger.Error("failed to list writer statuses", "err", lErr)
					var pass fleetPass
					if aErr := mgr.NotifyFleetListFailed(ctx, args[0], lErr, threshold); aErr != nil {
						pass.alertFailures++
						logger.Error("failed to send failed-listing alert", "target", args[0], "err", aErr)
					}
					return errors.Join(lErr, fleetCheckError(pass, monitorBudgets(ctx)))
				}
				mgr.FleetListRecovered(args[0]) // the #2352 review, as for the budget check
				instances.retain(listedWriters(statuses, silent, unreadable))
				pass := fleetPass{writers: len(statuses) + len(silent)}
				// #1212: a writer whose heartbeat can't be read (no kms:Decrypt on
				// the fleet key) can't be checked for staleness; it fails the pass.
				// #2304: and it is alerted on, as it could die unnoticed: without
				// --once a pass's error is only logged.
				var unreadableErr error
				if unreadable != nil {
					unreadableErr = unreadable
					ids := make([]string, 0, len(unreadable.Writers))
					for id := range unreadable.Writers {
						ids = append(ids, id)
					}
					sort.Strings(ids)
					for _, id := range ids {
						rerr := unreadable.Writers[id]
						pass.writers++
						pass.unreadable++
						logger.Error("writer heartbeat unreadable", "writer_id", id, "err", rerr)
						if aErr := mgr.NotifyUnreadableWriter(ctx, id, rerr, threshold); aErr != nil {
							pass.alertFailures++
							logger.Error("failed to send unreadable-heartbeat alert", "writer_id", id, "err", aErr)
						}
					}
				}
				now := time.Now()
				for _, st := range statuses {
					// #1613: recorded before the stale check, so a stale writer's id
					// counts too. Two agents stay a problem for threshold after the
					// heartbeat last went back to an earlier id.
					restartedFrom, instanceIssue := instances.observe(st.WriterID, st.InstanceID, now, threshold)
					if restartedFrom != "" { // logged before the stale check, which a restart may fail (#1613 review)
						logger.Info("writer restarted: its heartbeat carries a new instance_id", "writer_id", st.WriterID,
							"previous_instance_id", restartedFrom, "instance_id", st.InstanceID)
					}
					// #1418: from the earlier of the writer's clock and S3's.
					age := st.Age(now)
					// #1612: twice a slower writer's cycle. One limit judges the
					// writer, stale or unhealthy, and is what its alert quotes
					// (#1663 review).
					limit := st.StaleThreshold(threshold)
					if age > limit {
						pass.stale++
						logger.Warn("writer stale", "writer_id", st.WriterID, "host", st.Hostname, "age", humanizeAge(age))
						if aErr := mgr.NotifyStaleWriter(ctx, st.WriterID, age, limit); aErr != nil {
							pass.alertFailures++
							logger.Error("failed to send stale-writer alert", "writer_id", st.WriterID, "err", aErr)
						}
						continue
					}
					// #1420: a writer that checks in on time can still be failing.
					problems, failingFor := writerProblems(st, now, limit)
					if instanceIssue != "" {
						problems = append(problems, instanceIssue)
						failingFor = max(failingFor, threshold)
					}
					if len(problems) > 0 {
						pass.unhealthy++
						detail := strings.Join(problems, "; ")
						logger.Warn("writer unhealthy", "writer_id", st.WriterID, "host", st.Hostname, "age", humanizeAge(age), "detail", detail)
						if aErr := mgr.NotifyUnhealthyWriter(ctx, st.WriterID, detail, failingFor, limit); aErr != nil {
							pass.alertFailures++
							logger.Error("failed to send unhealthy-writer alert", "writer_id", st.WriterID, "err", aErr)
						}
						continue
					}
					degraded := !st.Healthy()
					if degraded {
						logger.Warn("writer degraded: a source failed its last cycle, but succeeded within the threshold",
							"writer_id", st.WriterID, "age", humanizeAge(age), "err", firstSourceError(st.Sources))
					}
					// #2327: a cycle that worked around a problem without failing,
					// such as one that left files out (#1766), is amber, and is
					// alerted on. It was only logged, so a writer whose cycles
					// left the same files out each time never backed them up,
					// and nothing said so.
					if ws := sourceWarnings(st.Sources); len(ws) > 0 {
						pass.warned++
						logger.Warn("writer warned: its last cycle worked around a problem without failing", "writer_id", st.WriterID,
							"age", humanizeAge(age), "detail", healthyWriterWarning(st))
						if aErr := mgr.NotifyWarnedWriter(ctx, st.WriterID, strings.Join(ws, "; "), limit); aErr != nil {
							pass.alertFailures++
							logger.Error("failed to send warned-writer alert", "writer_id", st.WriterID, "err", aErr)
						}
						continue
					}
					if degraded {
						continue
					}
					if w := healthyWriterWarning(st); w != "" { // #1612: a config_warning is logged, not alerted on
						logger.Warn("writer ok, but its last cycle warned", "writer_id", st.WriterID, "age", humanizeAge(age), "detail", w)
						continue
					}
					if n := sourceNote(st.Sources); n != "" { // #2016 review: a note isn't a warning
						logger.Info("writer ok", "writer_id", st.WriterID, "age", humanizeAge(age), "detail", n)
						continue
					}
					logger.Info("writer ok", "writer_id", st.WriterID, "age", humanizeAge(age))
				}
				// #1342: a writer with data but no usable heartbeat can't show it
				// is fresh, so it is stale unless it is still in its first backup.
				for _, s := range silent {
					detail := silentWriterDetail(s, now)
					if s.InFirstBackup(now, threshold) {
						logger.Info("writer starting: first backup in progress, no heartbeat yet", "writer_id", s.WriterID, "detail", detail)
						continue
					}
					pass.stale++
					logger.Warn("writer stale: no usable heartbeat", "writer_id", s.WriterID, "detail", detail)
					var age time.Duration
					if !s.LastActivity.IsZero() {
						age = now.Sub(s.LastActivity)
					}
					if aErr := mgr.NotifySilentWriter(ctx, s.WriterID, detail, age, threshold); aErr != nil {
						pass.alertFailures++
						logger.Error("failed to send stale-writer alert", "writer_id", s.WriterID, "err", aErr)
					}
				}
				// #1421: no writer at all is usually the wrong URL, and a
				// monitor that checks nothing must not pass. Not when some
				// heartbeats exist but couldn't be read: the prefix is right.
				if pass.writers == 0 && unreadable == nil && !allowEmpty {
					pass.empty = true
					detail := "check the S3 URL, or pass --allow-empty for a fleet whose agents haven't reported yet"
					logger.Error("no writers found", "target", args[0], "detail", detail)
					_, _ = fmt.Fprint(cmd.ErrOrStderr(), bucketRootHint(bucket, prefix, "monitor"))
					if aErr := mgr.NotifyEmptyFleet(ctx, args[0], detail, threshold); aErr != nil {
						pass.alertFailures++
						logger.Error("failed to send empty-fleet alert", "target", args[0], "err", aErr)
					}
				}
				logger.Info("fleet check complete", "writers", pass.writers, "stale", pass.stale, "unhealthy", pass.unhealthy,
					"unreadable", pass.unreadable, "warned", pass.warned)
				// #1045: --once is for cron, and it exited 0 whatever it found. A
				// pass that found a stale or unhealthy writer, or none, or
				// couldn't alert, fails. (The interval loop logs and carries on.)
				return errors.Join(fleetCheckError(pass, monitorBudgets(ctx)), unreadableErr)
			}

			if !once {
				logger.Info("fleet monitor started", "threshold", threshold.String(), "interval", interval.String())
			}
			err = runLoop(ctx, interval, once, check)
			stopSignals() // a signal delivered before this is caught too
			return fleetMonitorStopped(logger, caught(), once, err)
		},
	}
	cmd.Flags().DurationVar(&threshold, "threshold", fleet.DefaultStaleThreshold, "Age since last check-in after which a writer is considered stale, or twice the cycle its heartbeat reports when that is longer")
	cmd.Flags().DurationVar(&interval, "interval", 15*time.Minute, "How often to check the fleet")
	cmd.Flags().BoolVar(&once, "once", false, "Run a single check and exit (for cron / testing)")
	cmd.Flags().BoolVar(&allowEmpty, "allow-empty", false, "Accept a fleet with no writers yet, instead of failing the check and alerting")
	cmd.Flags().String("region", "", regionFlagUsage)
	cmd.Flags().String("profile", "", "AWS profile for the S3 target"+awsProfileNote)
	// For tests, which can't wait a minute a pass.
	cmd.Flags().DurationVar(&minInterval, "min-interval", minMonitorInterval, "The shortest --interval")
	_ = cmd.Flags().MarkHidden("min-interval")
	return cmd
}

// fleetMonitorStopped is the error of a fleet monitor that caught sig (nil if
// none) and ended with err (#2613). A --once check the signal stopped, as its
// listing failed with the cancellation (stoppedBySignal), exits 130 or 143, as
// `ghostship run --once` does (#2392). It exited 1, the code of an unhealthy
// fleet, so cron couldn't tell an interrupted check from a failed one. A
// --once check that judged the fleet before the stop reports what it found,
// with a warning that the signal arrived. The interval loop exits 0 on a
// signal, as the agent does: a stop is how a daemon ends.
func fleetMonitorStopped(logger *slog.Logger, sig os.Signal, once bool, err error) error {
	switch {
	case sig == nil || !once:
		return err
	case stoppedBySignal(sig, err):
		return &fleetMonitorInterruptedError{InterruptedError: &InterruptedError{Signal: sig}}
	case err != nil:
		logger.Warn("a signal arrived as the check failed on its own; its error is reported, not an interruption",
			"signal", signalName(sig))
	}
	return err
}

// fleetMonitorInterruptedError is a `fleet monitor --once` whose check SIGINT
// or SIGTERM stopped (#2613). It unwraps to the *InterruptedError, so it exits
// 130 or 143.
type fleetMonitorInterruptedError struct {
	*InterruptedError
}

// Error names the signal, and that the check didn't complete.
func (e *fleetMonitorInterruptedError) Error() string {
	return fmt.Sprintf("fleet monitor --once interrupted by %s before its check completed; run it again",
		signalName(e.Signal))
}

// Unwrap returns the *InterruptedError, whose exit code is 130 for SIGINT and
// 143 for SIGTERM.
func (e *fleetMonitorInterruptedError) Unwrap() error { return e.InterruptedError }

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
			bucket, base, err := parseFleetURL(args[0]) // #1029, #1611: the lifecycle check is scoped to <base>/writers/
			if err != nil {
				return fleetURLUsage(fmt.Sprintf("S3 target %q", args[0]), err) // #1309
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
	cmd.Flags().String("profile", "", "AWS profile for the S3 target"+awsProfileNote)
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

// writeFleetStatus writes the status of the writers, statuses and silent, to
// cmd's stdout: as JSON with asJSON, else as the table of target.
func writeFleetStatus(cmd *cobra.Command, asJSON bool, target string, statuses []fleet.WriterStatus,
	silent []fleet.SilentWriter, threshold time.Duration) error {
	now := time.Now()
	if !asJSON {
		return renderFleetTable(cmd, target, statuses, silent, now, threshold)
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(fleetStatusRows(statuses, silent, now, threshold))
}

// renderFleetTable prints a one-row-per-writer table: the heartbeats, then the
// writers with no usable one (#1342). now is injectable so the age column is
// deterministic in tests. A writer stale against threshold is HEALTHY NO
// (stale) (#2207).
func renderFleetTable(cmd *cobra.Command, target string, statuses []fleet.WriterStatus, silent []fleet.SilentWriter,
	now time.Time, threshold time.Duration) error {
	out := cmd.OutOrStdout()
	if len(statuses) == 0 && len(silent) == 0 {
		_, _ = fmt.Fprintf(out, "No writers have reported under %s.\n", target)
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "WRITER\tHOST\tINSTANCE\tVERSION\tCONFIG\tAGE\tHEALTHY\tSOURCES\tUNFINISHED\tHELD\tLAST ERROR")
	for _, st := range statuses {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\n",
			orDash(printable(st.WriterID)), orDash(printable(st.Hostname)), orDash(shortInstanceID(st.InstanceID)), orDash(printable(st.CargoshipVersion)),
			configVersionLabel(st.ConfigVersion), humanizeAge(st.Age(now)), writerHealthLabel(st, now, threshold), len(st.Sources),
			st.Unfinished(), countLabel(st.HeldStates()), orDash(writerLastError(st)))
	}
	// A writer with no usable heartbeat (#1342) has no known host, instance,
	// version, config, age, sources, unfinished uploads or held states.
	for _, s := range silent {
		_, _ = fmt.Fprintf(tw, "%s\t-\t-\t-\t-\t-\t%s\t-\t-\t-\t%s\n", orDash(printable(s.WriterID)), healthLabel(false),
			printable(silentWriterDetail(s, now)))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("render fleet table: %w", err)
	}
	return nil
}

// countLabel renders a count a heartbeat may not report, for the HELD
// column: a dash when the agent doesn't report it, as when its listing of
// the states failed, rather than a 0 it never said (#1924 review round 2).
func countLabel(n int, reported bool) string {
	if !reported {
		return "-"
	}
	return strconv.Itoa(n)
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

// bucketRootHint is printed when fleet status (#706) or fleet monitor (#1421)
// finds no writers under a prefix below the bucket root. Agents run with
// --config-url write their heartbeats at s3://BUCKET/writers/<id>/ whatever
// their config URL's prefix (#958), so `fleet status` given the URL from
// `ghostship init` finds nothing. command is the fleet subcommand the hint
// suggests rerunning, "status" or "monitor". Empty at the bucket root itself.
func bucketRootHint(bucket, prefix, command string) string {
	if strings.Trim(prefix, "/") == "" {
		return ""
	}
	verb := "list"
	if command == "monitor" {
		verb = "monitor"
	}
	return fmt.Sprintf("Agents run with --config-url report at the bucket root, not under the config URL's prefix (#958). To %s them:\n  cargoship fleet %s %s\n",
		verb, command, shellArg("s3://"+bucket))
}

// writeEmptyFleetHint prints bucketRootHint after a fleet status that listed
// no writers (#706): on stdout under the table, on stderr with --json so
// stdout stays parseable. Not when some heartbeats exist but couldn't be
// read: the prefix is right then.
func writeEmptyFleetHint(cmd *cobra.Command, asJSON bool, bucket, prefix string, listed int, unreadable bool) {
	if listed > 0 || unreadable {
		return
	}
	hint := bucketRootHint(bucket, prefix, "status")
	if hint == "" {
		return
	}
	w := cmd.OutOrStdout()
	if asJSON {
		w = cmd.ErrOrStderr()
	}
	_, _ = fmt.Fprint(w, hint)
}

// writerHealthLabel is fleet status's HEALTHY for a writer whose heartbeat
// was read: "NO (stale)" for one stale as fleet monitor judges it against
// threshold, whatever that heartbeat says (#2207), else what it says.
func writerHealthLabel(st fleet.WriterStatus, now time.Time, threshold time.Duration) string {
	if st.Stale(now, threshold) {
		return healthLabel(false) + " (stale)"
	}
	return healthLabel(st.Healthy())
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

// writerLastError is fleet status's LAST ERROR for a writer whose heartbeat
// was read: a clock running ahead of S3's (#1418), else a failing source's
// error, else a refused config pull (#1613), else a source's warning (#1561),
// else a source's note (#2016 review).
// A config_error used to be in --json only, so the table showed a writer the
// monitor alerts on as healthy, with no error. What the writer wrote is made
// printable.
func writerLastError(st fleet.WriterStatus) string {
	if skew := st.ClockSkew(); skew > fleet.MaxClockSkew {
		return clockSkewProblem(skew)
	}
	if e := sourceFailure(st.Sources); e != "" {
		return e
	}
	if st.ConfigError != "" {
		return fmt.Sprintf("config pull refused, running config %s: %s", configVersionLabel(st.ConfigVersion), printable(st.ConfigError))
	}
	if w := sourceWarning(st.Sources); w != "" {
		return w
	}
	return sourceNote(st.Sources)
}

// printable is s, which a writer wrote in its heartbeat, made safe for a
// terminal and an alert (#1613 review): whitespace, such as a newline, becomes
// a space, and other characters that don't print, such as a terminal escape
// or a right-to-left override, are dropped. fleet status --json has the
// heartbeat as the writer wrote it.
func printable(s string) string {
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

// shortInstanceID is the first 8 characters of an agent's instance id, a
// UUID drawn each time it starts, for the status table's INSTANCE column and
// fleet monitor's alert detail (#1613); --json has the whole id. The writer
// sets it, so it is made printable first, and cut on runes.
func shortInstanceID(id string) string {
	r := []rune(printable(id))
	if len(r) > 8 {
		r = r[:8]
	}
	return string(r)
}

// firstSourceError is why the first failing source failed (sourceFailure),
// for the summary column, or else the first source's warning (#1561), marked
// as one.
func firstSourceError(sources []fleet.SourceStatus) string {
	if e := sourceFailure(sources); e != "" {
		return e
	}
	return sourceWarning(sources)
}

// sourceFailure is the first failing source's error or, when no failing
// source has one, that the first of them failed (#1613 review): LAST ERROR
// used to fall through to another source's warning. Empty when none failed.
func sourceFailure(sources []fleet.SourceStatus) string {
	failed := ""
	for _, s := range sources {
		switch {
		case s.OK:
		case s.LastError != "":
			return printable(s.LastError)
		case failed == "":
			failed = "source " + printable(s.Path) + " failed"
		}
	}
	return failed
}

// sourceWarning is the first source's warning (#1561), marked as one, or
// empty when none warned.
func sourceWarning(sources []fleet.SourceStatus) string {
	for _, s := range sources {
		if s.Warning != "" {
			return "warning: " + printable(s.Warning)
		}
	}
	return ""
}

// sourceNote is the first source's note (#2016 review), marked as one, or
// empty when none has one. A note isn't a warning: it never makes a writer
// unhealthy, and fleet monitor logs it at info.
func sourceNote(sources []fleet.SourceStatus) string {
	for _, s := range sources {
		if s.Note != "" {
			return "note: " + printable(s.Note)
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
