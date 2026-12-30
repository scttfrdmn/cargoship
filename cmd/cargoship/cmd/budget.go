package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// NewBudgetCmd creates the 'budget' command for budget management
func NewBudgetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "budget",
		Short: "Manage project budgets and volume quotas",
		Long: `Manage project-specific budgets and volume quotas.

Project budgets allow you to set cost and volume limits per project (manifest upload).
This enables granular cost control where operations can be blocked if they would exceed
EITHER cost budgets OR volume quotas.

Features:
- Set cost budgets per project (e.g., $1000), over a window: a calendar
  month, quarter or year, a fixed span of days, or the budget's lifetime
- Set volume quotas per project (e.g., 500GB), cumulative and never reset
- Separate alert thresholds for cost vs volume
- Hierarchical enforcement (project limits, then global limits)
- Real-time budget status with burn rate tracking

Examples:
  # Show budget status for a project
  cargoship budget status project1

  # Set project budget (cost only)
  cargoship budget set project1 --cost 1000

  # Set project with both cost and volume limits
  cargoship budget set project1 --cost 1000 --volume 500

  # Set project with custom alert thresholds
  cargoship budget set project1 --cost 1000 --volume 500 --cost-alert 0.85 --volume-alert 0.75

  # List all project budgets
  cargoship budget list

  # Remove project budget
  cargoship budget remove project1
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// If no subcommand, show help. #2958: not with cost's --json, which
			// asked for a document.
			if err := refuseInheritedJSON(cmd); err != nil {
				return err
			}
			return cmd.Help()
		},
	}

	// --store selects where budgets persist (#246 Phase B). Default (empty) is
	// the local file; a local path names another local file (#1317: it was
	// ignored); an s3://bucket/prefix value stores budgets in S3 with
	// optimistic-concurrency writes so they're durable and shareable across
	// machines. Persistent so every subcommand inherits it. Each budget command
	// tree owns its variable: `budget` and `cost budget` are separate trees, and
	// a shared package-level flag variable is the #1297 shape.
	var store string
	cmd.PersistentFlags().StringVar(&store, "store", "",
		"Budget store location: a local file path, or s3://bucket/prefix for a shared, durable store "+
			"(default: $CARGOSHIP_BUDGET_STORE, else the config file's cost_control.budget_store_location, else the local default file). "+
			"upload, sync and the other budget-checked commands enforce from that default, not from --store")

	// Add subcommands. #1330: each says when its --store isn't the store the
	// budget-checked commands enforce from.
	for _, sub := range []*cobra.Command{
		newBudgetStatusCmd(&store), newBudgetSetCmd(&store), newBudgetListCmd(&store), newBudgetRemoveCmd(&store),
		newBudgetReconcileCmd(&store), newBudgetReleaseCmd(&store),
	} {
		run := sub.RunE
		sub.RunE = func(c *cobra.Command, args []string) error {
			if err := run(c, args); err != nil {
				return err
			}
			noteGateStore(c.ErrOrStderr(), store)
			return nil
		}
		cmd.AddCommand(sub)
	}
	// #2036: its subcommands each note the gate's store, as the others do.
	cmd.AddCommand(newBudgetEntryCmd(&store))

	return cmd
}

// newBudgetStatusCmd builds `budget status`; store is the parent's --store value.
func newBudgetStatusCmd(store *string) *cobra.Command {
	var (
		jsonOutput bool
		global     bool
	)

	cmd := &cobra.Command{
		Use:   "status [project-id]",
		Short: "Show budget status for a project",
		Long: `Display detailed budget status for a specific project.

The cost budget is enforced on its window (see budget set --period): an upload
is refused when the window's projected total would be over the budget with it.
That total is what accrued in the window, the data stored now kept to the
window's end, and the upload. The Window line is the window and what accrued
in it so far. A budget set before windows has none, which is lifetime:
everything accrued since the first record, and the data stored kept a month
ahead or to its minimum storage duration's end, whichever is later.

The volume quota is cumulative: volume counts everything recorded for the
project since its first upload, and never resets. So do the spending figures
below the Window line, which are what each upload recorded. Since v0.57.0 the
gate also counts the uploads in flight against the quota, beside the volume
recorded, until their records count them: the volume section's Reserved line
gives their volume. The reservations are listed under the limit that counts
them: the cost budget, else the volume quota, else a section of their own.

When the gate's reservations can't be read, the budget can't be judged, and
every upload a cost budget or volume quota applies to is refused: the status
says so first, each limit's status is UNKNOWN, --json gives why as
reservations_unreadable, and the command exits 1. A status no limit applies
to has nothing to judge: a project's, when neither its own limits nor the
global ones apply to it, or with --global, when no global limit is set. It
warns that they can't be read, --json still gives why, and it exits 0. One
reservation that can't be counted is listed, with why, and makes each status
UNKNOWN too.

Shows:
- Maximum cost budget and current spending
- Maximum volume quota and current usage
- Remaining budget/quota
- Usage percentages
- Daily burn rates, averaged over the project's recorded history
- Usage projected 30 days ahead at those rates
- Alert status

Examples:
  # Show budget status
  cargoship budget status project1

  # Status as JSON
  cargoship budget status project1 --json

  # Show the org/team-wide budget status
  cargoship budget status --global
`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if global {
				if len(args) != 0 {
					return fmt.Errorf("%w: --global shows the org-wide budget; do not also pass a project ID", ErrUsage)
				}
				return runGlobalBudgetStatus(cmd.Context(), cmd.ErrOrStderr(), *store, jsonOutput)
			}
			if len(args) != 1 {
				return fmt.Errorf("%w: a project ID is required (or use --global for the org-wide budget)", ErrUsage)
			}
			return runBudgetStatus(cmd.Context(), cmd.ErrOrStderr(), *store, args[0], jsonOutput)
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&global, "global", false, "Show the org/team-wide budget status instead of a project's")

	return cmd
}

// newBudgetSetCmd builds `budget set`; store is the parent's --store value.
func newBudgetSetCmd(store *string) *cobra.Command {
	var (
		costBudget           float64
		volumeQuota          float64
		costAlertThreshold   float64
		volumeAlertThreshold float64
		global               bool
		window               windowFlags
	)

	cmd := &cobra.Command{
		Use:   "set [project-id]",
		Short: "Set budget and quota for a project",
		Long: `Set cost budget and/or volume quota for a specific project.

Only the flags you pass change. An existing budget keeps every limit and
alert threshold you leave out; a new budget starts with the defaults below.

Budget values:
- Cost budget in USD (e.g., 1000 = $1000)
- Volume quota in GB (e.g., 500 = 500GB)
- Alert thresholds as percentages (0.0-1.0, e.g., 0.8 = 80%)
- Use 0 for unlimited: --cost 0 or --volume 0 removes that limit and keeps
  the other

Budget windows (--period), in UTC:
- monthly, quarterly or yearly (or annual): the calendar month, quarter or
  year that holds now. A new budget gets monthly
- fixed, with --start and --end: those days, both counted
- lifetime: everything recorded, open-ended. A budget set before windows has
  no window, which is lifetime, and keeps it until you pass --period
