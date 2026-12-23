package cmd

// `budget reconcile` (#1477): the accrual ledger checked against an S3
// listing of where its uploads are stored. The plan and its write are the
// cost package's (cost.Manager.Reconcile); this file lists the locations and
// says what was found.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// reconcileOptions is what `budget reconcile` was asked.
type reconcileOptions struct {
	project     string
	locations   []string
	bucketsGone []string
	apply       bool
	adopt       bool
	jsonOutput  bool
	verbose     bool // list each entry not re-priced, not just their count
	minAge      time.Duration
	region      string
	// movedAt is each --moved-at UPLOAD=TIME (parseMovedAt).
	movedAt []string
	// attribute is each --attribute UPLOAD:CLASS=TIME (parseAttribute), and
	// note --note, why (#2036).
	attribute []string
	note      string
	// stderr is where a warning goes: a location only other projects'
	// entries name that S3 denied listing. nil discards it; the report
	// names it either way.
	stderr io.Writer
}

// reconcileClient is what `budget reconcile` reads a bucket with: a listing
// of it, and the GET of a manifest, which it reads only under a prefix
// path.Join changes (cleanedFiles, #2095).
type reconcileClient interface {
	s3.ListObjectsV2APIClient
	GetObject(ctx context.Context, in *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// reconcileLister makes the client bucket is read with, and says the
// bucket's region once it has been listed.
type reconcileLister func(ctx context.Context, bucket string) (reconcileClient, func() string, error)

// newBudgetReconcileCmd builds `budget reconcile`; store is the parent's
// --store value.
func newBudgetReconcileCmd(store *string) *cobra.Command {
	var o reconcileOptions
	cmd := &cobra.Command{
		Use:   "reconcile [project-id]",
		Short: "Check the accrual ledger against what S3 stores",
		Long: `Check the accrual ledger against an S3 listing of where its uploads are
stored, so deletions, lifecycle transitions and sizes that changed outside
CargoShip show up in the budget's figures.

It is a dry run unless --apply is given: it says what it would change and
writes nothing. With --apply it writes those changes, and says exactly what
it wrote. Nothing is ever rewritten: what it finds is written as closes,
re-pricings and new entries dated at the snapshot, the store's time when the
listing began, but a move's, which are dated when the move was made. With
--apply it also records, beside the accrual ledger, each location it listed
in full, at the snapshot, with the uploads storing data there (the listing
record), which bounds a later move there made by S3 Replication (replica).

For each upload it finds one of these, each with a code that --json gives:
  gone           none of the upload's objects is stored, where its entry is
                 recorded or under another location listed that no other
                 open entry of it is recorded under: its entry is closed
                 at the snapshot. The data left at some time between when the
                 ledger last saw it (its upload, or the last correction of
                 its size) and the snapshot, so its storage is counted to the
                 snapshot, which errs high. Before the class's minimum
                 storage duration it makes no difference: the rest of the
                 minimum is charged either way.
  class_closed   none of it is in its entry's class now (a lifecycle rule
                 moved it): that entry is closed, which charges the rest of
                 the class's minimum, as S3 bills a transition, and
  class_opened   an entry is opened for it in the class it is in now, from
                 the snapshot, at today's price (the AWS Price List's, else
                 the dated fallback table's), with no requests. Its minimum
                 counts from the snapshot, later than S3 counts it, which
                 errs high.
  resized        its stored size in its class differs: its entry is corrected
                 to the size listed from the snapshot on. A measured entry
                 that shrank is charged as deleted, early deletion with it.
                 An entry priced on its raw size is measured from then on;
                 its past stays as recorded. An upload stored inside its
                 upload's root (<prefix>/uploads/<A>/nested) is counted in
                 its own entry, and left out of A's: where A's entry may
                 have counted its objects too, as a release before v0.55.0
                 did, the cut by them is charged as deleted too, once, which
                 errs high, and the reason names them.
  nested_counted an upload stored inside another's root has its own entry
                 now, which counts its objects, and the listing record shows
                 the other's entry counted them too: a run with --apply
                 measured it while they were stored and had no entry, and
                 it hasn't changed since. Its share of them is closed at the
                 snapshot as a count made twice, with no early deletion,
                 since none of them was deleted; the rest of it is judged
                 as any entry is.
  counted_twice  a direct upload before v0.52.0 to a prefix path.Join changes
                 (s3://b/x//y) stored its files under the prefix cleaned
                 (s3://b/x/y), and its entries where the manifest is stand
                 for them too, in whatever class they are now, as --adopt
                 opened one before v0.54.0: its entry under the prefix
                 cleaned is closed, or cut to what else is stored there, at
                 the snapshot, so what the two counted before stays counted
                 twice. None of the files was deleted, so where that entry
                 counted nothing else, the close books no early deletion.
                 An entry priced on its raw size is judged by its objects,
                 where it records them. Where it counted more, the part
                 counted there too is closed so, and only the rest books
                 early deletion, as any close does. So is an entry of an
                 upload's record beside one reconcile opened in its class
                 (as --adopt does) while it had no location, which counts
                 all of that class stored there: it is closed, up to what
                 that one counts.
  located        an entry with no location (one adopted from a release before
                 v0.52.0) was matched by its upload ID to one location, where
                 its upload's other open entries are recorded or a location
                 listed holds the upload: one that holds it, or that a
                 --location names. It is given that location, so later runs
                 check it unasked, and reconciled with the upload's other
                 entries there, as one upload.
  adopted        with --adopt, data no open entry stands for is opened in the
                 project named, from the snapshot.
  moved_closed   with --adopt, an upload moved outside CargoShip (moved,
                 below) is reconciled as S3 bills a move, a copy to the new
                 location and a delete at the old one once each object is
                 copied: the project's entries of it are closed when the move
                 ended, the latest LastModified of its data where it is now in
                 the classes adopted, or later where a snapshot the ledger
                 holds saw them, which charges the rest of each one's minimum
                 there, and
  moved_opened   its data is opened in the project named where it is now,
                 per class, from the earliest LastModified of its data there
                 in that class, at that location's region, with a minimum of
                 its own. That errs high by at most the dearer of the two
                 rates over the move, from the first copy to the last, and low
                 only if the old copy was deleted after the move ended and
                 after every snapshot that saw it. A move made with S3
                 Replication isn't dated so (replica). A move that ended before the months
                 the ledger has settled is closed where they end, which errs
                 high. Where the upload's entries are in more than one
                 project, only the data in the classes of the project's own
                 entries is adopted, and the rest is reported. Its entries
                 with no location are closed too, when that is the one
                 location listed that holds any of it. Restoring an archived
                 object to copy it, the requests, and the transfer between
                 regions aren't counted.
  repriced      its data didn't change, but its price did: the AWS Price
                 List, or a price override, prices it otherwise than the
                 rate in force, or the contract pricing changed its net
                 price. It accrues at the new rate from the snapshot on, and
                 what it accrued before keeps its rate. A contract change
                 counts from the reconcile that sees it, never before. Its
                 minimum storage duration still counts from its start, and
                 an early deletion is charged once, at the rate in force
                 when the data is deleted.
  attributed     with --adopt and --attribute UPLOAD:CLASS=TIME, data
                 counted by no project's budget (replica, below) is opened
                 by hand in the project named from TIME, at that location's
                 region, recording --note. TIME is when the copy there was
                 made, no earlier than the latest close, or record, of the
                 entries it may be a copy of, to which their storage is
                 booked, and no later than when a run first listed it so,
                 which the report gives (first_listed): a run with --apply
                 records that first sighting, so the wait before attributing
                 it isn't left out. --attribute is read from the right, so an
                 upload ID holding ':' or '=' is read as given.

An entry is re-priced only to the AWS Price List's price or an override's,
never to the dated fallback table's. Where the Price List doesn't answer for
it, and no override applies, it keeps its rate, and is counted as not
re-priced (fallback_price) under its reason. --verbose lists each such
entry, and --json gives them all. The contract pricing and price overrides
are the ones in this machine's config: run reconcile from one place, since
two machines with different configs re-price entries back and forth.
Intelligent-Tiering's monitoring fee is the built-in table's, so a change of
it alone, with a release, re-prices nothing.

It leaves an entry as it is, and says why, when it can't tell:
  bucket_not_found  S3 answered that the bucket doesn't exist. A wrong
                 endpoint answers that too, so nothing in it is closed unless
                 --bucket-gone names the bucket. The command then exits 1,
                 since those entries are unreconciled.
  recent         the upload was recorded, or an entry of it closed, within
                 --min-age of the snapshot: the listing may have missed what
                 it stored. A later run judges it.
  manifest_only  its manifest is stored with nothing else under
                 uploads/<id>/. A direct upload before v0.31.0 stored its
                 files at <prefix>/<path>, outside it, so its data may be
                 there still. Or, under a prefix with an interior //, or a
                 . or .. segment, reconcile can't count all of a direct
                 upload's files, so it counts none; a warning says why. An
                 entry of such an upload recorded where none of it is
                 stored stays open too, naming where it is: it may have
                 been moved there, and --adopt books no move it can't size.
                 Not where the run counts such an upload's files under the
                 prefix cleaned (s3://b/x/y for s3://b/x//y), with its entry
                 there, as the listing record says: an entry where its
                 manifest is, of its own data there, is gone once that data
                 is deleted.
  not_found      it has no location, and its upload isn't under any location
                 listed, or is matched only by where its other entries are
                 recorded, which the reason names: --location with it checks
                 it there. It is never closed for that: it may be stored
                 anywhere.
  ambiguous      it has no location, and its upload is under, or recorded
                 under, more than one location. Such an entry stands for its
                 upload's data only at one location no other entry stands
                 for, where it counts at least what is stored, class by
                 class; otherwise the data is reported untracked, naming it.
  moved          none of the upload is where its entry is recorded, or its
                 bucket is gone, but another location listed holds it in a
                 class no open entry recorded there is in, and no open entry
                 of the upload in the entry's project is recorded there: it
                 may have been moved there. Without --adopt its entries stay open, counted
                 at their recorded rates, and close once no location listed
                 holds it. If it is at one such location, and they count at
                 least what is stored there, class by class, in bytes and
                 objects, the data there isn't reported; otherwise it is
                 reported untracked. With --adopt they are moved
                 (moved_closed, moved_opened), unless the data there can't
                 be adopted yet, its listing gives no times, or an entry of
                 the upload with no location can't be closed with them: then
                 they stay, and the reason says why. A run without --adopt
                 gives that reason too, naming no run, where a run with
                 --adopt would refuse the move. While the data at one
                 location the move adopts can't be adopted yet (no final
                 manifest, or within --min-age), the move waits: the data
                 at the others is reported moved, naming the location it
                 waits for, and isn't adopted, so the entries count it once;
                 the first run that can adopt it books the whole move. Where
                 a move is refused for good, but data where the upload is
                 now is adopted, its entries that data counts all of, in
                 their class, are closed as gone then, at the snapshot, so
                 they aren't counted beside it.
  replica        it was moved, but its data where it is now was last
                 modified no later than the ledger knows its entries' data
                 was written (when they were recorded, or a later correction
                 found more of it): S3 Replication keeps the LastModified of
                 what it copies, so the listing can't date the move. Nothing
                 is booked: its entries stay open at their recorded rate,
                 and the data there isn't adopted, until a run with --adopt
                 can bound it. Where a listing of where it is now that a run
                 with --apply recorded found none of the upload there, the
                 copy was made after the latest such listing, however many
                 found it there since: the data there is opened from the
                 later of that listing and its earliest LastModified there
                 (from the listing, for a class any of whose data there was
                 last modified after the entries' data was written), and the
                 entries are closed at the snapshot, which errs high. Or
                 --moved-at UPLOAD=TIME dates it. TIME is when the copy
                 there was made, between when the latest of the entries was
                 recorded, or that listing, and the snapshot: the data there
                 is opened from TIME, and the entries are closed then, or
                 where a later snapshot saw them.
                 If the old copy was deleted well after TIME, its cost from
                 then to its deletion, past the last snapshot that saw it,
                 isn't booked. A run that doesn't list where it is now closes
                 its entries as gone; data elsewhere as old as what they
                 stood for, where all of the upload's entries under a
                 location are closed, is then reported replica too, not
                 adopted or opened in another class, until --moved-at dates
                 it, at or after their close, to which their storage is
                 booked. Give that location with --location until then.
                 Where those entries are in more than one project, each
                 class there is the project's whose entries were in it, where
                 it is no more than they stood for, and each project dates
                 its own, at or after its entries' close. A class only an
                 open entry elsewhere was in is another copy of it, adopted
                 by that entry's project's run. Where entries of more than
                 one were in it, or none was, or it is more than they stood
                 for, whose it is can't be told: no run books it, and every run
                 reports it, and warns on stderr, as counted by no project's
                 budget, with its rate, a month of it, and when it was first
                 listed so. That errs low, and the budget gate doesn't see it,
                 until a run of the project whose it is attributes it by hand
                 (attributed). --moved-at is refused for it.
  unlisted      with a project: none of the upload is where its entry is
                 recorded, or its bucket is gone, but S3 denied listing a
                 location only other projects' entries are recorded under,
                 where it may have been moved: it stays open, and the reason
                 names the location and the permission a run needs to list
                 it.
  mixed_projects, shared_class, empty_objects, bad_location
                 its upload can't be matched to one entry, or listed. Where
                 the upload's entries are in more than one project, data in a
                 class none of the entries under its location is in, and that
                 is no one project's, is reported mixed_projects, naming them,
                 and isn't adopted; an entry there none, or less, of whose
                 data is in its class now stays open while that data may be
                 its own. No run books such data, so the entry stays open for
                 as long as that data is listed there so, unless it is
                 re-attributed by hand to the project whose data it is now
                 (budget entry reattribute), whose next run books the data.
Data that no open entry stands for is reported as untracked
(untracked, no_final_manifest, recent). --adopt opens it only in a project
whose entries may stand for it, or whose entries are under its location
when none of its upload has an open entry; otherwise the reason names the
run that adopts it, so its spend doesn't move to another project.

It lists the locations of the open entries, and each --location: under each
it lists <prefix>/uploads/ (and <prefix>//uploads/, where a release before
#1012 put some), paginated, which needs only s3:ListBucket on each bucket.
Every object under uploads/<id>/ but its manifests, partial manifests and
compaction backups is the upload's data. It writes only the budget store's
accrual ledger and its listing record (accrual/* on an S3 store; on a local
store, budgets.accrual.json and budgets.accrual-listings.json beside its
file), and only with --apply. With a project it lists
every project's locations too, so it judges that project's entries as a run
of every project does (an upload moved to another project's location is
moved there, not gone), and changes only them. A listing that fails stops
the run before it writes anything, but for one: with a project, S3 denying
a location only other projects' entries are recorded under is a warning,
and that run closes none of the project's entries as gone, or in a move
(unlisted).

Noncurrent versions and incomplete multipart uploads aren't listed: in a
versioned bucket a deleted upload is closed as gone though its noncurrent
versions are still billed, which errs low. An S3-compatible endpoint that
lists every object as STANDARD, or with no class, makes an entry in another
class look moved (class_closed books its minimum), which errs high.

Examples:
  # What would change, for every project
  cargoship budget reconcile

  # Give the entries adopted from a release before v0.52.0 a location
  cargoship budget reconcile project1 --location s3://my-bucket/backups --apply

  # Write what a project's listing found
  cargoship budget reconcile project1 --apply

  # Open entries for data under a location that nothing recorded
  cargoship budget reconcile project1 --location s3://my-bucket/backups --adopt --apply

  # Close the entries in a bucket you deleted
  cargoship budget reconcile --bucket-gone old-bucket --apply

  # Book an upload moved with S3 Replication, copied on 30 November
  cargoship budget reconcile project1 --adopt --moved-at 1a2b3c=2026-11-30 --apply

  # Attribute by hand a copy whose it is no run can tell, made on 30 November
  cargoship budget reconcile project1 --adopt --attribute 1a2b3c:GLACIER_IR=2026-11-30 \
    --note "replicated for project1, by the bucket's tags" --apply

  # The plan as JSON, with a code for each change
  cargoship budget reconcile --json
`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				o.project = args[0]
			}
			o.stderr = cmd.ErrOrStderr()
			return runBudgetReconcile(cmd.Context(), cmd.OutOrStdout(), *store, o, s3ReconcileLister(o.region))
		},
	}
	cmd.Flags().StringArrayVar(&o.locations, "location", nil,
		"An s3://bucket/prefix to list, besides the entries' own; an entry with no location is matched to one by its upload ID (repeatable)")
	cmd.Flags().BoolVar(&o.apply, "apply", false, "Write the changes to the accrual ledger (default: a dry run that writes nothing)")
	cmd.Flags().BoolVar(&o.adopt, "adopt", false, "Open entries in the project named for data no open entry stands for")
	cmd.Flags().StringArrayVar(&o.bucketsGone, "bucket-gone", nil,
		"A bucket you confirm is gone: close its entries though S3's NoSuchBucket alone doesn't (repeatable)")
	cmd.Flags().DurationVar(&o.minAge, "min-age", cost.DefaultReconcileMinAge,
		"Leave uploads recorded, or closed, this recently before the snapshot for a later run")
	cmd.Flags().StringArrayVar(&o.movedAt, "moved-at", nil,
		"UPLOAD=TIME: when the copy where upload UPLOAD is now was made, for a move made with S3 Replication, which its listing can't date (RFC 3339, or a date in UTC); with --adopt (repeatable)")
	cmd.Flags().StringArrayVar(&o.attribute, "attribute", nil,
		"UPLOAD:CLASS=TIME: open data counted by no project's budget, upload UPLOAD's in CLASS, in the project named by hand, from TIME, when the copy was made (RFC 3339, or a date in UTC); with --adopt and --note (repeatable)")
	cmd.Flags().StringVar(&o.note, "note", "", "Why --attribute is given, recorded with each entry it opens (at most 500 printable characters)")
	cmd.Flags().StringVar(&o.region, "region", "", regionFlagUsage)
	cmd.Flags().BoolVar(&o.jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVarP(&o.verbose, "verbose", "v", false,
		"List each entry not re-priced (fallback_price), not just how many there are for each reason")
	return cmd
}

// parseMovedAt is each --moved-at UPLOAD=TIME (args) by upload: TIME in RFC
// 3339, or a date, midnight UTC. A malformed one, or an upload given twice,
// is a usage error.
func parseMovedAt(args []string) (map[string]time.Time, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make(map[string]time.Time, len(args))
	for _, arg := range args {
		upload, at, ok := strings.Cut(arg, "=")
		if !ok || upload == "" || at == "" {
			return nil, fmt.Errorf("%w: --moved-at %q isn't UPLOAD=TIME", ErrUsage, arg)
		}
		t, err := parseTimeArg(at)
		if err != nil {
			return nil, fmt.Errorf("%w: --moved-at %q: TIME %q isn't an RFC 3339 time (2026-11-30T12:00:00Z) or a date (2026-11-30)", ErrUsage, arg, at)
		}
		if _, dup := out[upload]; dup {
			return nil, fmt.Errorf("%w: --moved-at names upload %q twice", ErrUsage, upload)
		}
		out[upload] = t
	}
	return out, nil
}

// parseTimeArg is a time a flag gives: RFC 3339, or a date, midnight UTC.
func parseTimeArg(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		if t, err = time.Parse(time.DateOnly, s); err != nil {
			return time.Time{}, err
		}
	}
	return t.UTC(), nil
}

