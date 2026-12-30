package cmd

// `budget entry` (#2036): an accrual entry closed, or its data re-attributed
// to another project, by hand, from a time given. The plan and its write are
// the cost package's (cost.Manager.ChangeEntry); this file reads the flags
// and says what was, or would be, written.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// entryOptions is what `budget entry close` or `budget entry reattribute`
// was asked.
type entryOptions struct {
	op         cost.HandOp
	project    string
	to         string
	upload     string
	location   string
	noLocation bool
	class      string
	entry      string
	at         string
	note       string
	apply      bool
	jsonOutput bool
	// stderr is where the warning of a project a written change put over
	// its cost budget goes; nil discards it.
	stderr io.Writer
}

// newBudgetEntryCmd builds `budget entry` and its subcommands; store is the
// parent's --store value.
func newBudgetEntryCmd(store *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "entry",
		Short: "Close an accrual entry, or re-attribute it to another project, by hand",
		Long: `Change an accrual entry by hand, where no budget reconcile run can: close
it, or re-attribute its data to another project, from a time you give. Each
change is recorded as made by hand, with when it was made and a note of
why, so a later reconcile, or anyone reading the ledger, tells it from a
change a listing made.

Each is a dry run unless --apply is given: it says what it would write, and
each project's budget window total before and after, and writes nothing.
The entry is named by its project, upload, location and class, as budget
reconcile reports it; --entry picks one where more than one open entry
matches.

  close        the entry no longer stands for its data from --at: its
               storage is counted to then, and the rest of its class's
               minimum storage duration is booked then as early deletion, as
               S3 bills a delete. It is for data that is gone, or counted by
               another entry, where no reconcile closes it. Data that is
               still listed is adopted again by the next reconcile with
               --adopt, so where the data is another project's, re-attribute
               it instead.
  reattribute  the entry's data is the project's that --to names from --at:
               the entry is closed then, with no early deletion, and a
               continuation of it is opened in that project, which keeps the
               entry's start, so its minimum still counts from the upload,
               and its rate and re-pricings from then. The two projects count
               what the entry counted alone: its own project to --at, the
               other from it. It is two saves, the continuation first; if
               the second fails, both count the data from --at, which errs
               high, until the same command is run again, which finishes it
               whatever became of the entry since.

A change the ledger holds already writes nothing again. Volume quotas count
the legacy records, which keep their project, so they don't change: only
cost moves. With --apply, a change that puts a project over its cost budget
is warned of on stderr, since the budget gate then refuses its uploads.

Examples:
  # What a close by hand would write
  cargoship budget entry close project1 --upload 1a2b3c --location s3://my-bucket/backups \
    --class STANDARD --at 2026-11-30 --note "deleted with the bucket's console"

  # Make an entry's data another project's from 30 November
  cargoship budget entry reattribute project1 --to project2 --upload 1a2b3c \
    --location s3://my-bucket/backups --class STANDARD --at 2026-11-30 \
    --note "project2 took the dataset over" --apply
`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := refuseInheritedJSON(cmd); err != nil { // #2958
				return err
			}
			return cmd.Help()
		},
	}
	for _, sub := range []*cobra.Command{newBudgetEntryChangeCmd(store, cost.HandClose), newBudgetEntryChangeCmd(store, cost.HandReattribute)} {
		run := sub.RunE
		sub.RunE = func(c *cobra.Command, args []string) error {
			if err := run(c, args); err != nil {
				return err
			}
			noteGateStore(c.ErrOrStderr(), *store)
			return nil
		}
		cmd.AddCommand(sub)
	}
	return cmd
}