Without --period an existing budget keeps its window. The command prints the
window it applied. The cost budget is enforced on it: an upload is refused
when the window's projected total (what accrued in it, the data stored now
kept to its end, and the upload) would be over the budget. The volume quota
is cumulative.

Examples:
  # Set cost budget only
  cargoship budget set project1 --cost 1000

  # Set volume quota only
  cargoship budget set project1 --volume 500

  # Set both cost and volume limits
  cargoship budget set project1 --cost 1000 --volume 500

  # Set with custom alert thresholds
  cargoship budget set project1 --cost 1000 --volume 500 \\
    --cost-alert 0.85 --volume-alert 0.75

  # Raise the cost budget; the volume quota and alert thresholds are kept
  cargoship budget set project1 --cost 2000

  # Remove the volume quota only
  cargoship budget set project1 --volume 0

  # Set unlimited
  cargoship budget set project1 --cost 0 --volume 0

  # Set the org/team-wide budget ceiling (across all projects)
  cargoship budget set --global --cost 10000 --volume 5000

  # A cost budget per calendar quarter
  cargoship budget set project1 --cost 3000 --period quarterly

  # A grant's budget, for its fixed period
  cargoship budget set project1 --cost 50000 --period fixed --start 2026-07-01 --end 2027-06-30

  # Cap everything recorded, open-ended
  cargoship budget set project1 --period lifetime
`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseInheritedJSON(cmd); err != nil {
				return err
			}
			// #1307: only the flags passed change; the rest keep their values.
			u := passedBudgetLimits(cmd, costBudget, volumeQuota, costAlertThreshold, volumeAlertThreshold)
			if err := validateBudgetFlags(u); err != nil {
				return err
			}
			// #1474: the window, refused before the store is loaded.
			spec, err := window.spec(cmd)
			if err != nil {
				return err
			}
			u.Window = spec
			if global {
				if len(args) != 0 {
					return fmt.Errorf("%w: --global sets the org-wide budget; do not also pass a project ID", ErrUsage)
				}
				return runGlobalBudgetSet(cmd, *store, u)
			}
			if len(args) != 1 {
				return fmt.Errorf("%w: a project ID is required (or use --global for the org-wide budget)", ErrUsage)
			}
			return runBudgetSet(cmd.Context(), *store, args[0], u)
		},
	}

	const keeps = "; unless passed, an existing budget keeps its own"
	cmd.Flags().Float64Var(&costBudget, "cost", 0, "Maximum cost budget in USD (0 = unlimited)"+keeps)
	cmd.Flags().Float64Var(&volumeQuota, "volume", 0, "Maximum volume quota in GB (0 = unlimited)"+keeps)
	cmd.Flags().Float64Var(&costAlertThreshold, "cost-alert", cost.DefaultCostAlertThreshold, "Cost alert threshold (0.0-1.0; 0 = no threshold alert)"+keeps)
	cmd.Flags().Float64Var(&volumeAlertThreshold, "volume-alert", cost.DefaultVolumeAlertThreshold, "Volume alert threshold (0.0-1.0; 0 = no threshold alert)"+keeps)
	cmd.Flags().BoolVar(&global, "global", false, "Set the org/team-wide budget ceiling (across all projects) instead of a per-project budget")
	window.add(cmd)

	return cmd
}

// newBudgetListCmd builds `budget list`; store is the parent's --store value.
func newBudgetListCmd(store *string) *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "list",
		Args:  cobra.NoArgs,
		Short: "List all project budgets",
		Long: `List all configured project budgets and their current status.

Shows for each project:
- Project ID
- Cost budget and current spending
- Volume quota and current usage
- Alert status

Examples:
  # List all project budgets
  cargoship budget list

  # List as JSON
  cargoship budget list --json
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBudgetList(cmd.Context(), cmd.ErrOrStderr(), *store, jsonOutput)
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")

	return cmd
}