// parseAttribute is each --attribute UPLOAD:CLASS=TIME (args), read from the
// right: the last '=' splits off TIME, and the last ':' before it CLASS,
// which holds neither, so an upload ID holding either is read as given. TIME
// is read as --moved-at's is. A malformed one is a usage error; one given
// twice is the cost package's to refuse (ErrAttribute).
func parseAttribute(args []string) ([]cost.ReconcileAttribute, error) {
	var out []cost.ReconcileAttribute
	for _, arg := range args {
		head, at, _ := cutLast(arg, "=")
		upload, class, _ := cutLast(head, ":")
		if upload == "" || class == "" || at == "" {
			return nil, fmt.Errorf("%w: --attribute %q isn't UPLOAD:CLASS=TIME", ErrUsage, arg)
		}
		t, err := parseTimeArg(at)
		if err != nil {
			return nil, fmt.Errorf("%w: --attribute %q: TIME %q isn't an RFC 3339 time (2026-11-30T12:00:00Z) or a date (2026-11-30)", ErrUsage, arg, at)
		}
		out = append(out, cost.ReconcileAttribute{UploadID: upload, Class: class, At: t})
	}
	return out, nil
}

// cutLast is s cut around the last sep: before it, after it, and whether
// it was found; s and "" when it wasn't.
func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}

// s3ReconcileLister lists each bucket with a client of its own, which
// follows S3's wrong-region answers to the bucket's region.
func s3ReconcileLister(region string) reconcileLister {
	clients := map[string]*s3.Client{}
	return func(ctx context.Context, bucket string) (reconcileClient, func() string, error) {
		c, ok := clients[bucket]
		if !ok {
			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return nil, nil, fmt.Errorf("load the AWS config for bucket %q: %w", bucket, err)
			}
			c = newS3Client(cfg)
			clients[bucket] = c
		}
		return c, func() string { return cargoconfig.ClientBucketRegion(c, bucket) }, nil
	}
}

// runBudgetReconcile runs `budget reconcile` on the budget store store,
// listing with list, and writes what it found to w.
func runBudgetReconcile(ctx context.Context, w io.Writer, store string, o reconcileOptions, list reconcileLister) error {
	switch {
	case o.adopt && o.project == "":
		return fmt.Errorf("%w: --adopt opens the data it finds in a project; name it (budget reconcile PROJECT --adopt)", ErrUsage)
	case o.minAge < 0:
		return fmt.Errorf("%w: --min-age %s is negative", ErrUsage, o.minAge)
	}
	given := make([]string, 0, len(o.locations))
	for _, loc := range o.locations {
		bucket, prefix, err := cost.ParseLocation(loc)
		if err != nil {
			return fmt.Errorf("%w: --location: %w", ErrUsage, err)
		}
		given = append(given, cost.UploadLocation(bucket, prefix))
	}
	for _, b := range o.bucketsGone {
		if b == "" || strings.ContainsAny(b, "/:") {
			return fmt.Errorf("%w: --bucket-gone %q isn't a bucket name", ErrUsage, b)
		}
	}
	movedAt, err := parseMovedAt(o.movedAt)
	switch {
	case err != nil:
		return err
	case len(movedAt) > 0 && !o.adopt:
		return fmt.Errorf("%w: --moved-at dates a move that a run with --adopt books; give --adopt (budget reconcile PROJECT --adopt --moved-at UPLOAD=TIME)", ErrUsage)
	}
	attribute, err := parseAttribute(o.attribute)
	switch {
	case err != nil:
		return err
	case len(attribute) > 0 && !o.adopt:
		return fmt.Errorf("%w: --attribute opens data in the project named, which a run with --adopt does; give --adopt "+
			"(budget reconcile PROJECT --adopt --attribute UPLOAD:CLASS=TIME --note TEXT)", ErrUsage)
	case len(attribute) > 0 && o.note == "":
		return fmt.Errorf("%w: --attribute needs --note, saying why, which each entry it opens records", ErrUsage)
	case len(attribute) == 0 && o.note != "":
		return fmt.Errorf("%w: --note says why --attribute is given, and this run is given none, so nothing would record it", ErrUsage)
	}

	mgr, err := loadCostManagerAt(ctx, store)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}
	// Every project's locations, with a project too: one of its uploads
	// moved to where only another project's entries are recorded is judged
	// there as a run of every project judges it, moved and not gone, and the
	// run adopts only its own project's data there (#1969 review, round 4).
	// S3 denying a listing of such a location doesn't stop the run, where
	// each project's identity may list its own buckets alone: it closes none
	// of its project's entries as gone while one is unlisted. Any other
	// failure, and a denied listing of its project's own locations, stops it.
	mine := setOf(append(mgr.ReconcileLocations(o.project), given...))
	locations := slices.Sorted(maps.Keys(setOf(append(mgr.ReconcileLocations(""), given...))))
	// The listing record is read before any listing begins, so no record
	// written after this run lists a location bounds its move there
	// (#2066 review, M1).
	start := mgr.StartReconcile()
	at := start.At
	// #2694, and its review's first finding: an upload nested in another's
	// root owns its objects there (nestedElsewhere) only once the listing of
	// its own location has counted them. So the locations are listed last
	// first: one nested in an upload's root, s3://b/p/uploads/<A>/q, sorts
	// after s3://b/p and is listed before it. Each location is in
	// UploadLocation's form (ReconcileLocations, and given), never as an
	// entry spells it, so one recorded rooted, s3://b//p/uploads/<A>/q, is
	// s3://b/p/uploads/<A>/q here and is listed before s3://b/p too (the
	// #2718 review, round 5). That holds for every key the
	// rule reads (the #2718 review, round 4): only those under the listed
	// location's own uploads prefixes (manifest.UploadsPrefixes, never the
	// prefix path.Join cleans it to), and the location of an upload whose
	// root is under one of those has the listed one and a slash for a
	// prefix. Under the prefix cleaned, the listing reads only an upload's
	// root, and counts only the files its manifest names and strays in no
	// root that holds a manifest (addCleanedFiles), never a nested upload's
	// objects, so the order counts none twice there either. Each listed location adds the
	// uploads of its open entries (ReconcileOpenUploads, the predicate
	// ReconcileLocations lists locations by) to located. Before, an upload
	// was taken for the owner whenever its open entry recorded its location,
	// listed or not, and a run with --apply booked its objects deleted from
	// the outer upload's entry. One S3 denied the listing of adds them to
	// unlisted instead, and the outer upload whose root holds their objects
	// is left unmeasured on the run (listReconcileLocationCounting): the
	// #2718 review, round 3. Counted in the outer upload's, as a build before
	// #2694 counted them, they raised its entry on each run S3 denied the
	// listing, and the next run that listed it cut it again, booked deleted
	// with its early deletion each time. Each location's results keep their
	// place in locations.
	type listedAt struct {
		listing  *cost.ReconcileListing
		counted  cleanedCounts // the listing's (leaveCleanedCounted)
		unlisted bool
		beside   *besideCleaned // of a prefix path.Join changes, when the run lists the prefix cleaned
		keys     *listedKeys    // of a prefix another location the run lists cleans to (holdOwed)
		sums     *rootSums      // of the upload roots it and such another location both list (#2793)
	}
	results := make([]listedAt, len(locations))
	listed := setOf(locations)
	besides, keys := besideCleanedOf(locations, listed, mgr.ReconcileOpenUploads)
	sumKey, err := newRootKey() // #2793
	if err != nil {
		return err
	}
	located := map[string]map[uploadAt]bool{}      // by bucket
	unlistedAt := map[string]map[uploadAt]string{} // by bucket: the location S3 denied
	for i := len(locations) - 1; i >= 0; i-- {
		loc := locations[i]
		bucket, prefix, _ := cost.ParseLocation(loc) // each is one ParseLocation made
		why := ""
		if !mine[loc] {
			why = fmt.Sprintf(" (only another project's entries are recorded there, but project %q's uploads may have been moved there)", o.project)
		}
		denied := func(err error) bool {
			if mine[loc] || !isAccessDenied(err) {
				return false
			}
			results[i].unlisted = true
			if unlistedAt[bucket] == nil {
				unlistedAt[bucket] = map[uploadAt]string{}
			}
			for _, id := range mgr.ReconcileOpenUploads(loc) {
				unlistedAt[bucket][uploadAt{prefix: manifest.NormalizePrefix(prefix), id: id}] = loc
			}
			if o.stderr != nil {
				_, _ = fmt.Fprintf(o.stderr, "warning: S3 denied listing %q%s, so no entry of project %q is closed as gone, or in a move, on this run: %v\n",
					loc, why, o.project, err)
			}
			return true
		}
		c, region, err := list(ctx, bucket)
		if err != nil {
			if denied(err) {
				continue
			}
			return fmt.Errorf("list %q%s, so nothing was changed: %w", loc, why, err)
		}
		beside := besides[loc]
		var sums *rootSums
		if beside != nil || keys[loc] != nil { // #2793
			sums = newRootSums(sumKey)
		}
		uploads, nested, cleaned, missing, err := listReconcileLocationCounting(ctx, c, bucket, prefix, located[bucket], unlistedAt[bucket],
			beside, keys[loc], sums, o.stderr)
		if err == nil && !missing && manifest.CleanedPrefix(prefix) != "" { // #2136
			missing, err = holdCleanedRoots(ctx, c, bucket, prefix, mgr.ReconcileOpenUploads(loc), listed, uploads)
		}
		if err == nil && !missing { // #2141
			missing, err = holdRootedRoots(ctx, c, bucket, prefix, mgr.ReconcileOpenUploads(loc), rootedEntries(mgr.AccrualLedger(), loc),
				uploads)
		}
		if err != nil {
			if denied(err) {
				continue
			}
			return fmt.Errorf("%w%s; nothing was changed", err, why)
		}
		dropUnmeasuredCounts(uploads, cleaned)
		results[i] = listedAt{listing: &cost.ReconcileListing{Location: loc, Region: region(), BucketMissing: missing, Uploads: uploads,
			Nested: attachNested(uploads, nested)}, counted: cleaned, beside: beside, keys: keys[loc], sums: sums}
		if missing {
			continue
		}
		if located[bucket] == nil {
			located[bucket] = map[uploadAt]bool{}
		}
		for _, id := range mgr.ReconcileOpenUploads(loc) {
			located[bucket][uploadAt{prefix: manifest.NormalizePrefix(prefix), id: id}] = true
		}
	}
	// The #2764 review, finding 1: what the listing of a prefix cleaned
	// measures is known only once every location is listed, as the order
	// above doesn't put it first.
	index := make(map[string]int, len(locations))
	for i, loc := range locations {
		index[loc] = i
	}
	// #2457, #2480. #2558 review, M1: every location the run was to list,
	// one S3 denied it too, where an entry may keep the record's decision.
	open := make(openSizes, len(locations))
	for _, loc := range locations {
		open[loc] = mgr.ReconcileOpenSizes(loc)
	}
	for _, r := range results {
		if r.listing != nil && !r.listing.BucketMissing && r.beside != nil {
			there := results[index[r.beside.at]]
			holdOwed(r.listing.Uploads, r.counted, r.beside, there.listing, there.keys, open[r.listing.Location], o.stderr)
		}
	}
	listings := make([]cost.ReconcileListing, 0, len(locations))
	counted := make([]cleanedCounts, 0, len(locations))
	sums := make([]*rootSums, 0, len(locations))
	var unlisted []string
	for i, r := range results {
		switch {
		case r.unlisted:
			unlisted = append(unlisted, locations[i])
		case r.listing != nil:
			listings = append(listings, *r.listing)
			counted = append(counted, r.counted)
			sums = append(sums, r.sums)
		}
	}
	leaveCleanedCounted(listings, counted, sums, open, start.FilesAt, o.stderr) // #2110, item 2
	rep, err := mgr.Reconcile(ctx, cost.ReconcileRequest{
		Project: o.project, At: at, MinAge: o.minAge, Listings: listings, Given: given,
		BucketsGone: o.bucketsGone, Adopt: o.adopt, Unlisted: unlisted, MovedAt: movedAt,
		Attribute: attribute, Note: o.note, Start: start,
	}, o.apply)
	if errors.Is(err, cost.ErrMovedAt) || errors.Is(err, cost.ErrAttribute) {
		return fmt.Errorf("%w: %w; nothing was changed", ErrUsage, err)
	}
	// A listing record that wasn't written leaves the ledger as written:
	// the report says what it got, and the run exits 1 (#2066 review, L2).
	unrecorded := errors.Is(err, cost.ErrListingsNotRecorded)
	if err != nil && !unrecorded {
		return err
	}
	if o.jsonOutput {
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal JSON: %w", err)
		}
		_, _ = fmt.Fprintln(w, string(data))
	} else {
		printReconcile(w, rep, o.verbose)
	}
	if o.stderr != nil {
		warnUncounted(o.stderr, rep)
		if rep.ListingRecordUnread != "" {
			_, _ = fmt.Fprintf(o.stderr, "warning: the listing record can't be read, so no listing bounds a move made by S3 Replication on this "+
				"run, and a run with --apply is refused: %s\n", rep.ListingRecordUnread)
		}
	}
	var failed error // the listing record's, which exits 1 too
	if unrecorded {
		failed = err
	}
	if rep.Unreconciled > 0 {
		var buckets []string
		for _, b := range missingBuckets(rep) {
			buckets = append(buckets, strconv.Quote(b))
		}
		return errors.Join(failed, fmt.Errorf("%d entries in buckets S3 says don't exist (%s) were left open, unreconciled; once you've confirmed a bucket is gone, run again with --bucket-gone BUCKET",
			rep.Unreconciled, strings.Join(buckets, ", ")))
	}
	return failed
}