// newBudgetEntryChangeCmd builds `budget entry close` or `budget entry
// reattribute`, as op says.
func newBudgetEntryChangeCmd(store *string, op cost.HandOp) *cobra.Command {
	o := entryOptions{op: op}
	cmd := &cobra.Command{
		Use:   "close <project-id>",
		Short: "Close an accrual entry by hand, from a time given",
		Long: `Close an accrual entry by hand: from --at, it no longer stands for its data.
Its storage is counted to then, and the rest of its class's minimum storage
duration is booked then as early deletion, as S3 bills a delete, which errs
high where the data wasn't deleted but is counted elsewhere. It is a dry run
unless --apply is given.

--at is no earlier than when the entry was recorded, the last close a
listing made of it, or the accrual its project's digest has settled, and no
later than now. An entry budget reconcile opened at its snapshot and dated
before it (an adoption, a move or an --attribute entry) was recorded at the
snapshot, whose listing saw its data stored: where its data is another
project's, budget entry reattribute moves it from as early as its start.
--note says why, and is recorded with the close.`,
		Example: `  cargoship budget entry close project1 --upload 1a2b3c --location s3://my-bucket/backups \
    --class STANDARD --at 2026-11-30 --note "deleted with the bucket's console" --apply`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.project = args[0]
			o.stderr = cmd.ErrOrStderr()
			return runBudgetEntry(cmd.Context(), cmd.OutOrStdout(), *store, o)
		},
	}
	if op == cost.HandReattribute {
		cmd.Use = "reattribute <project-id>"
		cmd.Short = "Make an accrual entry's data another project's by hand, from a time given"
		cmd.Long = `Re-attribute an accrual entry's data by hand: from --at it is the project's
that --to names. The entry is closed then, with no early deletion, and a
continuation of it is opened in that project from then, which keeps the
entry's start and minimum, its upload, location, class and region, what it
stores then, and the rate in force then with its later re-pricings. The two
projects count what the entry counted alone. A delete within the minimum
books the rest of it in the project whose data it is then. It is a dry run
unless --apply is given.

--at is bounded as budget entry close's is, but for an entry budget
reconcile opened at its snapshot and dated before it (an adoption, a move
or an --attribute entry), whose listing saw all it stores, or for the
continuation a re-attribute of one opened, it may be as early as the
entry's start: that moves whose its data was, which the listing doesn't
contradict. --to may name a project with no budget set. It is two saves, the continuation first, on either store, since
on an S3 store the two projects' entries may be in different objects: if
the second fails, both count the data from --at, which errs high, and every
other change of the entry is refused until the same command, run again,
writes the close. That finishes it whatever became of the entry since: where
a later settlement, or a close, took the entry past --at, its close is at
the latest of them, and both projects count the data to then, which errs
high; where another change closed it, there is no close to write. One
re-attribute of an entry is under way at a time: another, begun meanwhile,
is refused.

It settles a reconcile's mixed_projects hold, where an entry's data is
another project's now: that project's next reconcile books it.`
		cmd.Example = `  cargoship budget entry reattribute project1 --to project2 --upload 1a2b3c \
    --location s3://my-bucket/backups --class STANDARD --at 2026-11-30 \
    --note "project2 took the dataset over" --apply`
	}
	f := cmd.Flags()
	f.StringVar(&o.upload, "upload", "", "The upload ID of the entry")
	f.StringVar(&o.location, "location", "", "The s3://bucket/prefix the entry is recorded under")
	f.BoolVar(&o.noLocation, "no-location", false, "Name an entry recorded with no location (one adopted from a release before v0.52.0), in place of --location")
	f.StringVar(&o.class, "class", "", "The entry's storage class, as S3 lists it (STANDARD, GLACIER_IR, ...)")
	f.StringVar(&o.entry, "entry", "", "The entry's ID, in full or the 12 characters a report prints; needed only when more than one open entry matches")
	f.StringVar(&o.at, "at", "", "When the change takes effect: RFC 3339, or a date at midnight UTC; no later than now")
	f.StringVar(&o.note, "note", "", "Why the change is made, recorded with it (at most 500 printable characters)")
	if op == cost.HandReattribute {
		f.StringVar(&o.to, "to", "", "The project whose data the entry's is from --at")
	}
	f.BoolVar(&o.apply, "apply", false, "Write the change to the accrual ledger (default: a dry run that writes nothing)")
	f.BoolVar(&o.jsonOutput, "json", false, "Output as JSON")
	return cmd
}

// runBudgetEntry makes o's change by hand on the budget store store, and
// writes what it did, or would do, to w. A change that can't be made is a
// usage error, and writes nothing.
func runBudgetEntry(ctx context.Context, w io.Writer, store string, o entryOptions) error {
	var at time.Time
	if o.at != "" {
		t, err := parseTimeArg(o.at)
		if err != nil {
			return fmt.Errorf("%w: --at %q isn't an RFC 3339 time (2026-11-30T12:00:00Z) or a date (2026-11-30); nothing was changed", ErrUsage, o.at)
		}
		at = t
	}
	mgr, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}
	rep, err := mgr.ChangeEntry(ctx, cost.HandRequest{
		Op: o.op, Project: o.project, To: o.to, UploadID: o.upload, Location: o.location, NoLocation: o.noLocation,
		Class: o.class, Entry: o.entry, At: at, Note: o.note,
	}, o.apply)
	if errors.Is(err, cost.ErrHandChange) {
		return fmt.Errorf("%w: %w; nothing was changed", ErrUsage, err)
	}
	if err != nil {
		return err
	}
	if o.jsonOutput {
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal JSON: %w", err)
		}
		_, _ = fmt.Fprintln(w, string(data))
	} else {
		printEntry(w, rep)
	}
	if o.stderr != nil {
		warnOverBudget(o.stderr, rep)
	}
	return nil
}