// newBudgetRemoveCmd builds `budget remove`; store is the parent's --store value.
func newBudgetRemoveCmd(store *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remove <project-id>",
		Short: "Remove budget for a project",
		Long: `Remove cost budget and volume quota for a specific project.

After removal, the project will use the global budget and quota settings.

Examples:
  # Remove project budget
  cargoship budget remove project1
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseInheritedJSON(cmd); err != nil {
				return err
			}
			projectID := args[0]
			return runBudgetRemove(cmd.Context(), *store, projectID)
		},
	}

	return cmd
}

// newBudgetReleaseCmd builds `budget release` (#2880 review); store is the
// parent's --store value.
func newBudgetReleaseCmd(store *string) *cobra.Command {
	var unreadable bool
	cmd := &cobra.Command{
		Use:   "release [upload-id]",
		Short: "Remove the budget gate's reservation for an upload",
		Long: `Remove the budget gate's reservation for an upload.

A cost budget's gate reserves what it lets through, and since v0.57.0 a volume
quota's does too, so other uploads count it until its record does. A run that
stopped after it stored data, with no record of it (it was interrupted, it
failed, or its record did), leaves its reservation for 7 days, and a refusal
that counts it names it, with the way on. Resuming the upload records it and
replaces the reservation, when that records where the upload is stored, as
every one since v0.57.0 does. One that records nowhere, as each v0.56.0 left,
stays counted beside the resume's: once the resume has completed, and budget
status shows it as the upload's only reservation, release it. A completed
upload whose record failed is recorded
by budget reconcile --adopt: first its dry run, which writes nothing, to check
that it adopts that upload and nothing you don't expect, and then with
--apply. A failed ghostship cycle's data stays in S3, and
the writer's later cycles keep its reservation counted. Once the data is
deleted instead, or counted otherwise, this removes the reservation. It takes
the upload's ID, or the reservation's own ID for one that names no upload.

Any machine that shares the budget store can write a reservation, and delete
removes a completed upload as readily as a stopped one. So before you delete
what a reservation names, check that it is your stopped run's, as the refusal
and budget status say: its run's warning named it, or its host and when it
stopped are that run's. Then run delete with --dry-run, which reads the upload
as the delete would. 'Will delete upload: ID' means it read the final
manifest: the upload is complete, to be recorded, not deleted. Only 'Will
delete interrupted upload: ID' or 'Will delete upload with no manifest: ID' is
of one that didn't complete; a dry run that fails can't tell, so find out why
first, with the uploader's key or credentials. A delete refuses one written to
in the last few minutes, as a run still storing it may be: wait, and run it
again. Any line the dry run marks ⚠️ but its 'Will delete' line, such as
'⚠️ Not looked at:', '⚠️ Not listed:' or '⚠️ Kept:', means stop: something of
the upload may be where it didn't look, or stay stored or open after the
delete, or there is something to check first. A 'Kept:' line it doesn't
mark keeps what other uploads name, which their records count. Release only
once a dry run listed objects of the upload, and a second
of that same URL, after the delete, says nothing else is stored under its
uploads/ID/. Delete says that of a wrong bucket or prefix too: if the first
dry run already says it, the URL is wrong or the upload is stored elsewhere,
so don't release; budget status shows the upload's location when the
reservation records one, and otherwise the run's own warning or its log names
it. A reservation a gate of v0.57.0 or later made records it from the start
(#3018). Only for one whose line in budget status, or a refusal, says S3
confirmed none of its chunks or files as stored, which they say of no other,
and which that run left, does a first dry run of that location's URL that
already says nothing else is stored mean the run left nothing there that
stayed, as when Ctrl-C stopped it during its first chunk: once a second, 15
minutes after the run stopped, says it again, release it. For any other, don't
release: a run S3 confirmed data of stored it, and one that stopped renewing
its reservation without leaving it may still be storing. A release while the
data is still stored leaves it counted by no record: until its upload is
resumed, for one that didn't complete, which budget reconcile --adopt can't
record (it reports it no_final_manifest); or until budget reconcile --adopt
records it, after its dry run, for one that did.

--unreadable removes every reservation that can't be counted at all, whatever
names it: one a gate refuses for, as damaged, that names neither an id nor an
upload. It keeps two whose id is one, which can each be counted, though every
gate refuses for that id, and names the id and the release by it, after the
checks budget status gives for them.

An upload's ID doesn't remove a reservation of it that a run still holds, as
a running resume's: that one counts what the upload stored, so release keeps
it and says so, with its own ID. Giving that ID removes it all the same, and
other gates then leave the upload out until its next renewal puts it back,
within 5 minutes. One whose run stopped renewing it without leaving it, as a
killed run does, is no longer held once it expires: it is kept 7 days for
the data that run stored, and the upload's ID removes it. The upload's ID
removes every other reservation of the upload that no run holds too,
wherever each records the upload is stored, or if it records nowhere. When
budget status gives a reservation's own ID as the way to release it, the
upload has another reservation beside it: give that ID, which removes that
one alone, and release each other one only once its own checks pass. A
release by the upload's ID that removes reservations at different locations,
or one with no location, names each one it removed.

An ID that is a reservation's own names the reservations with that ID, and no
upload's, whatever its ID. When one of them can't be counted, only those that
can't be go: one that shares the ID and can be counted is kept, and said, and
giving the ID again removes it. Otherwise every one with that ID goes, as no
gate can tell them apart.

Examples:
  # Remove the reservation an interrupted upload left
  cargoship budget release 20261227-0761351203073b89

  # Remove the reservations that can't be read
  cargoship budget release --unreadable
`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case unreadable && len(args) > 0:
				return fmt.Errorf("%w: --unreadable removes every reservation that can't be counted, so it takes no id", ErrUsage)
			case !unreadable && len(args) == 0:
				return fmt.Errorf("%w: give the upload's id, or the reservation's, or --unreadable", ErrUsage)
			case !unreadable && args[0] == "": // #3027
				return fmt.Errorf("%w: an empty id names no reservation: give the upload's id, or the reservation's, or --unreadable", ErrUsage)
			}
			if err := refuseInheritedJSON(cmd); err != nil {
				return err
			}
			if unreadable {
				return runBudgetReleaseUnreadable(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), *store)
			}
			return runBudgetRelease(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), *store, args[0])
		},
	}
	cmd.Flags().BoolVar(&unreadable, "unreadable", false, "Remove every reservation that can't be counted at all, whatever names it")
	return cmd
}

// runBudgetRelease removes the budget gate's reservations that id names
// (cost.Manager.ReleaseReservations) from the store at store, saying on out
// what it removed, and on warn what it kept: of upload id, one a run still
// holds (#2880 review, round 7); of a reservation's own id, one with it that
// can be counted, where another with it couldn't be (#2988 review, round
// 2). None removed is an error.
func runBudgetRelease(ctx context.Context, out, warn io.Writer, store, id string) error {
	manager, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}
	gone, kept, err := manager.ReleaseReservations(id)
	if err != nil {
		return fmt.Errorf("release the budget reservation of %s: %w", termsafe.Line(id), err)
	}
	var held []cost.ReleasedReservation
	for _, r := range kept {
		if r.Countable {
			// #2988 review, round 2: the twin of one released that can't
			// be counted, which a running upload's may be.
			what := "reservation " + termsafe.Line(r.ID)
			if r.UploadID != "" {
				what = "upload " + termsafe.Line(r.UploadID) + "'s reservation " + termsafe.Line(r.ID)
			}
			_, _ = fmt.Fprintf(warn, "⚠️  Kept %s: it has the id of the one released, which couldn't be counted, but it can be, "+
				"so gates count it as before. `%s` again removes it\n", what, cost.ReleaseCommand(r.ID))
			continue
		}
		held = append(held, r)
		host := ""
		if r.Host != "" {
			host = " on " + termsafe.Line(r.Host)
		}
		_, _ = fmt.Fprintf(warn, "⚠️  Kept upload %s's reservation %s: a run%s holds it, in flight since %s and renewed until %s, "+
			"and it counts what the upload stored. `%s` removes it all the same; other gates then leave the upload out "+
			"until its next renewal puts it back, within 5 minutes\n", termsafe.Line(r.UploadID), termsafe.Line(r.ID), host,
			r.Made.UTC().Format("2006-01-02 15:04 UTC"), r.Expires.UTC().Format("2006-01-02 15:04 UTC"), cost.ReleaseCommand(r.ID))
	}
	if len(gone) == 0 && len(held) > 0 {
		return fmt.Errorf("released no budget reservation of upload %s: a run still holds each one", termsafe.Line(id))
	}
	if len(gone) == 0 {
		return fmt.Errorf("no budget reservation names %s: neither an upload's id nor a reservation's", termsafe.Line(id))
	}
	printReleased(out, gone)
	warnReleasedApart(warn, id, gone) // #3018 review, round 5
	return nil
}

// runBudgetReleaseUnreadable removes the budget gate's reservations that
// can't be counted at all from the store at store, saying on out what it
// removed. None to remove is an error. It says what the store still holds
// that can't be counted all the same, which it keeps (#3059 review): two
// reservations with one id can each be counted, but every gate refuses for
// the id they share; on warn when it removed others.
func runBudgetReleaseUnreadable(ctx context.Context, out, warn io.Writer, store string) error {
	manager, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}
	gone, err := manager.ReleaseUnreadableReservations()
	if err != nil {
		return fmt.Errorf("release the budget reservations that can't be counted: %w", err)
	}
	// #3027: say whether there are any, which the store answers.
	held, herr := manager.GateReservations("", true)
	if len(gone) > 0 {
		printReleased(out, gone)
		if text := uncountedText(held); herr == nil && text != "" {
			_, _ = fmt.Fprintf(warn, "⚠️  Still, %s\n", text)
		}
		return nil
	}
	switch {
	case herr != nil:
		return fmt.Errorf("no budget reservation is unreadable, so --unreadable releases none, but the reservations can't be "+
			"read again to say whether each can be counted: %w", herr)
	case len(held) == 0:
		return errors.New("no budget reservation is unreadable: the store holds none")
	}
	if text := uncountedText(held); text != "" {
		return errors.New("no budget reservation is unreadable, so --unreadable releases none, but " + text)
	}
	return fmt.Errorf("no budget reservation is unreadable: each of the %d the store holds can be counted", len(held))
}

// uncountedText says which of held, the budget gate's reservations, can't
// be counted all the same, "" when each can be (#3059 review): one whose id
// another has, which --unreadable keeps, as it can be read and its loads
// counted, yet every gate refuses for that id; or one that can't be counted
// itself, written since --unreadable read them. It gives for each the way
// on that budget status gives.
func uncountedText(held []cost.GateReservation) string {
	var names, shared []string // shared: the ids, in order
	var uncounted, own int
	for _, r := range held {
		switch {
		case r.Unreadable == "":
			continue
		case r.SharedID:
			uncounted++
			if !slices.Contains(shared, r.ID) {
				shared = append(shared, r.ID)
				names = append(names, "id "+termsafe.Line(r.ID)+", which "+holdersOf(held, r.ID)+" reservations share")
			}
		default:
			uncounted, own = uncounted+1, own+1
			what := "a reservation with no id"
			switch {
			case r.UploadID != "":
				what = "upload " + termsafe.Line(r.UploadID) + "'s reservation"
			case r.ID != "":
				what = "reservation " + termsafe.Line(r.ID)
			}
			names = append(names, what+": "+termsafe.Line(r.Unreadable))
		}
	}
	if uncounted == 0 {
		return ""
	}
	while := "it is"
	if uncounted > 1 {
		while = "they are"
	}
	text := fmt.Sprintf("%d of the %d the store holds can't be counted, so every gate refuses while %s: %s", uncounted,
		len(held), while, strings.Join(names, "; "))
	if len(shared) > 0 {
		// #2988 review, round 2: the checks budget status gives for one
		// whose id another has.
		which, removes := "that id", "`"+cost.ReleaseCommand(shared[0])+"` removes every reservation with that id"
		if len(shared) > 1 {
			cmds := make([]string, len(shared))
			for i, id := range shared {
				cmds[i] = "`" + cost.ReleaseCommand(id) + "`"
			}
			which, removes = "one of those ids", "each of "+strings.Join(cmds, ", ")+" removes every reservation with its id"
		}
		text += ". A run in flight that holds " + which + " writes its own in place of every reservation with it at its next " +
			"renewal, within 5 minutes; if the gate still refuses then, " + removes + ", not only one. Either way, what the " +
			"others' runs stored, if anything, is then counted by no record, so once they are gone, for each of their " +
			"uploads: " + cost.ReleasedWaysText("", "", "")
	}
	if own > 0 {
		text += ". `cargoship budget status --global` says whose each that can't be counted itself is, and what its release " +
			"costs; `cargoship budget release --unreadable` again removes it"
	}
	return text
}

// holdersOf names the reservations of held with id, in order: "upload-a's
// and upload-b's".
func holdersOf(held []cost.GateReservation, id string) string {
	var names []string
	for _, r := range held {
		if r.ID != id {
			continue
		}
		name := "a run's with no upload"
		if r.UploadID != "" {
			name = termsafe.Line(r.UploadID) + "'s"
		}
		names = append(names, name)
	}
	slices.Sort(names)
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// printReleased says on out what each of gone, the reservations a release
// removed, was. Their names are another writer's, from the shared store, so
// each is shown as one line of a terminal can show it.
func printReleased(out io.Writer, gone []cost.ReleasedReservation) {
	for _, r := range gone {
		what := "a reservation with no id"
		switch {
		case r.UploadID != "":
			what = "upload " + termsafe.Line(r.UploadID) + "'s reservation"
		case r.ID != "":
			what = "reservation " + termsafe.Line(r.ID)
		}
		state := "held by its run, which renews it within 5 minutes if it is still running"
		if !r.Left.IsZero() {
			state = "left by its run at " + r.Left.UTC().Format("2006-01-02 15:04 UTC")
		}
		_, _ = fmt.Fprintf(out, "✅ Released %s (%s)\n", what, state)
	}
}

// refuseInheritedJSON is a usage error when cmd, a budget command that prints
// no JSON, was given --json. Under `cost budget` it inherits cost's --json, so
// `cost budget set p1 --cost 5 --json` printed "✅ Budget set" where a script
// expected a document (#1649); `budget set --json` was already refused, as an
// unknown flag.
func refuseInheritedJSON(cmd *cobra.Command) error {
	if f := cmd.Flags().Lookup("json"); f != nil && f.Changed {
		return fmt.Errorf("%w: %s prints no JSON, so --json can't apply; drop it (budget status and budget list take --json)",
			ErrUsage, cmd.CommandPath())
	}
	return nil
}

// Implementation functions

func runBudgetStatus(ctx context.Context, warn io.Writer, store, projectID string, jsonOutput bool) error {
	// Load cost manager
	manager, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}
	noteBudgetsFromMirror(warn, manager)

	// Get budget status
	status, err := manager.GetProjectBudgetStatus(projectID)
	if err != nil {
		return fmt.Errorf("failed to get project budget status: %w", err)
	}
	unread := gateReservations(warn, status, manager, projectID, false) // #2880 review, #3025, #3051 review

	if jsonOutput {
		data, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal JSON: %w", err)
		}
		termsafe.Println(string(data))
		return unread
	}

	// Format output
	dvcNote := ""
	if isDVCProject(projectID) {
		dvcNote = " [DVC Operations]"
	}
	termsafe.Printf("Budget Status for Project: %s%s\n\n", projectID, dvcNote)

	// #1247: the recorded totals are cumulative, as the volume quota is
	// enforced on them; the cost budget is enforced on its window (#1475).
	if status.PeriodStart != "" {
		termsafe.Println(historyLine(status.PeriodStart, status.DaysElapsed))
	} else {
		termsafe.Println("History: nothing recorded yet. The volume quota and the figures below are cumulative; the cost budget is enforced on its window.")
	}
	// #1474: the window, and what accrued in it.
	if status.Window != nil {
		termsafe.Println(windowStatusLine(status, projectMonthHint(projectID)))
	}
	termsafe.Println()
	printReservationsUnreadable(status, unread) // #3025
	unjudged := unjudgedBy(status)

	// Cost budget section
	termsafe.Println("=== Cost Budget ===")
	if status.MaxBudget > 0 {
		termsafe.Printf("  Maximum Budget:    $%.2f\n", status.MaxBudget)
		termsafe.Printf("  Current Spending:  $%.2f%s\n", status.CurrentSpend, newListNetView(contractConfigured(), 2, status.CurrentSpendListNet).note(status.CurrentSpendListNet))
		termsafe.Printf("  Remaining:         $%.2f\n", status.BudgetRemaining)
		termsafe.Printf("  Usage:             %.1f%%\n", status.BudgetUsed*100)
		termsafe.Printf("  Daily Burn Rate:   $%.2f/day\n", status.DailyBurnRate)
		termsafe.Printf("  Projected in %dd:  $%.2f\n", status.ProjectionDays, status.ProjectedEOPSpend)
		termsafe.Println("  Status:            " + limitStatus(unjudged, status.OverBudget, "OVER BUDGET",
			status.AlertTriggered, status.WillExceedBudget))
		printGateReservations(status.Reservations)
	} else {
		termsafe.Println("  No cost budget set (unlimited)")
	}

	termsafe.Println()

	// Volume quota section
	termsafe.Println("=== Volume Quota ===")
	if status.MaxVolumeGB > 0 {
		termsafe.Printf("  Maximum Volume:    %.2f GB\n", status.MaxVolumeGB)
		termsafe.Printf("  Current Volume:    %.2f GB\n", status.CurrentVolumeGB)
		printReservedVolume(status.Reservations)
		termsafe.Printf("  Remaining:         %.2f GB\n", status.VolumeRemaining)
		termsafe.Printf("  Usage:             %.1f%%\n", status.VolumeUsed*100)
		termsafe.Printf("  Daily Rate:        %.2f GB/day\n", status.DailyVolumeBurnRate)
		termsafe.Printf("  Projected in %dd:  %.2f GB\n", status.ProjectionDays, status.ProjectedEOPVolume)
		termsafe.Println("  Status:            " + limitStatus(unjudged, status.OverVolume, "OVER QUOTA",
			status.VolumeAlertTriggered, status.WillExceedVolume))
		if status.MaxBudget <= 0 {
			printReservationList(status.Reservations) // #3014: the quota counts them
		}
	} else {
		termsafe.Println("  No volume quota set (unlimited)")
	}
	if status.MaxBudget <= 0 && status.MaxVolumeGB <= 0 {
		printUncountedReservations(status.Reservations, projectUncounted(manager, projectID)) // #3014
	}

	return unread
}

// passedBudgetLimits is the update a `budget set` asks for: the limits whose
// flags were passed on the command line, and no others (#1307).
func passedBudgetLimits(cmd *cobra.Command, costBudget, volumeQuota, costAlert, volumeAlert float64) cost.BudgetLimitsUpdate {
	var u cost.BudgetLimitsUpdate
	for _, f := range []struct {
		name  string
		value *float64
		to    **float64
	}{
		{"cost", &costBudget, &u.MaxBudget},
		{"volume", &volumeQuota, &u.MaxVolumeGB},
		{"cost-alert", &costAlert, &u.AlertThreshold},
		{"volume-alert", &volumeAlert, &u.VolumeAlertThreshold},
	} {
		if cmd.Flags().Changed(f.name) {
			*f.to = f.value
		}
	}
	return u
}

// validateBudgetFlags refuses a passed limit the budget store would refuse,
// before the store is loaded (#1463): --cost and --volume are 0 (unlimited) or
// more, and finite, and the alert thresholds are fractions, 0.0-1.0. The
// store's refusal exited 1. NaN is refused too, and so is ±Inf (#1609), which
// the flag parser reads from "inf" or "infinity" and which then failed to
// encode when the store was written.
func validateBudgetFlags(u cost.BudgetLimitsUpdate) error {
	for _, f := range []struct {
		name     string
		v        *float64
		fraction bool
	}{
		{"--cost", u.MaxBudget, false},
		{"--volume", u.MaxVolumeGB, false},
		{"--cost-alert", u.AlertThreshold, true},
		{"--volume-alert", u.VolumeAlertThreshold, true},
	} {
		switch {
		case f.v == nil:
		case f.fraction && (math.IsNaN(*f.v) || *f.v < 0 || *f.v > 1):
			return fmt.Errorf("%w: %s must be between 0.0 and 1.0, got %v", ErrUsage, f.name, *f.v)
		case !f.fraction && (math.IsNaN(*f.v) || *f.v < 0):
			return fmt.Errorf("%w: %s must be 0 (unlimited) or more, got %v", ErrUsage, f.name, *f.v)
		case !f.fraction && math.IsInf(*f.v, 1):
			return fmt.Errorf("%w: %s must be finite (0 is unlimited), got %v", ErrUsage, f.name, *f.v)
		}
	}
	return nil
}

func runBudgetSet(ctx context.Context, store, projectID string, u cost.BudgetLimitsUpdate) error {
	// Load cost manager
	manager, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	// #1857 review nit 3: what --period lifetime drops of a stored period.
	var dropped []string
	if old, ok := manager.ProjectBudget(projectID); ok && u.Window != nil {
		dropped = u.Window.Drops(old.BudgetPeriod)
	}

	// Set project budget
	b, err := manager.UpdateProjectBudget(projectID, u)
	if err != nil {
		return fmt.Errorf("failed to set project budget: %w", err)
	}

	termsafe.Printf("✅ Budget set for project: %s\n", projectID)
	printBudgetLimits(b.MaxBudget, b.MaxVolumeGB, b.AlertThreshold, b.VolumeAlertThreshold)
	// #1474: the window it applied (P2).
	if status, err := manager.GetProjectBudgetStatus(projectID); err == nil {
		printWindowApplied(status, projectMonthHint(projectID))
	}
	if len(dropped) > 0 {
		termsafe.Printf("   Dropped:          the stored period's %s (a lifetime window is stored as no period)\n",
			strings.Join(dropped, " and "))
	}
	return nil
}

// runGlobalBudgetSet sets the org/team-wide budget ceiling (#246 PR2), and
// its window (#1474), cmd's.
func runGlobalBudgetSet(cmd *cobra.Command, store string, u cost.BudgetLimitsUpdate) error {
	manager, err := loadCostManagerAt(cmd.Context(), store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	g, err := manager.UpdateGlobalBudget(u)
	if err != nil {
		return globalSetError(cmd, manager, err)
	}

	termsafe.Println("✅ Global (org/team-wide) budget set")
	printBudgetLimits(g.MaxBudget, g.MaxVolumeGB, g.AlertThreshold, g.VolumeAlertThreshold)
	printWindowApplied(manager.GetGlobalTeamBudgetStatus(), globalMonthHint)
	return nil
}

// printBudgetLimits prints the limits a `budget set` left in place.
func printBudgetLimits(costBudget, volumeQuota, costAlert, volumeAlert float64) {
	if costBudget > 0 {
		termsafe.Printf("   Cost Budget:      $%.2f (alert at %.0f%%)\n", costBudget, costAlert*100)
	} else {
		termsafe.Println("   Cost Budget:      unlimited")
	}
	if volumeQuota > 0 {
		termsafe.Printf("   Volume Quota:     %.2f GB (alert at %.0f%%)\n", volumeQuota, volumeAlert*100)
	} else {
		termsafe.Println("   Volume Quota:     unlimited")
	}
}

// runGlobalBudgetStatus prints the org/team-wide budget status (#246 PR2),
// saying on warn when the budgets came from the local mirror (#1987
// review, round 3, L1).
func runGlobalBudgetStatus(ctx context.Context, warn io.Writer, store string, jsonOutput bool) error {
	manager, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}
	noteBudgetsFromMirror(warn, manager)

	status := manager.GetGlobalTeamBudgetStatus()
	unread := gateReservations(warn, status, manager, "", true) // #2880 review, #3025, #3051 review
	if jsonOutput {
		data, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal status: %w", err)
		}
		termsafe.Println(string(data))
		return unread
	}

	termsafe.Printf("📊 Global (org/team-wide) Budget Status\n\n")
	// #1474: the window, and what accrued in it.
	if status.Window != nil {
		termsafe.Println(windowStatusLine(status, globalMonthHint))
		termsafe.Println()
	}
	printReservationsUnreadable(status, unread) // #3025
	unjudged := unjudgedBy(status)
	termsafe.Println("=== Cost Budget ===")
	if status.MaxBudget > 0 {
		termsafe.Printf("  Maximum Budget:    $%.2f\n", status.MaxBudget)
		termsafe.Printf("  Current Spending:  $%.2f%s\n", status.CurrentSpend, newListNetView(contractConfigured(), 2, status.CurrentSpendListNet).note(status.CurrentSpendListNet))
		termsafe.Printf("  Remaining:         $%.2f\n", status.BudgetRemaining)
		termsafe.Printf("  Usage:             %.1f%%\n", status.BudgetUsed*100)
		termsafe.Println("  Status:            " + limitStatus(unjudged, status.OverBudget, "OVER BUDGET", status.AlertTriggered))
		printGateReservations(status.Reservations)
	} else {
		termsafe.Println("  No global cost budget set (unlimited)")
	}

	// #1211: the volume ceiling, which the gate enforces and the JSON reports
	// (#1079), was missing from the text.
	termsafe.Println()
	termsafe.Println("=== Volume Ceiling ===")
	if status.MaxVolumeGB > 0 {
		termsafe.Printf("  Maximum Volume:    %.2f GB\n", status.MaxVolumeGB)
		termsafe.Printf("  Current Volume:    %.2f GB\n", status.CurrentVolumeGB)
		printReservedVolume(status.Reservations)
		termsafe.Printf("  Remaining:         %.2f GB\n", status.VolumeRemaining)
		termsafe.Printf("  Usage:             %.1f%%\n", status.VolumeUsed*100)
		termsafe.Println("  Status:            " + limitStatus(unjudged, status.OverVolume, "OVER CEILING", status.VolumeAlertTriggered))
		if status.MaxBudget <= 0 {
			printReservationList(status.Reservations) // #3014: the ceiling counts them
		}
	} else {
		termsafe.Println("  No global volume ceiling set (unlimited)")
	}
	if status.MaxBudget <= 0 && status.MaxVolumeGB <= 0 {
		printUncountedReservations(status.Reservations, "which no global limit counts, having none: each is counted by its own "+
			"project's cost budget or volume quota, where it has one, until its record does (`cargoship budget status PROJECT`)") // #3014
	}
	return unread
}

// gateReservations sets status's Reservations to the budget gate's live
// reservations that the budget of projectID, or with global the global
// one, counts (#2880 review). When they can't be read, none are listed:
// it sets status's ReservationsUnreadable to why, and returns the command's
// error, as the budget can't be judged (#3025). It warned, and the status
// said OK, and exited 0, while every gate refused. A status no limit
// applies to has nothing to judge, and no upload is refused for it (#3051
// review): a project's, when neither its own limits nor the global ones
// apply to it, as the gate reads reservations only then; the global one,
// when it has no limit. It warns on warn, and returns nil.
func gateReservations(warn io.Writer, status *cost.BudgetStatus, manager *cost.Manager, projectID string, global bool) error {
	held, err := manager.GateReservations(projectID, global)
	status.Reservations = held
	if err == nil {
		return nil
	}
	status.ReservationsUnreadable = err.Error()
	switch {
	case global && status.MaxBudget <= 0 && status.MaxVolumeGB <= 0:
		_, _ = fmt.Fprintf(warn, "⚠️  the budget gate's reservations can't be read, but no global cost budget or volume "+
			"ceiling is set, so this status has none to judge; every upload a project's cost budget or volume quota "+
			"applies to is refused until they can be read: %s\n", termsafe.Line(err.Error()))
		return nil
	case !global && !manager.WindowBudgetsApply(projectID) && !manager.VolumeQuotasApply(projectID):
		_, _ = fmt.Fprintf(warn, "⚠️  the budget gate's reservations can't be read, but no cost budget or volume quota "+
			"applies to project %s, neither its own nor a global one, so none of its uploads is refused for that; every "+
			"upload one applies to is, until they can be read: %s\n", termsafe.Line(projectID), termsafe.Line(err.Error()))
		return nil
	}
	return fmt.Errorf("budget status: the budget gate's reservations can't be read, so the budget can't be judged, and every "+
		"upload a cost budget or volume quota applies to is refused until they can be: %w", err)
}

// printReservationsUnreadable prints, at the head of status's sections,
// that the budget gate's reservations can't be read, and why (#3025): the
// budget can't be judged, and every gate it applies to refuses. Nothing
// when they can be read, or when unread, gateReservations' answer, is nil,
// as no limit of status applies (#3051 review).
func printReservationsUnreadable(status *cost.BudgetStatus, unread error) {
	if status.ReservationsUnreadable == "" || unread == nil {
		return
	}
	termsafe.Printf("⚠️  RESERVATIONS UNREADABLE: the budget gate's reservations can't be read, so this budget can't be judged, "+
		"and every upload a cost budget or volume quota applies to is refused until they can be: %s\n\n",
		termsafe.Line(status.ReservationsUnreadable))
}

// unjudgedBy is why status's budget can't be judged, "" when it can be
// (#3025): the budget gate's reservations can't be read, or one of them,
// which every gate refuses for, can't be counted.
func unjudgedBy(status *cost.BudgetStatus) string {
	if status.ReservationsUnreadable != "" {
		return "the budget gate's reservations can't be read"
	}
	for _, r := range status.Reservations {
		if r.Unreadable != "" {
			return "one of the budget gate's reservations can't be counted, so every upload it applies to is refused (below)"
		}
	}
	return ""
}

// limitStatus is a budget section's Status: over the limit, by overLabel;
// else, when unjudged says why the budget can't be judged (#3025),
// UNKNOWN, with why; else ALERT TRIGGERED, then WILL EXCEED, when set; else
// OK. What the reservations hold only adds to what a limit counts, so over
// it is over it, judged or not.
func limitStatus(unjudged string, over bool, overLabel string, alert bool, willExceed ...bool) string {
	switch {
	case over:
		return "⚠️  " + overLabel
	case unjudged != "":
		return "⚠️  UNKNOWN: " + unjudged
	case alert:
		return "⚠️  ALERT TRIGGERED"
	case slices.Contains(willExceed, true):
		return "⚠️  WILL EXCEED"
	}
	return "✅ OK"
}

// projectUncounted is what printUncountedReservations says counts the
// budget gate's reservations of projectID, which has neither a cost budget
// nor a volume quota (#3014): the global limits the gate counts them in,
// or none.
func projectUncounted(manager *cost.Manager, projectID string) string {
	// The project has no limit, so these are the global ones.
	var global string
	switch costs, volume := manager.WindowBudgetsApply(projectID), manager.VolumeQuotasApply(projectID); {
	case costs && volume:
		global = "the global cost budget and volume ceiling count"
	case costs:
		global = "the global cost budget counts"
	case volume:
		global = "the global volume ceiling counts"
	default:
		return "which no budget counts: neither this project's nor the global one has a limit"
	}
	return "which no limit of this project's counts, having none: " + global + " them until their records do " +
		"(`cargoship budget status --global`)"
}

// printUncountedReservations prints, for a status with neither a cost
// budget nor a volume limit, a section of its own for held, the budget
// gate's reservations (#3014): how many, what counts them, which counted
// says, and each. They were listed in its cost budget section, as counted
// by it. Nothing for none.
func printUncountedReservations(held []cost.GateReservation, counted string) {
	if len(held) == 0 {
		return
	}
	termsafe.Println()
	termsafe.Println("=== Budget Gate Reservations ===")
	termsafe.Printf("  Reserved:          %d by the budget gate, %s\n", len(held), counted)
	printReservationList(held)
}

// printReservedVolume prints the volume quota section's line for held, the
// budget gate's reservations, which the cost budget section lists, or, with
// no cost budget, the volume section (#2947, #3014): the volume of the
// uploads in flight, which the gate counts beside the volume recorded,
// against the quota, until their records count them. Nothing for none.
func printReservedVolume(held []cost.GateReservation) {
	var gb float64
	n := 0
	for _, r := range held {
		if r.Unreadable == "" {
			gb, n = gb+r.VolumeGB, n+1
		}
	}
	if n == 0 {
		return
	}
	termsafe.Printf("  Reserved:          %.2f GB, by %d of the budget gate's reservations, counted beside the volume recorded "+
		"until their records count them\n", gb, n)
}

// printGateReservations prints the cost budget section's lines for held,
// the budget gate's reservations it counts (#2880 review): how many, and
// each (printReservationList). Nothing for none.
func printGateReservations(held []cost.GateReservation) {
	if len(held) == 0 {
		return
	}
	termsafe.Printf("  Reserved:          %d by the budget gate, counted until their records count them\n", len(held))
	printReservationList(held)
}

// printReservationList prints a line for each of held, the budget gate's
// reservations (#2880 review): each upload in flight, each run that
// stopped with data no record counts, and each that stopped renewing its
// reservation holding such data (round 15), which a refusal names too,
// with the way on.
func printReservationList(held []cost.GateReservation) {
	for _, r := range held {
		name := "reservation " + termsafe.Line(r.ID)
		if r.UploadID != "" {
			name = "upload " + termsafe.Line(r.UploadID)
		}
		host := ""
		if r.Host != "" {
			host = " on " + termsafe.Line(r.Host)
		}
		until := r.CountedUntil().UTC().Format("2006-01-02 15:04 UTC") // round 15
		release := r.ReleaseCommand()                                  // #3018 review, round 5
		if !r.DatedBeyond.IsZero() {
			// #3002: counted as read. #3058 review: and then how its run
			// ended, with its ways on, which this hid. Round 5: unless it
			// gives them itself, which differ, so one set of steps is printed.
			termsafe.Printf("    ⚠️  %s\n", cost.DatedBeyondText(r))
			if r.DatedBeyondGivesWaysOn() {
				continue
			}
		}
		switch {
		case r.Unreadable != "":
			// #2880 review, round 7: by its own id. #2988 review, round 2:
			// which removes those with it that can't be counted, or, for one
			// whose id another has, both.
			release, what := cost.ReleaseCommand(r.ID), "it, and any other with its id that can't be counted either, keeping each that can be"
			if r.ID == "" {
				release, what = "cargoship budget release --unreadable", "it, and every other that can't be counted"
			}
			if r.UploadID == "" && r.ID == "" {
				name = "a reservation with no id"
			}
			// #2988: whose it is, and what its release costs, which the
			// refusal sends the user here to see first.
			made, left := "", ""
			if !r.Made.IsZero() {
				made = " at " + r.Made.UTC().Format("2006-01-02 15:04 UTC")
			}
			switch {
			case !r.Left.IsZero():
				left = ", which left it at " + r.Left.UTC().Format("2006-01-02 15:04 UTC") + ", holding data it stored"
			case r.SharedID && !r.Stopped: // its run's renewal replaces both
				left = ", which holds it, renewed until " + r.Expires.UTC().Format("2006-01-02 15:04 UTC")
			}
			if r.SharedID {
				termsafe.Printf("    ⚠️  %s can't be counted, so every gate refuses until %s: %s. It was made%s by a run%s%s. A run "+
					"in flight that holds that id writes its own in place of every reservation with it at its next renewal, "+
					"within 5 minutes; if the gate still refuses then, `%s` removes every reservation with that id, not only "+
					"this one. Either way, what the others' runs stored, if anything, is then counted by no record, so once they "+
					"are gone, for each of their uploads: %s\n", name, until, termsafe.Line(r.Unreadable), made, host, left,
					release, cost.ReleasedWaysText("", "", "")) // #2993
				continue
			}
			termsafe.Printf("    ⚠️  %s can't be counted, so every gate refuses until %s: %s. It was made%s by a run%s%s. `%s` "+
				"removes %s; but if its run stored data, a record then counts none of that once it is released: %s\n", name,
				until, termsafe.Line(r.Unreadable), made, host, left, release, what,
				cost.ReleasedWaysText(r.Project, r.Location, r.UploadID)) // #2993
		case r.Stopped:
			// #2880 review, round 15: kept for the data its run stored, its
			// run having stopped renewing it.
			termsafe.Printf("    ⚠️  %s\n", cost.StoppedReservationText(r))
		case r.Left.IsZero():
			termsafe.Printf("    %s: in flight%s since %s, renewed until %s\n", name, host, r.Made.UTC().Format("2006-01-02 15:04 UTC"),
				r.Expires.UTC().Format("2006-01-02 15:04 UTC"))
		case r.UploadID == "":
			termsafe.Printf("    ⚠️  %s: a run%s stopped at %s with data no record counts; held until %s; once that data is deleted "+
				"or counted, `%s` removes it\n", name, host, r.Left.UTC().Format("2006-01-02 15:04 UTC"), until, release)
		case !r.Completed.IsZero():
			// #2880 review, round 3: complete, so no resume settles it.
			// #3013: the dry run first, and what to check in it.
			termsafe.Printf("    ⚠️  %s: completed%s at %s, but no record counts it (its cost record failed); held until %s. %s\n",
				name, host, r.Completed.UTC().Format("2006-01-02 15:04 UTC"), until,
				cost.AdoptText(r.Project, r.Location, r.UploadID, release))
		case r.Series:
			// #2988: its writer may resume it, and can't delete it.
			termsafe.Printf("    ⚠️  %s: a ghostship cycle%s that failed at %s; what it stored is still in S3, an upload of its "+
				"own that no record counts, and the writer's later cycles keep it counted, until %s at the earliest. %s\n",
				name, host, r.Left.UTC().Format("2006-01-02 15:04 UTC"), until, cost.CycleWaysText(r, true))
		case r.Refused:
			// #2880 review, round 4: its resume state is marked refused, or gone.
			// #2988: each delete after its checks, as a refusal gives it.
			termsafe.Printf("    ⚠️  %s: refused%s at %s with data no record counts; held until %s. A check refused its "+
				"version, so no resume may complete it. %s\n", name, host, r.Left.UTC().Format("2006-01-02 15:04 UTC"), until,
				cost.DeleteWaysText(r, true))
		case r.StateRemoved:
			// #2880 review, round 6: its failure's cleanup removed its resume state.
			termsafe.Printf("    ⚠️  %s: failed%s at %s, and may have stored data no record counts; held until %s. Its cleanup "+
				"removed its resume state, so no resume can finish it. %s\n", name, host,
				r.Left.UTC().Format("2006-01-02 15:04 UTC"), until, cost.DeleteWaysText(r, true))
		case r.NoResume:
			termsafe.Printf("    ⚠️  %s: stopped%s at %s with data no record counts; held until %s. Its source is gone, so it "+
				"can't be resumed. %s\n", name, host, r.Left.UTC().Format("2006-01-02 15:04 UTC"), until,
				cost.DeleteWaysText(r, true))
		case r.Unconfirmed && r.Location != "":
			// #3018: S3 confirmed none of what its run sent as stored. Round
			// 4: said only of one that records its location, as the
			// release's help names it by.
			termsafe.Printf("    ⚠️  %s: stopped%s at %s, and may have stored data no record counts (S3 confirmed none of its "+
				"chunks or files as stored, but it sent writes S3 may hold); held until %s. Resuming it records it "+
				"(`cargoship resume %s`). %s\n", name, host, r.Left.UTC().Format("2006-01-02 15:04 UTC"), until,
				termsafe.Line(shellArg(r.UploadID)), cost.DeleteWaysText(r, true))
		default:
			termsafe.Printf("    ⚠️  %s: stopped%s at %s with data no record counts; held until %s. Resuming it records it "+
				"(`cargoship resume %s`). %s\n", name, host, r.Left.UTC().Format("2006-01-02 15:04 UTC"), until,
				termsafe.Line(shellArg(r.UploadID)), cost.DeleteWaysText(r, true))
		}
	}
}

func runBudgetList(ctx context.Context, warn io.Writer, store string, jsonOutput bool) error {
	// Load cost manager
	manager, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}
	noteBudgetsFromMirror(warn, manager)

	// Get all project budgets
	budgets := manager.ListProjectBudgets()

	if jsonOutput {
		data, err := json.MarshalIndent(budgets, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal JSON: %w", err)
		}
		termsafe.Println(string(data))
		return nil
	}

	// Format output
	if len(budgets) == 0 {
		termsafe.Println("No project budgets configured")
		return nil
	}

	termsafe.Printf("Project Budgets (%d total)\n\n", len(budgets))

	hasDVC := false
	hasNonDVC := false
	for _, budget := range budgets {
		if isDVCProject(budget.ProjectID) {
			hasDVC = true
		} else {
			hasNonDVC = true
		}
	}
	if hasDVC && hasNonDVC {
		termsafe.Println("=== DVC Projects ===")
	}
	inDVCSection := hasDVC && hasNonDVC

	for i, budget := range budgets {
		if inDVCSection && i > 0 && !isDVCProject(budgets[i-1].ProjectID) && isDVCProject(budget.ProjectID) {
			termsafe.Println("=== DVC Projects ===")
		}
		if inDVCSection && i > 0 && isDVCProject(budgets[i-1].ProjectID) && !isDVCProject(budget.ProjectID) {
			termsafe.Println("=== Direct Upload Projects ===")
		}

		dvcLabel := ""
		if isDVCProject(budget.ProjectID) {
			dvcLabel = " [DVC]"
		}
		termsafe.Printf("Project: %s%s\n", budget.ProjectID, dvcLabel)
		if budget.MaxBudget > 0 {
			termsafe.Printf("  Cost Budget:    $%.2f\n", budget.MaxBudget)
		} else {
			termsafe.Println("  Cost Budget:    unlimited")
		}
		if budget.MaxVolumeGB > 0 {
			termsafe.Printf("  Volume Quota:   %.2f GB\n", budget.MaxVolumeGB)
		} else {
			termsafe.Println("  Volume Quota:   unlimited")
		}
		// #1474: the window, on every budget's lines (delta 3).
		if status, err := manager.GetProjectBudgetStatus(budget.ProjectID); err == nil && status.Window != nil {
			termsafe.Printf("  Window:         %s\n", windowDescription(status.Window, projectMonthHint(budget.ProjectID)))
		}
		termsafe.Println()
	}

	return nil
}

func runBudgetRemove(ctx context.Context, store, projectID string) error {
	// Load cost manager
	manager, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	// Remove project budget
	err = manager.RemoveProjectBudget(projectID)
	if err != nil {
		return fmt.Errorf("failed to remove project budget: %w", err)
	}

	termsafe.Printf("✅ Budget removed for project: %s\n", projectID)
	termsafe.Println("   Project will now use global budget and quota settings")

	return nil
}

// isDVCProject returns true when the project ID is associated with DVC operations.
// Projects named "dvc_cache" or starting with "dvc_" are treated as DVC projects.
func isDVCProject(id string) bool {
	return id == "dvc_cache" || strings.HasPrefix(id, "dvc_")
}

// noteBudgetsFromMirror says on w when the budgets m holds were read from
// the S3 store's local mirror, which may be stale, S3 having refused or
// failed the read (#1987 review I2). `budget status`, `budget status
// --global` (round 3) and `budget list` showed them as the store's, saying
// nothing. The budget gate refuses an upload a cost budget or volume quota
// applies to then (cost.Manager.CheckWindowBudgets,
// cost.Manager.CheckProjectVolumeQuota).
func noteBudgetsFromMirror(w io.Writer, m *cost.Manager) {
	if err := m.BudgetsFromMirror(); err != nil {
		_, _ = fmt.Fprintf(w, "⚠️  %v. The budgets shown may not be the store's, "+
			"and an upload a cost budget or volume quota applies to is refused until S3 can be read\n", err)
	}
}

// costManagerClock, when set, is the accrual clock of each cost manager the
// commands load (cost.Manager.SetAccrualClock), in place of the wall clock.
// A test pins it (#2122).
var costManagerClock func() time.Time

// loadCostManager loads the cost manager from the budget store the
// budget-checked commands enforce from (see gateBudgetStore).
func loadCostManager(ctx context.Context) (*cost.Manager, error) {
	return loadCostManagerAt(ctx, "")
}

// loadCostManagerAt loads the cost manager from the budget store named by store,
// a `budget --store` value; empty selects the gates' store, as budgetStoreSpec
// says.
func loadCostManagerAt(ctx context.Context, store string) (*cost.Manager, error) {
	spec, err := budgetStoreSpec(store)
	if err != nil {
		return nil, err
	}

	// Load AWS config (#989: the config file's aws.region / aws.profile too)
	awsCfg, err := loadAWSConfig(ctx, "", "")
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	// #1391: the config file's cost_control.require_live_pricing and contract
	// pricing, so the gate enforces budgets on net prices.
	cargoConfig := costConfig()

	// Create cost manager
	manager, err := cost.NewManagerWithStoreSpec(ctx, &cargoConfig.CostControl, awsCfg, nil, spec)
	if err != nil {
		return nil, fmt.Errorf("failed to create cost manager: %w", err)
	}
	if costManagerClock != nil {
		manager.SetAccrualClock(costManagerClock)
	}

	return manager, nil
}

// historyLine is budget status's line of the history its figures cover, since
// start, days long. #2331: one day is "1 day", not "1 days".
func historyLine(start string, days int) string {
	unit := "days"
	if days == 1 {
		unit = "day"
	}
	return fmt.Sprintf("History: since %s (%d %s). The volume quota and the figures below are cumulative; "+
		"the cost budget is enforced on its window.", start, days, unit)
}