// setOf is ss as a set.
func setOf(ss []string) map[string]bool {
	out := make(map[string]bool, len(ss))
	for _, s := range ss {
		out[s] = true
	}
	return out
}

// listReconcileLocationCounting lists every object under prefix's uploads
// roots (manifest.UploadsPrefixes) in bucket, paginated, and sums each upload's
// data objects by storage class. Every object under uploads/<id>/ is data
// except CargoShip's control objects there (isUploadControlObject): a
// chunked upload's shard-N/ chunks, a direct upload's files/ (v0.44.0 on,
// #1020), and a direct upload's files from v0.31.0 to v0.43.x, which sat at
// uploads/<id>/<path>. Under a prefix path.Join changes, it counts too the
// files a direct upload before #2052 stored under the prefix cleaned, and
// the copies of them a resume kept there (addCleanedFiles, #2149), and says
// on warn, when it isn't nil, of each upload it can't count whole, which it
// leaves unmeasured, with no data counted.
//
// #2694: a key under an upload's root that is under the root of an upload
// nested in it that located holds is that upload's, not the outer one's, as
// the record of a deletion takes it (#2687): it is counted in the listing of
// the nested upload's location, and left out of this one. located holds an
// upload whose open entry records its location only once this run has
// listed that location (runBudgetReconcile). The outer
// upload's entry counted the nested upload's chunks, and a reconcile opened
// an entry of the outer upload for the nested one's manifest, while the
// nested upload's entry counted them too. Each such object is kept in the
// outer upload's Nested, where the listing finds the outer upload stored,
// so a cut by them names them. An entry that records no location
// (one before v0.52.0) is no help: its upload's objects are still the outer
// upload's. They are returned, by the outer upload, apart from uploads:
// the caller gives them to the uploads it lists (attachNested), and keeps
// those of an outer upload it found nothing else of (#2718 review, round
// 2).
//
// The #2718 review, round 3: an upload whose root holds an object of an
// upload nested in it that unlisted holds, one whose open entry records a
// location S3 denied this run the listing of (runBudgetReconcile), is left
// unmeasured, with no data counted (cost.ListedUpload.Unmeasured), so the
// run neither raises its entries nor cuts them. Its listing can't tell
// that upload's objects from its own, and counted in its, they raised its
// entry on every run S3 denied that listing, and the next run that listed
// it cut it again, booked deleted with its early deletion each time. Round
// 4: so is one whose root holds an object of an upload nested deeper than
// one the run listed, C inside B inside A. The object went to B, the
// deepest upload located, and cut A's entry on a run that left B
// unmeasured, since B's root holds C's object, and so counted C's in no
// entry it measured; the cut's reason named B.
//
// #2753: the nested upload's objects are its own, as they are once its
// location is listed, so they are counted in no upload's, and an upload is
// left unmeasured only where its root holds data of its own too. One whose
// root held only theirs was left unmeasured all the same, which holds it
// there (cost.ListedUpload.Held): it was named as stored there, where its
// entries elsewhere might have moved, counted among the uploads listed, and
// recorded there in the listing record, which bounds a later move. Their
// objects are kept apart in Nested, as a located upload's are.
//
// #2110, item 4: not under a prefix that cleans to the bucket root, as x/..
// and . do, which manifest.CleanedPrefix names no root for. A direct upload
// before #2052 there stored its files at the bucket root's uploads/<id>/,
// the keys a bucket-root upload's have, and nothing tells the two apart, so
// no reader takes them for its own (#2095). Reconcile keeps to that rule:
// it finds the upload's manifest alone, and leaves its entry as booked
// (cost.ReconcileManifestOnly), which counts the files as the upload booked
// them, and the reason says where they are. A run that lists the bucket
// root finds them there, with no final manifest, and its reason names the
// upload's manifest at the prefix, not an upload still running, or
// interrupted (#2442 review).
//
// It returns too, by upload, what it counted of each under the prefix
// cleaned (addCleanedFiles), which leaveCleanedCounted takes out of a
// listing of that prefix (#2110, item 2). beside, when the run lists the
// prefix cleaned too, holds the uploads with an entry open there, whose
// entry there counts what of the upload's root there beside its files/
// addCleanedFiles doesn't, if that listing measures the upload (#2696,
// holdOwed); it is nil when the run doesn't list it. keys, when the run
// lists a prefix that path.Join changes to this one, notes the keys of what
// it counts of each upload with an entry open at both (listedKeys); it is
// nil when the run doesn't. sums, when the run lists both a prefix path.Join
// changes and the prefix it cleans to, sums each upload root under the
// prefix cleaned as the listing finds it (rootSums, #2793): the roots under
// this prefix's uploads/ when path.Join leaves it as it is, and the roots
// addCleanedFiles lists when it changes it; it is nil when the run doesn't.
// missing is S3 answering that the bucket doesn't exist; any other failure
// is an error, and so is a listing cut short (listEveryObject).
func listReconcileLocationCounting(ctx context.Context, c reconcileClient, bucket, prefix string, located map[uploadAt]bool,
	unlisted map[uploadAt]string, beside *besideCleaned, keys *listedKeys, sums *rootSums, warn io.Writer) (map[string]cost.ListedUpload,
	map[string][]cost.ListedNested, cleanedCounts, bool, error) {
	uploads, counts := map[string]cost.ListedUpload{}, cleanedCounts{}
	cleaned := manifest.CleanedPrefix(prefix)
	manifests := map[string]listedPlaintextManifest{}
	nested := map[string][]cost.ListedNested{}       // by the upload whose root they are under
	denied := map[string]string{}                    // by the upload whose root they are under: the location
	deniedNested := map[string][]cost.ListedNested{} // by the upload whose root they are under (#2753)
	for li, lp := range manifest.UploadsPrefixes(prefix) {
		missing, err := listEveryObject(ctx, c, bucket, lp, func(o s3types.Object) {
			if li == 0 && cleaned == "" {
				sums.addUnder(lp, o) // #2793: every object in a root, as addCleanedFiles lists it
			}
			id, name, ok := manifest.UploadIDFromKey(lp, aws.ToString(o.Key))
			if !ok {
				return
			}
			// Round 4: a denied location below id's is looked for before the
			// deepest located upload, so an upload nested in one the run
			// listed leaves id unmeasured too. #2753: the object is that
			// upload's, as it is once its location is listed, so it is
			// counted in no upload's here.
			if in, ok := unlistedWithin(aws.ToString(o.Key), lp, id, unlisted); ok {
				if denied[id] == "" {
					denied[id] = unlisted[in]
				}
				deniedNested[id] = append(deniedNested[id], cost.ListedNested{Upload: in.id, Location: unlisted[in],
					Class: listedClassOf(o), Bytes: aws.ToInt64(o.Size), Object: objectIdentityOf(o)})
				return
			}
			if in, ok := nestedElsewhere(aws.ToString(o.Key), lp, id, located); ok {
				nested[id] = append(nested[id], cost.ListedNested{Upload: in.id, Location: cost.UploadLocation(bucket, in.prefix),
					Class: listedClassOf(o), Bytes: aws.ToInt64(o.Size), Object: objectIdentityOf(o)})
				return
			}
			u := uploads[id]
			switch {
			case isFinalManifestName(name):
				u.Manifest = true
				if r, ok := plaintextManifestRank(li, name); ok && cleaned != "" {
					if m, seen := manifests[id]; !seen || r < m.rank {
						manifests[id] = listedPlaintextManifest{key: aws.ToString(o.Key), rank: r}
					}
				}
			case isUploadControlObject(name):
				u.Other++
			default:
				class := addListedData(&u, o)
				if li == 0 {
					keys.note(id, name, aws.ToString(o.Key))
				}
				// #1473: a balance's chunk is counted in its cohort.
				_, m, balance := parseBalanceChunkName(name)
				if balance {
					u.Rebalance = append(u.Rebalance, cost.ListedChunk{ID: int64(m), Class: class, Bytes: aws.ToInt64(o.Size)})
				} else if in, ok := withinUpload(aws.ToString(o.Key), lp, id); ok { // #2729
					u.Within = append(u.Within, cost.ListedNested{Upload: in.id, Location: cost.UploadLocation(bucket, in.prefix),
						Class: class, Bytes: aws.ToInt64(o.Size), Object: objectIdentityOf(o)})
				}
			}
			noteListed(&u, o)
			uploads[id] = u
		})
		if missing || err != nil {
			return nil, nil, nil, missing, err
		}
	}
	// #2106 review, Low: a chunked upload, whose root holds a chunk, stores
	// no file under the cleaned prefix, and its manifest can run to tens of
	// MB. addCleanedFiles reads it only when its root there holds objects,
	// or can't be listed. #2656: it skipped any upload whose root holds an
	// object named as a chunk is, so one stored there by anyone who may
	// PutObject under the prefix had --apply book a direct upload's files
	// under the prefix cleaned deleted, while they stay billed.
	if len(manifests) > 0 { // under a prefix path.Join changes only
		if missing, err := addCleanedFiles(ctx, c, bucket, prefix, cleaned, uploads, manifests, beside, counts, sums, warn); missing || err != nil {
			return nil, nil, nil, missing, err
		}
	}
	for id, loc := range denied { // the #2718 review, round 3
		u, ok := uploads[id]
		if !ok || len(u.Data) == 0 {
			// #2753: nothing of id's own data is here, so it isn't left
			// unmeasured, which holds it here (cost.ListedUpload.Held):
			// the denied upload's objects are kept apart, as its.
			nested[id] = append(nested[id], deniedNested[id]...)
			continue
		}
		u.Data, u.Rebalance, u.Small, u.Nested, u.Within = nil, nil, nil, nil, nil // #2275: Small counts Data's classes
		u.Unmeasured = fmt.Sprintf("S3 denied listing %q, where an upload stored inside its root is recorded, so which of the "+
			"objects under its root are its own can't be told: reconcile counts none of its data on this run, and neither raises "+
			"nor cuts its entries", loc)
		uploads[id] = u
		delete(nested, id)
		delete(counts, id) // round 4: they measured nothing either (dropUnmeasuredCounts)
	}
	return uploads, nested, counts, false, nil
}

// dropUnmeasuredCounts takes out of counts, what a listing counted of each
// upload under the prefix cleaned (addCleanedFiles), the counts of each
// upload of uploads left unmeasured: by a hold (holdCleanedRoots,
// holdRootedRoots), or a nested location S3 denied
// (listReconcileLocationCounting). The #2718 review, round 4: they stayed,
// and leaveCleanedCounted took them out of the listing of the prefix
// cleaned, as counted twice by an entry that "stood for" them only beside
// the nothing an unmeasured listing holds, so the entry there was closed by
// files no entry left open counted, which errs low. Kept in that listing,
// they are counted there, which errs high.
func dropUnmeasuredCounts(uploads map[string]cost.ListedUpload, counts cleanedCounts) {
	for id, u := range uploads {
		if u.Unmeasured != "" {
			delete(counts, id)
		}
	}
}

// unlistedWithin reports whether key, listed under lp as an object of
// upload id there, is under the root of an upload nested in id's root that
// unlisted holds: one whose open entry records a location S3 denied the run
// the listing of (the #2718 review, round 3). It returns that upload, whose
// location unlisted holds.
func unlistedWithin(key, lp, id string, unlisted map[uploadAt]string) (uploadAt, bool) {
	if len(unlisted) == 0 {
		return uploadAt{}, false
	}
	at := uploadAt{prefix: manifest.NormalizePrefix(strings.TrimSuffix(lp, "uploads/")), id: id}
	uploads := uploadsOfKey(key)
	outer := slices.Index(uploads, at)
	if outer < 0 {
		return uploadAt{}, false
	}
	for _, u := range uploads[outer+1:] {
		if _, ok := unlisted[u]; ok {
			return u, true
		}
	}
	return uploadAt{}, false
}

// attachNested gives each upload of uploads the objects of uploads nested
// in its root that the listing found (nested, by the outer upload, #2694
// review), and returns those of an outer upload uploads doesn't hold,
// which the listing found nothing else of (cost.ReconcileListing.Nested).
// The #2718 review, round 2: they were dropped, so an upload whose own
// objects were all deleted was closed as gone, all it counted booked
// deleted, the nested upload's stored objects and their early deletion
// with it. It runs once every object of the location is counted
// (holdCleanedRoots, holdRootedRoots), so an upload they add is given its.
func attachNested(uploads map[string]cost.ListedUpload, nested map[string][]cost.ListedNested) map[string][]cost.ListedNested {
	var rest map[string][]cost.ListedNested
	for id, ns := range nested {
		if u, ok := uploads[id]; ok {
			u.Nested = ns
			uploads[id] = u
			continue
		}
		if rest == nil {
			rest = map[string][]cost.ListedNested{}
		}
		rest[id] = ns
	}
	return rest
}

// withinUpload reports whether key, listed under lp as a data object of
// upload id there that no upload nested in id's root claims (unlistedWithin,
// nestedElsewhere), is an object of an upload stored inside id's root all
// the same: counted in id's, as a build before v0.55.0 counted every such
// object, and kept in its Within, so that a run with --apply records that
// its entry counted it (cost.ListingMeasure, #2729). It returns that upload,
// the one nested deepest. Only an object an upload stores is one
// (uploadShaped): a direct upload's file under a directory of its source
// named uploads/ is under such a root too (uploadsOfKey), and kept in no
// record. One left out is only measured by no record: a cut by it, once an
// entry of that upload claims it, is booked as deleted, which errs high.
func withinUpload(key, lp, id string) (uploadAt, bool) {
	at := uploadAt{prefix: manifest.NormalizePrefix(strings.TrimSuffix(lp, "uploads/")), id: id}
	cs := candidatesOfKey(key)
	outer := slices.IndexFunc(cs, func(c keyCandidate) bool { return c.upload == at })
	if outer < 0 || outer == len(cs)-1 || !uploadShaped(cs[len(cs)-1].name) {
		return uploadAt{}, false
	}
	return cs[len(cs)-1].upload, true
}

// uploadShaped reports whether name, an object's under an upload's root, is
// one an upload stores there: a chunked upload's shard-N/ chunk, a direct
// upload's files/ file (v0.44.0 on), or a manifest, final or partial, or a
// compaction's backup of one.
func uploadShaped(name string) bool {
	return strings.HasPrefix(name, "shard-") || strings.HasPrefix(name, "files/") || isFinalManifestName(name) ||
		isUploadControlObject(name)
}

// objectIdentityOf is o as listed (cost.ObjectIdentity, #2729).
func objectIdentityOf(o s3types.Object) string {
	return cost.ObjectIdentity(aws.ToString(o.Key), aws.ToString(o.ETag), aws.ToInt64(o.Size), aws.ToTime(o.LastModified))
}

// nestedElsewhere reports whether key, listed under lp as an object of
// upload id there, is the object of an upload nested in id's root that
// located holds: one whose open entry records a location the run has listed
// (locatedWithin, #2694). It returns that upload, at its location.
func nestedElsewhere(key, lp, id string, located map[uploadAt]bool) (uploadAt, bool) {
	if len(located) == 0 {
		return uploadAt{}, false
	}
	at := uploadAt{prefix: manifest.NormalizePrefix(strings.TrimSuffix(lp, "uploads/")), id: id}
	uploads := uploadsOfKey(key)
	outer := slices.Index(uploads, at)
	if outer < 0 {
		return uploadAt{}, false
	}
	return locatedWithin(uploads, outer, located)
}

// cleanedCounts is, by upload, what the listing of a prefix path.Join
// changes counted of each under the prefix cleaned (addCleanedFiles): its
// data by class, and their small objects (Small, #2275).
type cleanedCounts map[string]cost.ListedUpload