// printEntry writes rep as text.
func printEntry(w io.Writer, rep cost.HandReport) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	where := fmt.Sprintf("under %q", rep.Location)
	if rep.Location == "" {
		where = "with no location"
	}
	what := "Close"
	if rep.Op == cost.HandReattribute {
		what = fmt.Sprintf("Re-attribute to project %q", rep.To)
	}
	at := rep.At.UTC().Format(time.RFC3339)
	p("%s, by hand, of entry %s (project %q, upload %q %s, in %q), from %s (UTC):\n",
		what, shortID(rep.EntryID), rep.Project, rep.UploadID, where, rep.Class, at)
	p("  %s in %d objects; note %q, made at %s\n", formatBytes(rep.Bytes), rep.Objects, rep.Note, rep.Ran.UTC().Format(time.RFC3339))
	if rep.Op == cost.HandReattribute {
		p("  closed then, with no early deletion; its continuation, entry %s, is project %q's from then, keeping its start and minimum\n",
			shortID(rep.ContinuationID), rep.To)
		switch {
		case rep.ClosedOtherwise && !rep.ClosesAt.IsZero():
			p("  another change closed the entry at %s, so both projects count its data from --at to then, which errs high\n",
				rep.ClosesAt.UTC().Format(time.RFC3339))
		case rep.ClosedOtherwise:
			p("  another change closed the entry, so there is no close of it to write\n")
		case !rep.ClosesAt.IsZero():
			p("  its close is at %s, not --at: its accrual was settled, or a close measured it, to then, so both projects count its data from --at to then, which errs high\n",
				rep.ClosesAt.UTC().Format(time.RFC3339))
		}
	} else {
		if !rep.ClosesAt.IsZero() {
			p("  its close is at %s, not --at: this close was under way, and its accrual was settled, or a close measured it, to then since, "+
				"which counts its storage from --at to then, which errs high\n", rep.ClosesAt.UTC().Format(time.RFC3339))
		}
		p("  its storage counted to then, and the rest of its minimum booked then as early deletion: %s list / %s net\n",
			dollars(rep.EarlyDeletion.ListCost), dollars(rep.EarlyDeletion.NetCost))
	}
	if len(rep.Totals) > 0 {
		p("\nBudget window totals, as the budget gate projects them (net), before and after:\n")
		for _, t := range rep.Totals {
			window := string(t.Window)
			if !t.WindowStart.IsZero() && !t.WindowEnd.IsZero() {
				window += fmt.Sprintf(", %s to %s", t.WindowStart.UTC().Format(time.DateOnly), t.WindowEnd.UTC().AddDate(0, 0, -1).Format(time.DateOnly))
			}
			budget := "no cost budget"
			if t.Budget > 0 {
				budget = "a cost budget of " + dollars(t.Budget)
			}
			over := ""
			if t.Over {
				over = ", over its budget"
			}
			p("  project %q (%s window, %s): %s, then %s%s\n", t.Project, window, budget, dollars(t.Before.NetCost), dollars(t.After.NetCost), over)
		}
	}
	p("\n")
	done := rep.Closed && (rep.Op == cost.HandClose || rep.Opened)
	switch {
	case done && rep.Apply:
		p("The ledger holds this change already, so nothing was written.\n")
	case done:
		p("The ledger holds this change already, so --apply writes nothing.\n")
	case rep.ClosedOtherwise && !rep.Apply:
		p("Dry run: nothing is written. The entry is closed already, so --apply writes no close of it.\n")
	case rep.ClosedOtherwise && rep.Written:
		p("Written to the accrual ledger: the re-attribute is no longer under way. The entry was closed already, so no close of it was written.\n")
	case rep.ClosedOtherwise:
		p("The entry is closed already, so there was no close of it to write, and nothing was written.\n")
	case rep.Op == cost.HandReattribute && rep.Opened && !rep.Apply:
		p("Its continuation was written by an earlier run whose second save didn't complete, so both count the data from %s, which errs high; --apply writes the entry's close.\n", at)
	case !rep.Apply:
		p("Dry run: nothing is written. --apply writes this change.\n")
	case rep.Written:
		p("Written to the accrual ledger.\n")
	}
}

// warnOverBudget warns on w of each project rep's written change put, or
// kept, over its cost budget, its total raised: the budget gate refuses
// every upload of it while it is.
func warnOverBudget(w io.Writer, rep cost.HandReport) {
	if !rep.Written {
		return
	}
	for _, t := range rep.Totals {
		if t.Over && t.After.NetCost > t.Before.NetCost {
			_, _ = fmt.Fprintf(w, "warning: project %q's %s budget window total is now %s (net), over its cost budget of %s, so the budget gate refuses "+
				"its uploads until data past its minimum storage duration is deleted, the budget raised, or the window ends\n",
				t.Project, t.Window, dollars(t.After.NetCost), dollars(t.Budget))
		}
	}
}