// leaveCleanedCounted takes out of the listing of each location that is
// another listed location's prefix as path.Join cleaned it, s3://b/x/y for
// s3://b/x//y, what the listing of that other location counted there of an
// upload whose final manifest is stored under it (counts, by listing, as
// listings are), so it is counted once (#2110, item 2). The files a direct
// upload before #2052 to x//y stored under x/y were found by the listing of
// x/y too, when the run lists it, as data of an upload with no final manifest
// there, and reported untracked (no_final_manifest), "an upload still
// running, or interrupted", while the upload's entry counts them, and the
// report and --json's untracked counted them twice. --adopt adopts no data
// without a final manifest, so it didn't adopt them there. But an entry
// recorded before v0.52.0 records no location (#1867), and a run that listed
// x/y alone placed it there, where they are; a run with both listed then
// adopted them again under x//y, where the final manifest is, and the ledger
// counted them twice too (the #2442 review, round 2). Left out of x/y's
// listing, they are adopted there no more, and an entry not yet placed is
// placed at x//y, the one listing that holds the upload. The rest of the
// upload there, which nothing counted, is left, with the dates of all of
// it, which bound its own; the upload, when nothing is left, but its
// manifests, partial manifests and backups. Small, the rest's small
// objects by class, is what was listed less what was counted, class by
// class (withoutCountedSmall), so it still counts exactly what Data does.
// A listing there with a final manifest of the upload, or that counts less
// of a class than was counted, as one does when objects changed between
// the two listings, is left as it is.
//
// #2793: so is one that didn't find in the upload's root there the objects
// the other listing found, at the same sizes and in the same classes, as
// sums prove (rootSums, by listing, as listings are). The two listings
// aren't atomic, and the run lists x/y first: what was counted was taken
// out of x/y's listing by class totals alone, so a file stored, resized or
// moved to another class between them was taken out too, and the
// upload's other objects there covered the difference. Its entry at x/y
// was then cut below what is stored there, which errs low. Left whole, the
// files are counted at both, which errs high, as before #2110. Where an
// entry of the upload is open at x/y, the upload is held in x//y's listing
// too, for the run (the #2858 review, holdUnproven): x//y's listing counted
// the files with nothing saying they are kept at x/y (FilesAt), so --apply
// grew, and --adopt opened, an entry at x//y for them, and the next run cut
// x/y's entry for it, which moved them there, and restarted an IA class's
// minimum. Held, nothing of the upload is adopted, grown or cut at x//y on
// that run, and a run that finds the root unchanged decides where the files
// are counted, as any run does. Where none is open at x/y, it is held in
// x/y's listing instead (round 2), and x//y's counts the files: whole, x/y's
// reported them as data no open entry stands for, which those at x//y do.
// warn, when it isn't nil, says which upload was held, and why.
//
// An entry already placed at x/y, by a run that listed it alone, is the one
// exception (#2457): with them left out there, it found none of its upload
// where it is recorded, and the report called it a replica stored under
// x//y, "not under x/y", though its files are there. So where the upload
// has an open entry recorded at x/y (open, by location, what the open
// entries recorded there count), the files are left counted at x/y, where
// that entry is, and are taken out of x//y's listing instead, which then
// holds the upload's manifest and whatever else it counted there. Either
// way they are counted once.
//
// #2480: so they are too while the upload's open entries at x//y don't
// stand for them (standsFor): those of its own data there, which a run
// with --adopt opened once its files were left at x/y. While only an
// absent entry at x//y kept them at x/y, the next run counted them at
// x//y, closed the entry at x/y as gone, "none of its upload's objects is
// stored under x/y", and opened, or grew, one at x//y for them, which
// restarts an IA class's minimum. Where the entries at x//y stand for them
// too, as a run before v0.54.0 with --adopt opened them, the two counted
// them twice: they are counted at x//y, and x/y's listing says so
// (CountedAt, Counted), so its entry is closed, or cut to what else is
// stored there, as counted twice, not as gone or deleted.
//
// #2539: but an entry at x//y opened for V's own data there, copies of the
// files say, holds as much as the files once that data is deleted, and it
// was then taken to stand for them: the entry at x/y was closed as counted
// twice, and the deletion was booked nowhere, nor its early deletion. So
// once a run keeps the files at x/y, x//y's listing says where
// (ListedUpload.FilesAt), which the listing record keeps; filesAt is where
// the record says the run that made the latest listing of a location
// counted an upload's files (cost.ReconcileStart.FilesAt), nil for none.
// While an entry of the upload is open at x/y, a later run keeps them
// there without asking whether the entries at x//y stand for them, so the
// deletion of that data is booked, there. A run that can't decide, as when
// the upload's manifest at x//y can't be read, keeps the decision while
// such an entry is open, and moves no data (carryFilesAt, #2558 review).
// open holds every location the run was to list, one S3 denied it too.
func leaveCleanedCounted(listings []cost.ReconcileListing, counts []cleanedCounts, sums []*rootSums, open openSizes,
	filesAt func(location, upload string) string, warn io.Writer) {
	at := make(map[string]int, len(listings))
	for i, l := range listings {
		at[l.Location] = i
	}
	for i, l := range listings {
		if l.BucketMissing {
			continue // its listing isn't recorded (cost's listingsOf): the record stands
		}
		bucket, prefix, _ := cost.ParseLocation(l.Location) // each is one ParseLocation made
		cleaned := manifest.CleanedPrefix(prefix)
		if cleaned == "" {
			continue
		}
		there := cost.UploadLocation(bucket, cleaned)
		if j, ok := at[there]; ok && !listings[j].BucketMissing {
			for _, id := range slices.Sorted(maps.Keys(counts[i])) { // in order, for the warnings
				proven := sumsOf(sums, i).proves(sumsOf(sums, j), manifest.UploadKey(cleaned, id, ""))
				leaveCounted(l, listings[j], id, counts[i][id], proven, open, filesAt, warn)
			}
		}
		// #2558 review, M1: the record's decision holds while an entry of
		// the upload is open where it kept the files, on a run that
		// couldn't make it too, which moves no data (carryFilesAt).
		for id, u := range l.Uploads {
			if u.FilesAt == "" && carryFilesAt(l.Location, there, id, open, filesAt) {
				u.FilesAt = there
				l.Uploads[id] = u
			}
		}
	}
}

// leaveCounted is leaveCleanedCounted for upload id, counted of it at
// there's location, the prefix l's location cleans to: the files are kept
// there, with l's listing saying so (FilesAt); counted twice; or counted at
// l, taken out of there's listing. It leaves both listings as they are
// where there's can't count the upload (it holds a final manifest of it,
// can't count its data, or holds a balance's chunks of it), where either
// holds less than was counted, or where proven is false: the two listings
// aren't proven to have found the same objects in the upload's root there
// (#2793). Then it holds the upload in l where an entry of it is open
// there, and else in there (holdUnproven), which warn, when it isn't nil,
// says.
func leaveCounted(l, there cost.ReconcileListing, id string, counted cost.ListedUpload, proven bool, open openSizes,
	filesAt func(location, upload string) string, warn io.Writer) {
	u, ok := there.Uploads[id]
	if !ok || u.Manifest || u.Unmeasured != "" || len(u.Rebalance) > 0 {
		return
	}
	_, placed := open[there.Location][id]
	if !proven {
		// The #2858 review, round 2: where no entry of it is open there, it
		// is held there instead, and l counts the files.
		held, at := there, l.Location
		if placed {
			held, at = l, there.Location
		}
		holdUnproven(held, there.Location, l.Location, at, id, warn)
		return
	}
	rest, ok := withoutCounted(u.Data, counted.Data)
	kept := filesAt != nil && filesAt(l.Location, id) == there.Location // #2539
	switch {
	case !ok:
	case placed && (kept || !standsFor(open[l.Location][id], l.Uploads[id].Data, counted.Data)): // #2457, #2480
		own := l.Uploads[id]
		if left, ok := withoutCounted(own.Data, counted.Data); ok {
			// #2729: no measure of its entries is recorded from data cut so.
			own.Data, own.Small, own.Within = left, withoutCountedSmall(own.Small, counted.Small, left), nil
			own.FilesAt = there.Location
			l.Uploads[id] = own
		}
	case placed: // #2480: counted twice
		u.Data, u.Small, u.Within = rest, withoutCountedSmall(u.Small, counted.Small, rest), nil
		u.CountedAt, u.Counted = l.Location, counted.Data
		there.Uploads[id] = u
	case len(rest) == 0 && u.Other == 0:
		delete(there.Uploads, id)
	default:
		u.Data, u.Small, u.Within = rest, withoutCountedSmall(u.Small, counted.Small, rest), nil
		there.Uploads[id] = u
	}
}

// holdUnproven holds upload id in held, for the run (the #2858 review): its
// root at there, the location of the prefix cleaned, changed between the
// run's listings of there and of from, a prefix path.Join cleans to it
// (#2793), so which of its files there the upload's entries at either
// stand for can't be told. held is one of the two listings, and at the
// other, which counts the files: from's where an entry of the upload is
// open at there, so that none is adopted or grown at from for them, which
// the next run would move there, restarting an IA class's minimum; else
// there's, so that none is adopted there for them while from's entries
// count them (round 2). It counts none of the upload's data in held, so
// none is adopted, grown or cut there, and its entries there are left as
// they are (ReconcileManifestOnly). warn, when it isn't nil, says so.
func holdUnproven(held cost.ReconcileListing, there, from, at, id string, warn io.Writer) {
	bucket, cleaned, _ := cost.ParseLocation(there)
	root := "s3://" + bucket + "/" + manifest.UploadKey(cleaned, id, "")
	u := held.Uploads[id]
	u.Data, u.Rebalance, u.Small, u.Within = nil, nil, nil, nil
	u.Unmeasured = fmt.Sprintf("its root under the prefix cleaned, %q, changed between the run's listings of %q and of %q (an object "+
		"stored, resized or moved to another class), so which of its files there its entries stand for can't be told: reconcile "+
		"counts none of its data here on this run, and counts the files at %q", root, there, from, at)
	held.Uploads[id] = u
	if warn != nil {
		_, _ = fmt.Fprintf(warn, "warning: upload %q's root under the prefix cleaned, %q, changed between this run's listings of %q and "+
			"of %q, so reconcile counts none of its data at %q on this run, adopts none there, and leaves any entry of it there "+
			"unmeasured (manifest_only); its files are counted at %q, and a run that finds the root unchanged counts them once\n",
			id, root, there, from, held.Location, at)
	}
}

// sumsOf is sums[i], nil when sums has none.
func sumsOf(sums []*rootSums, i int) *rootSums {
	if i < len(sums) {
		return sums[i]
	}
	return nil
}

// carryFilesAt reports whether upload id's listing at location keeps the
// listing record's decision that its files under there, the prefix
// location cleans to, are counted there (#2558 review, M1): the record
// says the run that made location's latest listing counted them there
// (filesAt), and an entry of id is open there (open, which holds every
// location the run was to list, listed or not). Each run's listing record
// holds its own listing's FilesAt (cost's mergeListings), so a run that
// couldn't decide, with id's manifest at location unreadable, or there's
// listing denied or unable to count id, erased the decision without
// deciding against it, and the next run took id's entries at location to
// stand for the files again, which booked a deletion of id's own data
// there nowhere, as before #2539. A run that decides keeps them there
// while such an entry is open (leaveCounted), and one that doesn't keeps
// the decision and moves no data: where location's listing left id
// unmeasured, the planner skips its entries there as before
// (ReconcileManifestOnly), and where it counts the files there, FilesAt
// changes nothing this run. With no entry of id open there, the decision
// lapses.
func carryFilesAt(location, there, id string, open openSizes, filesAt func(location, upload string) string) bool {
	if filesAt == nil || filesAt(location, id) != there {
		return false
	}
	_, placed := open[there][id]
	return placed
}

// openSizes is, by location listed, what the open entries recorded there
// count, by upload, by class (cost.Manager.ReconcileOpenSizes).
type openSizes map[string]map[string]map[string]cost.ListedClass

// standsFor reports whether entries, what an upload's open entries at a
// location count there by class, stand for counted, what that location's
// listing counted of the upload's files under the prefix cleaned, by class
// (#2480): they count at least what the listing holds of the upload there,
// listed, those files with it. Entries opened for the upload's own data
// there alone count less, so the files aren't theirs.
//
// #2496 review: it is asked of what they count in all classes, in bytes
// and in objects. Asked class by class, entries that counted the files in
// the class they were in didn't stand for them once a lifecycle rule moved
// them, so both locations counted them, on every run. Asked of bytes alone,
// no entries at all stood for empty files, so the entry at the prefix
// cleaned was closed, and nothing counted them. No entries stand for
// nothing.
func standsFor(entries, listed, counted map[string]cost.ListedClass) bool {
	if len(entries) == 0 || len(counted) == 0 {
		return false
	}
	var e, l cost.ListedClass
	for _, c := range entries {
		e.Bytes, e.Objects = e.Bytes+c.Bytes, e.Objects+c.Objects
	}
	for _, c := range listed {
		l.Bytes, l.Objects = l.Bytes+c.Bytes, l.Objects+c.Objects
	}
	return e.Bytes >= l.Bytes && e.Objects >= l.Objects
}

// withoutCountedSmall is small, an upload's listed small objects by class
// (#2275), less counted, what was counted of them elsewhere, for rest, what
// is left of its data (withoutCounted): a class rest has none of is left
// out, and a class counted in part has what was counted taken off. A class
// whose rest it can't then count exactly, as Data does, which listings
// that changed between them can make it, is left out too, and a class with
// no Small is priced on its average object size. A Small kept that counted
// wrong would be priced so too, not wrong: an entry reconcile opens takes a
// class's Small only when it counts the class's data exactly (cost's
// listedSmall). So while only Data had what was counted taken off, as
// #2442 first did, the stale Small, still counting it, wasn't taken, and the
// rest of a class counted in part was priced on its average size, which errs
// low on mixed sizes in the IA classes and high on INTELLIGENT_TIERING's fee
// (the #2442 review, round 3); taking it off Small too prices that rest on
// its own objects. A class nothing counted keeps its Small, and nil is none
// left.
func withoutCountedSmall(small, counted map[string]cost.ListedSmall, rest map[string]cost.ListedClass) map[string]cost.ListedSmall {
	if len(rest) == 0 {
		return nil
	}
	out := maps.Clone(small)
	for class, c := range counted {
		s, listed := out[class]
		d, left := rest[class]
		if !listed {
			continue
		}
		s.Objects, s.Bytes = s.Objects-c.Objects, s.Bytes-c.Bytes
		s.Small.Objects, s.Small.Bytes = s.Small.Objects-c.Small.Objects, s.Small.Bytes-c.Small.Bytes
		if !left || s.Objects != d.Objects || s.Bytes != d.Bytes || s.Small.Validate(d.Objects, d.Bytes) != nil {
			delete(out, class)
			continue
		}
		out[class] = s
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// withoutCounted is data, an upload's listed data by class, less counted,
// what was counted of it elsewhere, with each class it counts none of left
// out, or nil when none is left. ok is false when counted is more of a class
// than data is.
func withoutCounted(data, counted map[string]cost.ListedClass) (rest map[string]cost.ListedClass, ok bool) {
	rest = maps.Clone(data)
	for class, c := range counted {
		d, listed := rest[class]
		switch {
		case !listed || d.Objects < c.Objects || d.Bytes < c.Bytes:
			return nil, false
		case d.Objects == c.Objects && d.Bytes != c.Bytes:
			return nil, false
		case d.Objects == c.Objects:
			delete(rest, class)
		default:
			d.Objects, d.Bytes = d.Objects-c.Objects, d.Bytes-c.Bytes
			rest[class] = d
		}
	}
	if len(rest) == 0 {
		return nil, true
	}
	return rest, true
}

// addListedData counts o, one of u's data objects, in the class S3 lists it
// in, and returns the class. #2275: in its Small too, by the size S3 lists
// it at, so an entry reconcile opens of the class bills each object at the
// class's minimum.
func addListedData(u *cost.ListedUpload, o s3types.Object) string {
	class := listedClassOf(o)
	if u.Data == nil {
		u.Data = map[string]cost.ListedClass{}
	}
	if u.Small == nil {
		u.Small = map[string]cost.ListedSmall{}
	}
	s := u.Small[class]
	s.Add(aws.ToInt64(o.Size))
	u.Small[class] = s
	d := u.Data[class]
	d.Bytes += aws.ToInt64(o.Size)
	d.Objects++
	// A move's copy in each class began at its data's earliest LastModified
	// there, and ended at its latest (#1979 review, rounds 2 and 3).
	t := aws.ToTime(o.LastModified).UTC()
	if !t.IsZero() && (d.Oldest.IsZero() || t.Before(d.Oldest)) {
		d.Oldest = t
	}
	if t.After(d.Newest) {
		d.Newest = t
	}
	u.Data[class] = d
	return class
}

// noteListed dates u by o, one of its objects: its Newest is the latest
// LastModified of them.
func noteListed(u *cost.ListedUpload, o s3types.Object) {
	if t := aws.ToTime(o.LastModified).UTC(); t.After(u.Newest) {
		u.Newest = t
	}
}

// listedPlaintextManifest is the plaintext final manifest of an upload that
// a listing found, and its rank, where it is in the order the readers look
// for one (plaintextManifestRank).
type listedPlaintextManifest struct {
	key  string
	rank int
}

// plaintextManifestRank is where name, a final manifest's name in the li-th
// of a prefix's uploads roots (manifest.UploadsPrefixes), is in the order the
// readers look for a manifest: root by root, the compressed one first. ok is
// false for an encrypted manifest, which reconcile has no key to read. Only a
// chunked upload stores one: --encrypt-manifest refuses direct mode.
func plaintextManifestRank(li int, name string) (rank int, ok bool) {
	switch name {
	case manifest.ManifestFileNameGZ:
		return 2 * li, true
	case manifest.ManifestFileName:
		return 2*li + 1, true
	}
	return 0, false
}

// addCleanedFiles adds to uploads, those listed under prefix, the files a
// direct upload before #2052 stored under the prefix as path.Join cleaned
// it, cleaned: x/y/uploads/<id>/files/… for x//y, beside its manifest at
// x//y/uploads/<id>/, where a listing of prefix doesn't reach (#2095). Such
// an upload was found with its manifest alone, and its entry left unmeasured
// (manifest_only) on every run.
//
// It reads each upload's manifest of manifests, and counts an object at a
// key that manifest records for one of its files there, as #2088 reads one
// (manifest.ObjectKeys.InCleanedPrefix), in the upload's own root there. An
// object there that no entry records isn't counted.
//
// #2106 review, Medium: it counts all of an upload's files there or none.
// Reconcile books what an entry's listing lost as deleted, early deletion
// with it (resize), so a count of some of them booked the rest deleted,
// which never were. The upload is refused, said on warn and none of it
// counted (round 2, below), when the manifest records a key it can't count:
// one shaped like an upload's own object, a chunk's or a manifest's
// (OwnObjectInCleanedPrefix), which another upload may own, or one in
// neither of the upload's roots, its root under prefix (UploadsPrefixes)
// and its root under cleaned. And when that root holds a manifest
// (StoredUploads.Holding, asked once, of that root, not of one in the
// upload's own tree below it): it is another upload's, the one stored at
// cleaned, whose ID and paths a manifest under prefix can claim (#2088
// review, H1). So is one whose manifest can't be read, or records another
// upload ID. A listing that fails, other than one S3 denies, is an error.
//
// #2106 review round 2, Low 1: none counted wasn't none. An upload can have
// files under both roots, as a resume of a direct upload before #2052 stores
// them (#2103), and its files under prefix were still counted, so the resize
// booked those under cleaned deleted. An upload whose only keys there can't
// be counted wasn't said on warn: no file was found to count before the key
// was checked. Each upload refused is left with no data at all now, its
// manifest alone, so its entry is unmeasured (manifest_only), as one whose
// files are all under cleaned is, and is said on warn.
//
// Low 2: S3 denying a listing of the root under cleaned, which a policy
// whose s3:ListBucket has an s3:prefix condition does, stopped the run at
// the project's own location, where a denied read of the manifest didn't.
// The upload is refused instead.
//
// #2123: it lists that root first, and reads no manifest when it holds
// nothing, as an upload stored since #2052 has there: the listing of prefix
// has all of it, and counts it as it counts an upload under any other
// prefix, whatever its manifest is. A manifest it couldn't read left such an
// upload unmeasured, and every run read each one. S3 denying the listing
// says nothing of what is there, so the manifest is read then, as before,
// and an upload it records a file there of is refused.
//
// #2137 review, Low: it holds the root's first page alone while the manifest
// is read and checked, and counts the rest of its pages as they are listed,
// as before #2123. Held whole, the root's listing doubled what reconcile
// held of an upload with many files there. A refused upload's pages after
// the first aren't listed.
//
// #2149: it counts too the copies a resume with #2052 kept there of the
// files it stored again under prefix (cleanedCopyKeys), which the resume
// booked (#2125). The manifest records those files under prefix, so it
// recorded none there, and the upload was counted without them: the resize
// booked them deleted while they stay billed. Any direct upload's manifest
// that records a file in its files/ root under prefix records one such a
// copy may be of, so S3 denying the listing of the root refuses it, as it
// refuses one that records a file there. #2801: a root that holds an object
// named like a manifest refuses it too, whatever its manifest records there:
// it was taken for another upload's, by the name alone, and the upload,
// whose manifest records no file there, was counted without what it holds.
// #2157 review, M1: a copy nested in an upload root below the upload's own
// is counted too when its own root holds no manifest, as the resume books it,
// though #2147's delete keeps it.
//
// #2160: so is any other object the resume's sweep of the upload's files/
// root there keeps and books in such a root (keptNested). The sweep's rule
// decides what it keeps, and reconcile counts by the same rule
// (sweptKept, manifest.CleanedLeftoverOf), so the two can't drift. Any
// other object in files/ there, neither a file the manifest records nor a
// copy of one, in no upload root that holds a manifest, may be one a resume
// kept and booked: one that couldn't check its roots, or delete it
// (keptUnchecked), or a ghostship cycle, whose role deletes nothing. It may
// as well be one no resume booked: a resume sweeps only what a stopped run
// left before its cutoff, and nothing when its listing fails, and no v0.52.0
// resume may have run on the upload at all. No listing tells these apart, so
// the upload is refused, its entry left as booked, with a warning that says
// how to remove such objects. So is one whose check S3 denies reconcile.
//
// #2110, item 2: it notes in counts, by upload, what it counted of each
// there, by class, which leaveCleanedCounted takes out of a listing of the
// prefix cleaned. None of a refused upload. #2793: sums sums each root it
// lists there, every object of it, which leaveCleanedCounted takes as proof
// that that listing found the objects counted here, at the size and in the
// class counted.
func addCleanedFiles(ctx context.Context, c reconcileClient, bucket, prefix, cleaned string,
	uploads map[string]cost.ListedUpload, manifests map[string]listedPlaintextManifest, beside *besideCleaned, counts cleanedCounts,
	sums *rootSums, warn io.Writer) (missing bool, err error) {
	stored := manifest.NewStoredUploads(c, bucket)
	refuse := func(why, id string) { holdCleaned(uploads, id, cleaned, why, warn) }
	for _, id := range slices.Sorted(maps.Keys(manifests)) {
		where := "s3://" + bucket + "/" + manifests[id].key
		root := manifest.UploadKey(cleaned, id, "")
		deniedRoot := func(err error) string {
			return fmt.Sprintf("S3 denied listing the upload's root under the prefix cleaned, %q (%v; allow s3:ListBucket on "+
				"bucket %q for the prefix %q to measure it)", "s3://"+bucket+"/"+root, err, bucket, manifest.UploadsPrefix(cleaned))
		}
		pages := newObjectPages(c, bucket, root)
		first, listErr := pages.firstObjects(ctx)
		switch {
		case listErr != nil && !isAccessDenied(listErr):
			return false, listErr
		case pages.missing:
			return true, nil
		case listErr != nil:
			// #2656 (maintainer decision D1): held whatever its manifest
			// records. v0.54.0 took one that records no file there at its
			// word, but anyone who may PutObject under the prefix can store
			// one again that records none, over a direct upload's files
			// there, and --apply then booked them deleted while they stay
			// billed. No manifest shows what the listing S3 denied would.
			refuse(deniedRoot(listErr), id)
			continue
		case len(first) == 0:
			continue // nothing stored under cleaned: the listing has it all
		}
		m, err := readListedManifest(ctx, c, bucket, manifests[id].key, id)
		if err != nil {
			refuse(err.Error(), id)
			continue
		}
		// #2139 review of 374d890b, H1: one moved from a rooted prefix reads
		// its keys where they are, as the manifest package's reads mark it.
		_, _ = manifest.HeldRooted(ctx, c, bucket, prefix, m)
		files, bad := cleanedFileKeys(m, prefix, id, root)
		copies := cleanedCopyKeys(m, prefix, root) // #2149
		if bad != "" {
			refuse(fmt.Sprintf("the manifest %q records a file at %q, which %s", where, bad, whyUncountable(prefix, id, root, bad, m)), id)
			continue
		}
		// #2656: one that records no file under cleaned, where the root holds
		// objects, is judged as one that records some is: what is in its
		// files/ there, in no root that holds a manifest, is a stray
		// (sweptKept). It didn't count them: a manifest stored again that
		// names none had --apply book a direct upload's files there deleted,
		// while they stay billed.
		// The roots the upload's manifest would be in there: Holding finds a
		// root in each uploads/ segment of the key, and this one has none
		// below the root, as a file's key may (files/d/uploads/B/…).
		//
		// #2801: a root that holds an object named like a manifest holds the
		// upload, whatever its manifest records there. It took the objects
		// there for that upload's, by the name alone, and, when the manifest
		// records no file there, counted the upload without them (#2149), so
		// a planted "{}" there, over a chunked manifest at prefix (#2656),
		// had --apply book a direct upload's files there deleted while they
		// stay billed, which errs low. Held, its entry stays as it is, which
		// errs high where they are another upload's, never low.
		held, err := stored.Holding(ctx, root+manifest.ManifestFileNameGZ)
		switch {
		case isAccessDenied(err):
			refuse(deniedRoot(err), id)
			continue
		case err != nil:
			return false, fmt.Errorf("list %q, to tell whether another upload's manifest is stored there: %w", "s3://"+bucket+"/"+root, err)
		case held != "":
			refuse(fmt.Sprintf("the root %q holds an object named like a manifest, which may be another upload's, and no name "+
				"tells whether the objects there are this upload's files or that upload's", "s3://"+bucket+"/"+held), id)
			continue
		}
		u, there := uploads[id], cost.ListedUpload{}
		kept := sweptKept{stored: stored, root: manifest.CleanedFilesRoot(prefix, id), copies: copies,
			besideCounted: beside != nil && beside.open[id]}
		count := func(o s3types.Object) {
			sums.add(root, o)
			if files[aws.ToString(o.Key)] || kept.counts(ctx, o) {
				addListedData(&u, o)
				noteListed(&u, o)
				addListedData(&there, o)
			}
		}
		for _, o := range first {
			count(o)
		}
		missing, err := pages.rest(ctx, count)
		switch {
		case isAccessDenied(err):
			refuse(deniedRoot(err), id)
			continue
		case err != nil:
			return false, err
		case missing:
			return true, nil
		}
		why, err := kept.why(bucket)
		switch {
		case err != nil:
			return false, err
		case why != "":
			refuse(why, id)
			if r := kept.remedy(); r != "" && warn != nil {
				_, _ = fmt.Fprintf(warn, "  %s\n", r)
			}
			continue
		}
		if h, ok := kept.owed(bucket); ok {
			beside.owed[id] = h
		}
		uploads[id] = u
		if len(there.Data) > 0 {
			counts[id] = there
		}
	}
	return false, nil
}

// holdCleaned holds upload id of uploads, listed under a prefix path.Join
// changes to cleaned, unmeasured, for why, which a warning to warn says
// (addCleanedFiles): none of its data is counted.
func holdCleaned(uploads map[string]cost.ListedUpload, id, cleaned, why string, warn io.Writer) {
	u := uploads[id]
	u.Data, u.Rebalance, u.Small, u.Within = nil, nil, nil, nil
	u.Unmeasured = fmt.Sprintf("a direct upload before v0.52.0 may have stored files of it under %q, which reconcile can't count "+
		"(a warning says why), so it counts none of its data: a count without them would book them as deleted", cleaned)
	uploads[id] = u
	if warn != nil {
		_, _ = fmt.Fprintf(warn, "warning: %s, so reconcile counts none of upload %q's data, and leaves any entry of it unmeasured "+
			"(manifest_only): a direct upload before v0.52.0 "+
			"may have stored files of it under %q, and a count without them would book them as deleted\n", why, id, cleaned)
	}
}

// besideCleaned is, for the listing of a prefix path.Join changes, what the
// listing of the prefix cleaned, cleaned at location at, is to count of the
// uploads with an entry open both there and at the prefix path.Join changes
// (open): the objects of each one's root there beside its files/, which that
// listing counts in its entry, as one of the upload's (#2696). owed is the
// hold each upload whose root there holds such an object is owed if that
// listing doesn't count them after all (holdOwed).
type besideCleaned struct {
	at, cleaned string
	open        map[string]bool
	owed        map[string]cleanedHold
}

// besideCleanedOf is, by each of locations, which the run lists (listed),
// whose prefix path.Join changes to one the run lists too, what it leaves
// to the listing of the prefix cleaned (besideCleaned); and by each such
// prefix cleaned, the uploads whose keys its listing notes (listedKeys).
// Both are of the uploads with an entry open at the two, by openAt. The
// listing of the prefix cleaned may come first.
func besideCleanedOf(locations []string, listed map[string]bool, openAt func(location string) []string) (map[string]*besideCleaned,
	map[string]*listedKeys) {
	besides, keys := map[string]*besideCleaned{}, map[string]*listedKeys{}
	for _, loc := range locations {
		bucket, prefix, _ := cost.ParseLocation(loc)
		cp := manifest.CleanedPrefix(prefix)
		at := cost.UploadLocation(bucket, cp)
		if cp == "" || !listed[at] {
			continue
		}
		there, open := setOf(openAt(at)), map[string]bool{}
		for _, id := range openAt(loc) {
			if there[id] {
				open[id] = true
			}
		}
		besides[loc] = &besideCleaned{at: at, cleaned: cp, open: open, owed: map[string]cleanedHold{}}
		if keys[at] == nil {
			keys[at] = &listedKeys{ids: map[string]bool{}, keys: map[string]map[string]bool{}}
		}
		maps.Copy(keys[at].ids, open)
	}
	return besides, keys
}

// listedKeys is, for the listing of a prefix that another location the run
// lists cleans to, the uploads with an entry open at both (ids), and by
// upload, the key of each data object the listing counts in it, in its root
// there but not in its files/ (note): those holdOwed takes an object beside
// the upload's files/ under the prefix cleaned to be counted by. The #2764
// review, round 3, finding 1: it took one to be when what the listing
// counted held as much by class, which the upload's other data there could,
// while the listing counted that object in an upload nested in the root
// (#2694), or in none.
type listedKeys struct {
	ids  map[string]bool
	keys map[string]map[string]bool
}

// note notes key, an object a listing counts in upload id's data, at name
// in its root, when id is one of k's and name isn't in its files/. k may be
// nil, which notes nothing.
func (k *listedKeys) note(id, name, key string) {
	if k == nil || !k.ids[id] || strings.HasPrefix(name, "files/") {
		return
	}
	if k.keys[id] == nil {
		k.keys[id] = map[string]bool{}
	}
	k.keys[id][key] = true
}

// counts reports whether k noted each of keys for upload id, and there is
// one; a nil k noted none.
func (k *listedKeys) counts(id string, keys []string) bool {
	if k == nil || len(keys) == 0 {
		return false
	}
	for _, key := range keys {
		if !k.keys[id][key] {
			return false
		}
	}
	return true
}

// cleanedHold is why an upload is held (holdCleaned), and what its warning
// advises; keys are the objects of it beside its files/ the hold stands for,
// and data what they hold, by class (countsBeside).
type cleanedHold struct {
	why, remedy string
	keys        []string
	data        map[string]cost.ListedClass
}

// holdOwed holds each upload of uploads, a listing of a prefix path.Join
// changes, that b owes a hold, unless cleaned, the listing of the prefix
// cleaned, measures it. It leaves in counted what the listing here counted
// of a held upload under the prefix cleaned, which leaveCleanedCounted takes
// out of cleaned, only while entries, what the upload's open entries here
// count, stand for what the listing here measured of it (standsFor): the
// entries are left as booked, so they count it still (the #2764 review,
// round 3, finding 2). Taken out of counted, it was counted in cleaned too,
// which errs high. Entries that count less don't stand for it, and taken
// out of cleaned, it would be counted nowhere (the #2718 review, round 4,
// dropUnmeasuredCounts). The #2764 review, finding 1: the
// objects of its root there beside its files/ were left to that listing
// whenever the run was to list it, so one S3 denied (only another project's
// entries recorded there), one that held the upload for another reason, or
// one that found none of it counted them nowhere, and --apply booked them
// deleted while they stay billed. One the listing here held already keeps
// its reason. keys are what that listing noted of each upload's root there
// (listedKeys).
func holdOwed(uploads map[string]cost.ListedUpload, counted cleanedCounts, b *besideCleaned, cleaned *cost.ReconcileListing,
	keys *listedKeys, entries map[string]map[string]cost.ListedClass, warn io.Writer) {
	for _, id := range slices.Sorted(maps.Keys(b.owed)) {
		u, ok := uploads[id]
		if !ok || u.Unmeasured != "" {
			continue
		}
		h := b.owed[id]
		if countsBeside(cleaned, keys, id, counted[id].Data, h) {
			continue
		}
		holdCleaned(uploads, id, b.cleaned, h.why, warn)
		if h.remedy != "" && warn != nil {
			_, _ = fmt.Fprintf(warn, "  %s\n", h.remedy)
		}
		if !standsFor(entries[id], u.Data, counted[id].Data) {
			delete(counted, id)
		}
	}
}

// countsBeside reports whether cleaned, the listing of the prefix cleaned,
// counts h's objects, upload id's beside its files/ there, in what the run
// measures its entry there by (the #2764 review, round 2, finding 2):
// cleaned measures the upload, which it doesn't for a final manifest of it
// there, nor a balance's chunks of it there, which leaveCounted leaves as
// they are; it counted each of them in the upload, as keys noted (the #2764
// review, round 3, finding 1), so not one it counts in an upload nested in
// that root (#2694), nor one stored after it was listed; and it holds at
// least what they hold past counted, what the listing of the prefix
// path.Join changes counted of the upload there, which leaveCounted takes
// out of it. It is checked before leaveCleanedCounted, by the rule
// leaveCounted applies: a hold after it would have to give back what it
// took out.
func countsBeside(cleaned *cost.ReconcileListing, keys *listedKeys, id string, counted map[string]cost.ListedClass, h cleanedHold) bool {
	if cleaned == nil || cleaned.BucketMissing {
		return false
	}
	u, ok := cleaned.Uploads[id]
	if !ok || u.Manifest || u.Unmeasured != "" || len(u.Rebalance) > 0 || !keys.counts(id, h.keys) {
		return false
	}
	rest, ok := withoutCounted(u.Data, counted)
	if !ok {
		return false
	}
	for class, c := range h.data {
		if d := rest[class]; d.Bytes < c.Bytes || d.Objects < c.Objects {
			return false
		}
	}
	return true
}

// sweptKept counts, of the objects a listing finds in an upload's root
// under the prefix cleaned, those a resume's sweep of the upload's files/
// root there, root (manifest.CleanedFilesRoot), keeps and books, by the
// sweep's own rule, manifest.CleanedLeftoverOf (#2160): each it keeps in an
// upload root below the upload's own that holds no manifest (keptNested),
// and the copies of the upload's files it keeps (copies, cleanedCopyKeys),
// but in a root that holds a manifest, another upload's. It counts no other
// object there. A file the manifest records there is counted apart
// (addCleanedFiles), and stray is the first other object there in no root
// that holds a manifest, and strays how many there are: a resume may have
// kept and booked each, or not (addCleanedFiles), and a listing doesn't tell
// which. A stray may have an empty, "." or ".." segment, which the sweep
// passes over, and odds is how many do (the #2764 review, finding 4): no
// release stores a file at such a key, but whose it is can't be told. err is
// the first check that failed; no object is counted after it.
//
// #2696: from v0.31.0 to v0.43.x a direct upload stored its files at
// uploads/<id>/<path>, not under files/, so an object beside files/ there,
// in no upload root that holds a manifest, may be one of the upload's that
// its manifest doesn't record, as one stored again over it records none of
// them. The sweep doesn't keep it, so it isn't counted, but it holds the
// upload as a stray does: beside is the first such object, and besides how
// many objects beside files/ the manifest doesn't record there are, from
// that one on, which the listing alone counts (the #2764 review, finding 3:
// a check of each cost a LIST of each upload root it is in that no check
// had listed). Unless besideCounted: the run lists the prefix cleaned
// too, where the upload has an entry, and that listing counts the object in
// it, as one of the upload's, when it measures the upload; when it doesn't,
// the upload is held as it would be without (owed, holdOwed).
type sweptKept struct {
	stored        *manifest.StoredUploads
	root          string
	copies        map[string]bool
	besideCounted bool

	stray, beside, failed string
	strays, besides       int
	odds                  int // of strays, those with an empty, "." or ".." segment
	err                   error

	// named is the first object in an upload root other than the upload's
	// own that holds an object named like a manifest (StoredUploads.Holding),
	// namedRoot that root, and nameds how many such objects there are: each
	// holds the upload (#2806). namedInFiles is how many of them are under
	// files/. One beside files/, when besideCounted, is left to the listing
	// of the prefix cleaned as any object beside files/ is (besideFiles,
	// owed), and holds the upload unless that listing counts it in the
	// upload's entry there.
	named, namedRoot     string
	nameds, namedInFiles int

	// besideErr is the check of besideFailed's roots failing, the first
	// object beside files/ checked that wasn't found in a root that holds a
	// manifest, and oddErr that of oddFailed's, the first of an odd key under
	// files/. Neither stops the run, as no build before #2696 checked such
	// an object (the #2764 review, round 2, finding 1): each holds the
	// upload, unless besideCounted, which leaves the one beside files/ to
	// the listing of the prefix cleaned (owed).
	besideFailed, oddFailed string
	besideErr, oddErr       error
	// besideData is what is beside files/ from the first object that holds
	// the upload, beside or besideFailed, on, which the listing of the prefix
	// cleaned must count when besideCounted (countsBeside), and besideKeys
	// their keys.
	besideData cost.ListedUpload
	besideKeys []string
}

// counts reports whether o, an object listed in the upload's root under the
// prefix cleaned that its manifest doesn't record there, is one the sweep
// keeps and books, and notes o when it is a stray, or the check of its roots
// fails.
func (k *sweptKept) counts(ctx context.Context, o s3types.Object) bool {
	key := aws.ToString(o.Key)
	if k.err != nil || k.root == "" {
		// The #2764 review, round 2, finding 3: manifest.CleanedFilesRoot is
		// "" for an upload ID no root's segment can be, and every key has the
		// prefix "", so nothing is judged, as before #2696.
		return false
	}
	if !strings.HasPrefix(key, k.root) {
		if !folderMarker(strings.TrimSuffix(k.root, "files/"), o) {
			k.besideFiles(ctx, o)
		}
		return false
	}
	if folderMarker(k.root, o) {
		return false
	}
	if !manifest.IsCleanedLeftover(k.root, key) {
		// The #2764 review, finding 4: one with an empty, "." or ".."
		// segment, which the sweep passes over (manifest.LeftoverIgnored),
		// was left out without a word, as one beside files/ was (#2696). No
		// release stores a file at such a key, but whose it is can't be
		// told, so it is a stray, but in a root that holds a manifest.
		if k.oddErr != nil {
			return false // it holds the upload
		}
		held, err := k.stored.Holding(ctx, key)
		switch {
		case err != nil:
			k.oddFailed, k.oddErr = key, err
		case held != "":
			k.addNamed(key, held) // #2806
			k.namedInFiles++
		default:
			k.addStray(key)
			k.odds++
		}
		return false
	}
	_, copied := k.copies[key]
	fate, err := manifest.CleanedLeftoverOf(ctx, k.stored, k.root, key)
	switch {
	case err != nil:
		k.failed, k.err = key, err
	case fate == manifest.LeftoverNested || fate == manifest.LeftoverFree && copied:
		return true
	case fate == manifest.LeftoverFree:
		k.addStray(key)
	case fate == manifest.LeftoverHeld:
		// #2806: CleanedLeftoverOf listed the roots already, so this lists
		// none again.
		held, err := k.stored.Holding(ctx, key)
		if err != nil {
			k.failed, k.err = key, err
			break
		}
		k.addNamed(key, held)
		k.namedInFiles++
	}
	return false
}

// folderMarker reports whether o, an object listed under base, is a folder
// marker, as the S3 console's Create folder and FUSE mounts such as s3fs
// write: a zero-byte key ending in "/", whose only empty segment is that
// last one, base itself included. It holds no bytes, so counting it or
// passing over it can't err, and reconcile passes over it, as before the
// #2764 review's fourth finding: a hold for one would be a manifest_only no
// release before gave. No file has an empty name, so beside files/ it isn't
// one of the upload's either (#2696).
func folderMarker(base string, o s3types.Object) bool {
	key := aws.ToString(o.Key)
	if aws.ToInt64(o.Size) != 0 || !strings.HasSuffix(key, "/") {
		return false
	}
	return key == base || manifest.IsCleanedLeftover(base, strings.TrimSuffix(key, "/"))
}

// addNamed notes key, an object in root, an upload root other than the
// upload's own that holds an object named like a manifest (sweptKept).
func (k *sweptKept) addNamed(key, root string) {
	if k.nameds == 0 {
		k.named, k.namedRoot = key, root
	}
	k.nameds++
}

// namedHolds reports whether an object k found in an upload root other than
// the upload's own that holds an object named like a manifest holds the
// upload now: one under files/ does, and one beside it when the run doesn't
// list the prefix cleaned too; otherwise owed decides (sweptKept.named).
func (k *sweptKept) namedHolds() bool {
	return k.nameds > 0 && (!k.besideCounted || k.namedInFiles > 0)
}

// addStray notes key, a stray under files/ (sweptKept).
func (k *sweptKept) addStray(key string) {
	if k.strays == 0 {
		k.stray = key
	}
	k.strays++
}

// besideFiles notes key, an object listed in the upload's root under the
// prefix cleaned, beside its files/ root there, that its manifest doesn't
// record, when it is in no upload root that holds a manifest (#2696), or the
// check of its roots fails. Once one has been, the rest are counted with no
// check: the first holds the upload (the #2764 review, finding 3).
func (k *sweptKept) besideFiles(ctx context.Context, o s3types.Object) {
	key := aws.ToString(o.Key)
	if k.besides > 0 || k.besideErr != nil {
		k.addBeside(o)
		if k.besides > 0 {
			k.besides++
		}
		return
	}
	held, err := k.stored.Holding(ctx, key)
	switch {
	case err != nil:
		k.besideFailed, k.besideErr = key, err
		k.addBeside(o)
	case held != "":
		k.addNamed(key, held) // #2806
		if k.besideCounted {
			k.addBeside(o) // owed's, as one in no such root
		}
	default:
		k.addBeside(o)
		if k.besides == 0 {
			k.beside = key
		}
		k.besides++
	}
}

// addBeside notes o, an object beside files/ from the first that holds the
// upload on (besideData).
func (k *sweptKept) addBeside(o s3types.Object) {
	addListedData(&k.besideData, o)
	k.besideKeys = append(k.besideKeys, aws.ToString(o.Key))
}

// why says why the upload whose objects in bucket k counted can't be
// counted, when it can't: S3 denied a check of an object's roots for a
// manifest, or the root holds a stray (sweptKept), or an object beside its
// files/ (#2696). Any other failure of a check is err.
func (k *sweptKept) why(bucket string) (string, error) {
	switch {
	case isAccessDenied(k.err):
		what := "the object"
		if _, copied := k.copies[k.failed]; copied {
			what = "the copy"
		}
		return fmt.Sprintf("S3 denied a listing reconcile needs to tell whether %s %q is another upload's, in an "+
			"upload root below the upload's own under the prefix cleaned (%v)", what, "s3://"+bucket+"/"+k.failed, k.err), nil
	case k.err != nil:
		return "", fmt.Errorf("list the roots of %q, to tell whether another upload's manifest is stored there: %w",
			"s3://"+bucket+"/"+k.failed, k.err)
	case k.namedHolds():
		more := ""
		if n := k.nameds - 1; n > 0 {
			more = fmt.Sprintf(", and %d more %s in such roots", n, plural(n, "object", "objects"))
		}
		return fmt.Sprintf("the upload's root under the prefix cleaned holds %q, which the manifest doesn't record, in the upload "+
			"root %q, which holds an object named like a manifest, which may be another upload's, and no name tells whether the "+
			"objects there are this upload's files or that upload's%s", "s3://"+bucket+"/"+k.named, "s3://"+bucket+"/"+k.namedRoot,
			more), nil
	case k.besides > 0 && !k.besideCounted:
		more, what := "", "it"
		if n := k.besides - 1; n > 0 {
			more, what = fmt.Sprintf(", and %d more %s beside files/ that the manifest doesn't record", n,
				plural(n, "object", "objects")), "they"
		}
		inFiles := ""
		switch {
		case k.strays == 1:
			inFiles = ", and 1 more object under files/ that is neither a file the manifest records nor a copy of one"
		case k.strays > 1:
			inFiles = fmt.Sprintf(", and %d more objects under files/ that are neither files the manifest records nor copies "+
				"of them", k.strays)
		}
		return fmt.Sprintf("the upload's root under the prefix cleaned holds %q beside its files/ directory, which the manifest "+
			"doesn't record, in no upload root that holds a manifest%s%s: a direct upload from v0.31.0 to v0.43.x stored its "+
			"files there, not under files/, so %s may be the upload's, and reconcile can't tell what the entry counts (#2696)",
			"s3://"+bucket+"/"+k.beside, more, inFiles, what), nil
	case k.strays == 1:
		why := "a resume may have kept and booked it, so reconcile can't tell what the entry counts"
		if k.odds == 1 {
			why = oddStrays(false)
		}
		return fmt.Sprintf("the upload's root under the prefix cleaned holds %q, which is neither a file the manifest "+
			"records nor a copy of one, in no upload root that holds a manifest: %s", "s3://"+bucket+"/"+k.stray, why), nil
	case k.strays > 1:
		why := "a resume may have kept and booked them, so reconcile can't tell what the entry counts"
		if k.odds == k.strays {
			why = oddStrays(true)
		}
		return fmt.Sprintf("the upload's root under the prefix cleaned holds %q and %d more %s, which are neither files "+
			"the manifest records nor copies of them, in no upload root that holds a manifest: %s", "s3://"+bucket+"/"+k.stray,
			k.strays-1, plural(k.strays-1, "object", "objects"), why), nil
	case k.oddErr != nil:
		return checkFailed(bucket, k.oddFailed, "in the upload's files/ directory under the prefix cleaned, at a key with an "+
			"empty, \".\" or \"..\" segment", "", k.oddErr), nil
	case k.besideErr != nil && !k.besideCounted:
		return checkFailed(bucket, k.besideFailed, "beside the upload's files/ directory under the prefix cleaned, which the "+
			"manifest doesn't record", ": a direct upload from v0.31.0 to v0.43.x stored its files there, not under files/, so "+
			"it may be the upload's (#2696)", k.besideErr), nil
	}
	return "", nil
}

// remedy says, after why's warning of the strays k found, how to have the
// upload measured, or is empty when k found none, or a check failed, which
// why's warning names instead. A ghostship cycle keeps such objects, as its
// writer's role deletes nothing (Pipeline.reportUnnamed).
func (k *sweptKept) remedy() string {
	besides := k.besides
	if k.besideCounted {
		besides = 0 // their hold, if any, is owed's
	}
	switch {
	case k.err != nil:
		return ""
	case k.namedHolds():
		return "Find out whose the objects in that root are before you remove anything there: while a genuine upload's are " +
			"stored there, the entry stays as booked. If the object named like a manifest is no upload's, removing it lets " +
			"the next run measure the upload."
	case besides > 0 && k.strays > 0:
		// The #2764 review, finding 5: the advice for those beside files/
		// was given alone, and the way to remove those under it was lost.
		beside := "Find out whose the object beside files/ is before you remove it, as it may be one of the upload's files " +
			"that its manifest doesn't record."
		if besides > 1 {
			beside = "Find out whose the objects beside files/ are before you remove them, as they may be files of the upload " +
				"that its manifest doesn't record."
		}
		stray := "If the object under files/ isn't another tool's, remove it, for example with " + k.remover("its key") +
			"; a ghostship cycle keeps such an object until a role with s3:DeleteObject removes it."
		if k.strays > 1 {
			stray = "If the objects under files/ aren't another tool's, remove them, for example with " + k.remover("each key") +
				"; a ghostship cycle keeps such objects until a role with s3:DeleteObject removes them."
		}
		return beside + " " + stray + " The next run measures the upload once each is removed, or, for one beside files/, " +
			"recorded by the manifest; until then each run leaves the entry as booked."
	case besides == 1 && k.strays == 0:
		// #2696: it may be the upload's own, which its manifest doesn't
		// record, as one stored again over it records none of them.
		return "Find out whose it is before you remove it: it may be one of the upload's files that its manifest doesn't " +
			"record. Once it is removed, or the manifest records it, the next run measures the upload; until then each run " +
			"leaves the entry as booked."
	case besides > 1:
		return "Find out whose they are before you remove them: they may be files of the upload that its manifest doesn't " +
			"record. Once they are removed, or the manifest records them, the next run measures the upload; until then each " +
			"run leaves the entry as booked."
	case k.strays == 0:
		failed := k.oddErr
		if failed == nil && !k.besideCounted {
			failed = k.besideErr
		}
		if failed == nil || isAccessDenied(failed) {
			return "" // why's warning names the grant
		}
		return "Run reconcile again once S3 answers that listing: the next run checks the object again."
	case k.strays == 1:
		return "If it isn't another tool's object, remove it, for example with " + k.remover("its key") + ", and the next run " +
			"measures the upload; until then each run leaves the entry as booked. A ghostship cycle keeps such an object " +
			"until a role with s3:DeleteObject removes it."
	}
	return "If they aren't another tool's objects, remove them, for example with " + k.remover("each key") + ", and the next " +
		"run measures the upload; until then each run leaves the entry as booked. A ghostship cycle keeps such objects " +
		"until a role with s3:DeleteObject removes them."
}

// checkFailed is why an upload is held whose object key, where in its root
// under the prefix cleaned, with more of why after, couldn't be checked for
// an upload root that holds a manifest, for err (the #2764 review, round 2,
// finding 1). A denial says so as a stray's check does.
func checkFailed(bucket, key, where, more string, err error) string {
	if isAccessDenied(err) {
		return fmt.Sprintf("S3 denied a listing reconcile needs to tell whether the object %q is another upload's, in an "+
			"upload root below the upload's own under the prefix cleaned (%v)", "s3://"+bucket+"/"+key, err)
	}
	return fmt.Sprintf("checking whether the object %q, %s, is another upload's, in an upload root below the upload's own, "+
		"failed (%v), so reconcile can't tell whose it is%s", "s3://"+bucket+"/"+key, where, err, more)
}

// remover is the command remedy names to remove k's strays: aws s3api
// delete-object, which sends key exactly as given, when one has an empty,
// "." or ".." segment (the #2764 review, finding 4), since how aws s3 rm
// sends such a key hasn't been checked.
func (k *sweptKept) remover(key string) string {
	if k.odds > 0 {
		return "aws s3api delete-object, which sends " + key + " exactly as given"
	}
	return "aws s3 rm"
}

// oddStrays is why strays with an empty, "." or ".." segment (sweptKept)
// hold the upload: one, or more than one when many.
func oddStrays(many bool) string {
	if many {
		return "their keys have an empty, \".\" or \"..\" segment, as no release's key for a file does, and a resume's " +
			"sweep leaves such objects unbooked, so reconcile can't tell whose they are, nor whether the entry counts them"
	}
	return "its key has an empty, \".\" or \"..\" segment, as no release's key for a file does, and a resume's sweep " +
		"leaves such an object unbooked, so reconcile can't tell whose it is, nor whether the entry counts it"
}

// owed is the hold the objects beside files/ that k found owe the upload,
// when besideCounted, if the listing of the prefix cleaned doesn't measure
// it (holdOwed): why's warning, and remedy's, as without besideCounted. ok
// is false when k found none, or why holds the upload already.
func (k sweptKept) owed(bucket string) (h cleanedHold, ok bool) {
	if !k.besideCounted || k.besides == 0 && k.besideErr == nil && k.nameds == 0 || k.err != nil {
		return cleanedHold{}, false
	}
	k.besideCounted = false
	why, err := k.why(bucket)
	if err != nil || why == "" {
		return cleanedHold{}, false
	}
	return cleanedHold{why: why, remedy: k.remedy(), keys: k.besideKeys, data: k.besideData.Data}, true
}

// cleanedCopyKeys maps the keys in root, upload m's root under prefix as
// path.Join cleaned it, of the copies of m's files that a resume with #2052
// of a direct upload before it kept there (#2125), to whether each is nested
// in an upload root below the upload's own (uploadCleanedCopies): each a
// copy, by its path, of a file m stores under prefix as typed.
// addCleanedFiles counts them, as it counts the files m records there,
// except in a root that holds a manifest, another upload's, whose files they
// are, as the resume books them (cleanedLeftovers' sharedLeft).
func cleanedCopyKeys(m *manifest.Manifest, prefix, root string) map[string]bool {
	copies := map[string]bool{}
	for c, nested := range uploadCleanedCopies(m, prefix) {
		if strings.HasPrefix(c, root) {
			copies[c] = nested
		}
	}
	return copies
}

// cleanedFileKeys returns the keys m, upload id's manifest read from prefix,
// records for its files in root, its root under the prefix path.Join
// cleaned (manifest.ObjectKeys.InCleanedPrefix), and bad, the first key it
// records that can't be counted as its own (addCleanedFiles): one in root
// that is shaped like an upload's own object, or one in neither root nor
// the upload's roots under prefix, which the listing of prefix counts.
func cleanedFileKeys(m *manifest.Manifest, prefix, id, root string) (files map[string]bool, bad string) {
	keys := manifest.NewObjectKeys(m, prefix)
	files = map[string]bool{}
	for i := range m.Files {
		if m.Files[i].S3Key == "" {
			continue
		}
		k := keys.Key(m.Files[i].S3Key)
		switch {
		case keys.InCleanedPrefix(k) && strings.HasPrefix(k, root) && !keys.OwnObjectInCleanedPrefix(k):
			files[k] = true
		case !keys.InCleanedPrefix(k) && inUploadRoot(prefix, id, k):
		case bad == "":
			bad = k
		}
	}
	return files, bad
}

// inUploadRoot reports whether key is under one of upload id's roots under
// prefix (manifest.UploadsPrefixes), where a listing of prefix counts it.
func inUploadRoot(prefix, id, key string) bool {
	for _, lp := range manifest.UploadsPrefixes(prefix) {
		if strings.HasPrefix(key, lp+id+"/") {
			return true
		}
	}
	return false
}

// whyUncountable says why bad, a key upload id's manifest m records
// (cleanedFileKeys), isn't counted as its own: it is shaped like an upload's
// own object in root, or in neither of its roots.
func whyUncountable(prefix, id, root, bad string, m *manifest.Manifest) string {
	if keys := manifest.NewObjectKeys(m, prefix); keys.InCleanedPrefix(bad) && strings.HasPrefix(bad, root) {
		return "is shaped like an upload's own object, a chunk's or a manifest's"
	}
	return fmt.Sprintf("is in neither of the upload's roots, %q and %q", manifest.UploadKey(prefix, id, ""), root)
}

// readListedManifest reads the plaintext manifest a listing found at key in
// bucket, upload id's, as the readers read one (manifest.FromJSONAuto, at
// most manifest.MaxManifestObjectBytes), and refuses one that records another
// upload ID (#1426).
func readListedManifest(ctx context.Context, c reconcileClient, bucket, key, id string) (*manifest.Manifest, error) {
	m, err := readListedManifestAsRecorded(ctx, c, bucket, key)
	if err != nil {
		return nil, err
	}
	if m.UploadID != id {
		return nil, fmt.Errorf("the manifest %q records upload %q, not %q", "s3://"+bucket+"/"+key, m.UploadID, id)
	}
	return m, nil
}

// readListedManifestAsRecorded is readListedManifest of a manifest
// whatever upload ID it records: a copy's or a move's too, as a scuttle
// judges one (#2141 (c) review, I1 (b)).
func readListedManifestAsRecorded(ctx context.Context, c reconcileClient, bucket, key string) (*manifest.Manifest, error) {
	where := "s3://" + bucket + "/" + key
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("read the manifest %q: %w", where, err)
	}
	defer func() { _ = got.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(got.Body, manifest.MaxManifestObjectBytes+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("read the manifest %q: %w", where, err)
	case int64(len(data)) > manifest.MaxManifestObjectBytes:
		return nil, fmt.Errorf("the manifest %q can't be read: it exceeds %d bytes", where, manifest.MaxManifestObjectBytes)
	}
	m, err := manifest.FromJSONAuto(data)
	if err != nil {
		return nil, fmt.Errorf("the manifest %q can't be read: %w", where, err)
	}
	return m, nil
}

// listEveryObject calls each with every object under prefix in bucket,
// paginated. missing is S3 answering that the bucket doesn't exist; any
// other failure is an error, and so is a page that is truncated with no
// token to go on, or with a token it was already asked for (the last, or an
// earlier one), or one not marked truncated with a token to go on: the
// listing would end early, or never, and one cut short would read what it
// didn't reach as gone.
func listEveryObject(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string, each func(s3types.Object)) (missing bool, err error) {
	return newObjectPages(c, bucket, prefix).rest(ctx, each)
}

// objectPages is listEveryObject a page at a time: a reader can stop
// between pages, and go on later, holding one page at most.
type objectPages struct {
	where string
	pages *s3.ListObjectsV2Paginator
	sent  map[string]bool
	// missing is S3 answering that the bucket doesn't exist, which ends the
	// listing with no error.
	missing bool
	// err is why the listing failed: it ends there, and isn't asked again.
	err error
}

// newObjectPages is a listing of every object under prefix in bucket.
func newObjectPages(c s3.ListObjectsV2APIClient, bucket, prefix string) *objectPages {
	return &objectPages{
		where: "s3://" + bucket + "/" + prefix,
		pages: s3list.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)}),
		sent:  map[string]bool{},
	}
}

// next returns the next page's objects, and false when there is none: the
// listing has ended, the bucket is missing, or the listing failed (err), as
// listEveryObject fails. Once it has failed, it fails again, with no request.
func (p *objectPages) next(ctx context.Context) ([]s3types.Object, bool, error) {
	if p.missing || p.err != nil || !p.pages.HasMorePages() {
		return nil, false, p.err
	}
	page, err := p.pages.NextPage(ctx)
	if err != nil {
		if isNoSuchBucket(err) {
			p.missing = true
			return nil, false, nil
		}
		return p.fail(fmt.Errorf("list %q: %w", p.where, err))
	}
	if err := checkPageToken(p.where, page, p.sent); err != nil {
		return p.fail(err)
	}
	return page.Contents, true, nil
}

// checkPageToken fails page, of the listing of where, when it would end
// the listing early, or never: it is truncated with no token to go on, or
// with a token it was already asked for (in sent, the last or an earlier
// one), or it isn't marked truncated but gives a token to go on. Otherwise
// it adds a truncated page's token to sent.
func checkPageToken(where string, page *s3.ListObjectsV2Output, sent map[string]bool) error {
	next := aws.ToString(page.NextContinuationToken)
	switch truncated := aws.ToBool(page.IsTruncated); {
	case !truncated && next != "":
		return fmt.Errorf("list %q: S3 answered a page not marked truncated with a token to go on, so the listing may be cut short", where)
	case truncated && next == "":
		return fmt.Errorf("list %q: S3 answered a truncated page with no token to go on, so the listing would be cut short", where)
	case truncated && sent[next]:
		return fmt.Errorf("list %q: S3 answered a truncated page with a token it was already asked for, so the listing would never end", where)
	case truncated:
		sent[next] = true
	}
	return nil
}

// fail ends p's listing with err.
func (p *objectPages) fail(err error) ([]s3types.Object, bool, error) {
	p.err = err
	return nil, false, err
}

// firstObjects returns the objects of the first page that has any, or none
// when the listing ends with none.
func (p *objectPages) firstObjects(ctx context.Context) ([]s3types.Object, error) {
	for {
		objects, ok, err := p.next(ctx)
		if !ok || len(objects) > 0 {
			return objects, err
		}
	}
}

// rest calls each with every object of the pages not yet listed, and returns
// whether the bucket is missing.
func (p *objectPages) rest(ctx context.Context, each func(s3types.Object)) (missing bool, err error) {
	for {
		objects, ok, err := p.next(ctx)
		if !ok {
			return p.missing, err
		}
		for _, o := range objects {
			each(o)
		}
	}
}

// listedClassOf is the storage class S3 lists o in, STANDARD for one it
// lists with none.
func listedClassOf(o s3types.Object) string {
	if o.StorageClass == "" {
		return string(s3types.ObjectStorageClassStandard)
	}
	return string(o.StorageClass)
}

// isUploadControlObject reports whether name, an object's key under
// uploads/<id>/, is one of CargoShip's control objects there other than a
// final manifest: a partial manifest (manifest.partial*), or the copy a
// compaction keeps of a final manifest (*.pre-compact.bak). Each sits at
// the upload's root, so a name below it (docs/manifest.partial.json.gz) is
// a stored file's.
func isUploadControlObject(name string) bool {
	if base, bak := strings.CutSuffix(name, preCompactBackupSuffix); bak && isFinalManifestName(base) {
		return true
	}
	return strings.HasPrefix(name, "manifest.partial")
}

// isNoSuchBucket reports whether err is S3 answering that the bucket
// doesn't exist.
func isNoSuchBucket(err error) bool {
	var nsb *s3types.NoSuchBucket
	if errors.As(err, &nsb) {
		return true
	}
	var ae smithy.APIError
	return errors.As(err, &ae) && ae.ErrorCode() == "NoSuchBucket"
}

// missingBuckets is the buckets of rep's entries left open as not found,
// sorted.
func missingBuckets(rep cost.ReconcileReport) []string {
	set := map[string]bool{}
	for _, s := range rep.Skipped {
		if s.Code == cost.ReconcileBucketNotFound {
			if b, _, err := cost.ParseLocation(s.Location); err == nil {
				set[b] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// shortID is the first 12 characters of an entry's id, as the text output
// names it.
func shortID(id string) string {
	return id[:min(len(id), 12)]
}

// warnUncounted warns on w of each of rep's data no project's budget counts
// (ReconcileUntrackedData.Uncounted), whatever the report's format: a run
// can't tell whose it is, so the ledger errs low, and the budget gate
// doesn't see it, on every run while it is listed so (#1979 review, round
// 4, F4).
func warnUncounted(w io.Writer, rep cost.ReconcileReport) {
	for _, u := range rep.Untracked {
		if u.Uncounted == nil {
			continue
		}
		_, _ = fmt.Fprintf(w, "warning: %s of %s under %q (upload %q) is counted by no project's budget, about $%.2f a month (net), "+
			"and the budget gate doesn't see it: whose it is can't be told by its class; see the report\n",
			formatBytes(u.Bytes), strings.Join(quotedClasses(u.Data), ", "), u.Location, u.UploadID, u.Uncounted.NetCost)
	}
}

// quotedClasses is data's classes, quoted and sorted.
func quotedClasses(data map[string]cost.ListedClass) []string {
	var out []string
	for _, c := range slices.Sorted(maps.Keys(data)) {
		out = append(out, strconv.Quote(c))
	}
	return out
}

// printReconcile writes rep as text. The entries not re-priced are counted
// by reason, and listed one by one only when verbose: with the Price List
// down, that is every unchanged entry.
func printReconcile(w io.Writer, rep cost.ReconcileReport, verbose bool) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	dated := "every close, re-pricing and entry is dated at this snapshot"
	if slices.ContainsFunc(rep.Changes, func(c cost.ReconcileChange) bool {
		return c.Code == cost.ReconcileMovedClosed || c.Code == cost.ReconcileMovedOpened
	}) {
		dated += ", but a move's, dated when the move was made"
	}
	if slices.ContainsFunc(rep.Changes, func(c cost.ReconcileChange) bool { return c.Code == cost.ReconcileAttributed }) {
		dated += ", and an attribution's, dated when --attribute says the copy was made"
	}
	p("Reconcile of the accrual ledger at %s (UTC): %s\n", rep.At.UTC().Format(time.RFC3339), dated)
	if !rep.Apply {
		p("Dry run: nothing is written. --apply writes these changes.\n")
	}
	p("\nListed:\n")
	if len(rep.Listed) == 0 {
		p("  nothing: no open entry has a location; give --location s3://bucket/prefix\n")
	}
	for _, l := range rep.Listed {
		if l.Denied {
			p("  %q: not listed, S3 denied it (only other projects' entries are recorded there); no entry is closed as gone, or in a move, on this run\n", l.Location)
			continue
		}
		if l.BucketMissing {
			p("  %q: bucket not found\n", l.Location)
			continue
		}
		p("  %q: %d uploads\n", l.Location, l.Uploads)
	}

	verb := "Would change"
	if rep.Written {
		verb = "Changed"
	}
	if len(rep.Changes) > 0 {
		p("\n%s:\n", verb)
	}
	var tabled []cost.ReconcileChange
	for _, c := range rep.Changes {
		p("  %-13s %q (project %q, %q, entry %s): %s\n", c.Code, c.UploadID, c.Project, changeClass(c), shortID(c.EntryID), describeChange(c))
		if c.Rate != nil && c.Rate.Source != cost.RateLive && c.Rate.Source != cost.RateCustom {
			tabled = append(tabled, c)
		}
	}
	p("\nUnchanged: %d entries agree with the listing\n", rep.Unchanged)
	if len(rep.NotRepriced) > 0 {
		n := len(rep.NotRepriced)
		p("\nNot re-priced: %d %s %s (an entry is re-priced only to the AWS Price List's price or a price override's, never to the fallback table's):\n",
			n, plural(n, "entry", "entries"), plural(n, "keeps its rate", "keep their rate"))
		if verbose {
			for _, s := range rep.NotRepriced {
				p("  %-13s %q (project %q, %q, entry %s): %s\n", s.Code, s.UploadID, s.Project, s.Class, shortID(s.EntryID), s.Reason)
			}
		} else {
			for _, r := range reasonCounts(rep.NotRepriced) {
				p("  %-13s %d %s: %s\n", r.code, r.n, plural(r.n, "entry", "entries"), r.reason)
			}
			p("  --verbose lists each entry; --json gives them all\n")
		}
	}

	byBucket := map[string][]cost.ReconcileSkip{}
	var others []cost.ReconcileSkip
	for _, s := range rep.Skipped {
		if s.Code == cost.ReconcileBucketNotFound {
			b, _, _ := cost.ParseLocation(s.Location)
			byBucket[b] = append(byBucket[b], s)
			continue
		}
		others = append(others, s)
	}
	if len(byBucket) > 0 {
		p("\nBucket not found (S3 answered NoSuchBucket, which a wrong endpoint also answers, so nothing in it is closed without --bucket-gone BUCKET):\n")
		for _, b := range slices.Sorted(maps.Keys(byBucket)) {
			p("  bucket %q: %d entries left open\n", b, len(byBucket[b]))
			for _, s := range byBucket[b] {
				p("    %q (project %q, %q, entry %s)\n", s.UploadID, s.Project, s.Class, shortID(s.EntryID))
			}
		}
	}
	if len(others) > 0 {
		p("\nLeft as they are:\n")
		for _, s := range others {
			p("  %-13s %q (project %q, %q, entry %s): %s\n", s.Code, s.UploadID, s.Project, s.Class, shortID(s.EntryID), s.Reason)
		}
	}
	var tracked, uncounted []cost.ReconcileUntrackedData
	for _, u := range rep.Untracked {
		if u.Uncounted != nil {
			uncounted = append(uncounted, u)
			continue
		}
		tracked = append(tracked, u)
	}
	if len(tracked) > 0 {
		p("\nUntracked (no open entry stands for it):\n")
		for _, u := range tracked {
			p("  %-13s %q under %q: %s in %d objects: %s\n", u.Code, u.UploadID, u.Location, formatBytes(u.Bytes), u.Objects, u.Reason)
		}
	}
	if len(uncounted) > 0 {
		var month float64
		for _, u := range uncounted {
			month += u.Uncounted.NetCost
		}
		p("\nCounted by no project's budget, so the ledger errs low, and the budget gate doesn't see it: about $%.2f a month (net):\n", month)
		for _, u := range uncounted {
			rate := 0.0
			if u.Rate != nil {
				rate = u.Rate.Net
			}
			first := ""
			if !u.FirstListed.IsZero() {
				first = ", first listed so at " + u.FirstListed.UTC().Format(time.RFC3339)
			}
			p("  %q under %q: %s of %s at $%.4f a GB-month (net): about $%.2f a month%s: %s\n", u.UploadID, u.Location,
				formatBytes(u.Bytes), strings.Join(quotedClasses(u.Data), ", "), rate, u.Uncounted.NetCost, first, u.Reason)
		}
	}
	if len(rep.Unattributed) > 0 {
		p("\nUnattributed balance chunks (counted in their upload's entry of its own data):\n")
		for _, u := range rep.Unattributed {
			p("  %q under %q: %s in %d objects: %s\n", u.UploadID, u.Location, formatBytes(u.Bytes), u.Objects, u.Reason)
		}
	}
	if rep.Unlocated > 0 {
		p("\n%d open entries record no location, so they weren't checked, or re-priced; give --location s3://bucket/prefix to find them by upload ID\n", rep.Unlocated)
	}

	p("\n")
	sighted := rep.SightingsRecorded > 0 || rep.SightingsRemoved > 0
	listed := rep.ListingsRecorded > 0 // written beside the ledger (#2029)
	switch {
	case len(rep.Changes) == 0 && !sighted && rep.Apply && listed:
		p("Nothing to change in the accrual ledger, so nothing was written to it.\n")
	case len(rep.Changes) == 0 && !sighted && rep.Apply:
		p("Nothing to change, so nothing was written.\n")
	case len(rep.Changes) == 0 && !sighted && listed:
		p("Nothing to change in the accrual ledger.\n")
	case len(rep.Changes) == 0 && !sighted:
		p("Nothing to change.\n")
	case !rep.Apply:
		p("Nothing written (dry run). --apply writes %s.\n", tally(rep))
	case rep.Written:
		p("Written to the accrual ledger: %s", tally(rep))
		if rep.AdoptionsSaved > 0 {
			p(", with the adoption of %d legacy records, as every save of the ledger saves it", rep.AdoptionsSaved)
		}
		p(".\n")
	}
	switch {
	case listed && rep.Apply:
		p("Recorded the listing of %d locations beside the accrual ledger, which bounds a later move to them made by S3 Replication.\n",
			rep.ListingsRecorded)
	case listed:
		p("--apply records the listing of %d locations beside the accrual ledger, which bounds a later move to them made by S3 Replication.\n",
			rep.ListingsRecorded)
	}
	for _, c := range tabled {
		how := ""
		if c.Rate.Source != cost.RateTable {
			how = " (" + c.Rate.Source + ")"
		}
		p("⚠️  The entry opened for %q in %q is priced from CargoShip's fallback table, verified on %s%s, not the AWS Price List, which didn't answer for it.\n",
			c.UploadID, changeClass(c), c.Rate.VerifiedOn, how)
	}
}

// reasonCount is how many skips share a code and a reason.
type reasonCount struct {
	code   cost.ReconcileCode
	reason string
	n      int
}

// pricesNear reports whether prices x and y are equal within float
// rounding, a part in 10^9, as reconcile compares a re-pricing's rates, so
// a re-pricing names only the prices that changed.
func pricesNear(x, y float64) bool {
	return math.Abs(x-y) <= 1e-9*math.Max(math.Abs(x), math.Abs(y))
}

// reasonCounts is skips counted by code and reason, the most first, then
// by code and reason.
func reasonCounts(skips []cost.ReconcileSkip) []reasonCount {
	at := map[[2]string]int{}
	var out []reasonCount
	for _, s := range skips {
		k := [2]string{string(s.Code), s.Reason}
		i, ok := at[k]
		if !ok {
			i = len(out)
			at[k] = i
			out = append(out, reasonCount{code: s.Code, reason: s.Reason})
		}
		out[i].n++
	}
	slices.SortFunc(out, func(a, b reasonCount) int {
		return cmp.Or(cmp.Compare(b.n, a.n), strings.Compare(string(a.code), string(b.code)), strings.Compare(a.reason, b.reason))
	})
	return out
}

// changeClass is the class c is in, as S3 lists it.
func changeClass(c cost.ReconcileChange) string {
	if c.RecordedClass != "" {
		return c.RecordedClass
	}
	return string(c.Class)
}

// describeChange says what c did, in words.
func describeChange(c cost.ReconcileChange) string {
	var b strings.Builder
	switch c.Code {
	case cost.ReconcileGone, cost.ReconcileBucketGone, cost.ReconcileClassClosed:
		fmt.Fprintf(&b, "%s in %d objects closed at the snapshot (%s). It left at some time between %s and the snapshot, so its storage is counted to the snapshot, which errs high",
			formatBytes(c.FromBytes), c.FromObjects, c.Detail, c.SeenAt.UTC().Format(time.RFC3339))
	case cost.ReconcileMovedClosed:
		fmt.Fprintf(&b, "%s in %d objects closed at %s (%s)", formatBytes(c.FromBytes), c.FromObjects, c.At.UTC().Format(time.RFC3339), c.Detail)
	case cost.ReconcileCountedTwice: // #2480: nothing left, or was deleted
		if countedTwiceClosed(c) {
			fmt.Fprintf(&b, "%s in %d objects closed at the snapshot (%s)", formatBytes(c.FromBytes), c.FromObjects, c.Detail)
			if c.DeletedBytes > 0 || c.DeletedObjects > 0 {
				fmt.Fprintf(&b, "; %s in %d objects of it deleted", formatBytes(c.DeletedBytes), c.DeletedObjects)
			}
			break
		}
		fmt.Fprintf(&b, "%s in %d objects, now %s in %d objects (%s)", formatBytes(c.FromBytes), c.FromObjects,
			formatBytes(c.ToBytes), c.ToObjects, c.Detail)
		if c.DeletedBytes > 0 || c.DeletedObjects > 0 {
			fmt.Fprintf(&b, "; %s in %d objects deleted besides", formatBytes(c.DeletedBytes), c.DeletedObjects)
		}
	case cost.ReconcileResized:
		fmt.Fprintf(&b, "%s in %d objects, now %s in %d objects (%s)", formatBytes(c.FromBytes), c.FromObjects, formatBytes(c.ToBytes), c.ToObjects, c.Detail)
		if c.DeletedBytes > 0 || c.DeletedObjects > 0 {
			fmt.Fprintf(&b, "; %s in %d objects deleted", formatBytes(c.DeletedBytes), c.DeletedObjects)
		}
	case cost.ReconcileNestedCounted: // #2729: a count made twice, nothing deleted
		if nestedCountedClosed(c) {
			fmt.Fprintf(&b, "%s in %d objects closed at the snapshot (%s)", formatBytes(c.FromBytes), c.FromObjects, c.Detail)
			break
		}
		fmt.Fprintf(&b, "%s in %d objects, now %s in %d objects (%s)", formatBytes(c.FromBytes), c.FromObjects, formatBytes(c.ToBytes),
			c.ToObjects, c.Detail)
	case cost.ReconcileLocated:
		fmt.Fprintf(&b, "given location %q (%s)", c.Location, c.Detail)
	case cost.ReconcileClassOpened, cost.ReconcileAdopted, cost.ReconcileMovedOpened, cost.ReconcileAttributed:
		from := "the snapshot"
		if c.Code == cost.ReconcileMovedOpened || c.Code == cost.ReconcileAttributed {
			from = c.At.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&b, "%s in %d objects opened from %s (%s)", formatBytes(c.ToBytes), c.ToObjects, from, c.Detail)
		if c.Rate != nil {
			fmt.Fprintf(&b, ", at $%.6g list / $%.6g net per GB-month (%s)", c.Rate.List, c.Rate.Net, c.Rate.Source)
		}
	case cost.ReconcileRepriced:
		fmt.Fprintf(&b, "%s in %d objects", formatBytes(c.ToBytes), c.ToObjects)
		if f, r := c.FromRate, c.Rate; f != nil && r != nil {
			fmt.Fprintf(&b, ", $%.6g list / $%.6g net per GB-month, now $%.6g list / $%.6g net (%s)", f.List, f.Net, r.List, r.Net, r.Source)
			if !pricesNear(f.StandardList, r.StandardList) || !pricesNear(f.StandardNet, r.StandardNet) {
				fmt.Fprintf(&b, ", its overhead at STANDARD's $%.6g list / $%.6g net, now $%.6g list / $%.6g net",
					f.StandardList, f.StandardNet, r.StandardList, r.StandardNet)
			}
			if !pricesNear(f.MonitoringList, r.MonitoringList) || !pricesNear(f.MonitoringNet, r.MonitoringNet) {
				fmt.Fprintf(&b, ", its monitoring fee $%.6g list / $%.6g net per 1,000 objects, now $%.6g list / $%.6g net",
					f.MonitoringList, f.MonitoringNet, r.MonitoringList, r.MonitoringNet)
			}
		}
		fmt.Fprintf(&b, " (%s)", c.Detail)
	}
	if c.EarlyDeletion.ListCost > 0 || c.EarlyDeletion.NetCost > 0 {
		fmt.Fprintf(&b, "; early deletion %s list / %s net", dollars(c.EarlyDeletion.ListCost), dollars(c.EarlyDeletion.NetCost))
	}
	return b.String()
}

// countedTwiceClosed reports whether c, a ReconcileCountedTwice change,
// closed its entry whole, not cut it to what else is stored (#2480).
func countedTwiceClosed(c cost.ReconcileChange) bool {
	return c.ToBytes == 0 && c.ToObjects == 0
}

// nestedCountedClosed reports whether c, a ReconcileNestedCounted change,
// closed its entry whole: it counted nothing but the objects of uploads
// stored inside its upload's root (#2729).
func nestedCountedClosed(c cost.ReconcileChange) bool {
	return c.ToBytes == 0 && c.ToObjects == 0
}

// tally counts rep's changes: closes, corrections, entries opened (an
// attribution's too), locations given, and re-pricings; and the first
// sightings recorded and removed, where there are any.
func tally(rep cost.ReconcileReport) string {
	var closes, resized, opened, located, repriced int
	for _, c := range rep.Changes {
		switch c.Code {
		case cost.ReconcileGone, cost.ReconcileBucketGone, cost.ReconcileClassClosed, cost.ReconcileMovedClosed:
			closes++
		case cost.ReconcileResized:
			resized++
		case cost.ReconcileCountedTwice:
			if countedTwiceClosed(c) {
				closes++
			} else {
				resized++
			}
		case cost.ReconcileNestedCounted:
			if nestedCountedClosed(c) {
				closes++
			} else {
				resized++
			}
		case cost.ReconcileClassOpened, cost.ReconcileAdopted, cost.ReconcileMovedOpened, cost.ReconcileAttributed:
			opened++
		case cost.ReconcileLocated:
			located++
		case cost.ReconcileRepriced:
			repriced++
		}
	}
	out := fmt.Sprintf("closes %d, corrections %d, entries opened %d, locations given %d, re-pricings %d",
		closes, resized, opened, located, repriced)
	if rep.SightingsRecorded > 0 || rep.SightingsRemoved > 0 {
		out += fmt.Sprintf(", first sightings of data no project's budget counts recorded %d, removed %d", rep.SightingsRecorded, rep.SightingsRemoved)
	}
	return out
}

// dollars is v in dollars, to the cent, or to six places below a cent.
func dollars(v float64) string {
	if v < 0.01 {
		return fmt.Sprintf("$%.6f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}
