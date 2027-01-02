## cargoship cost budget reconcile

Check the accrual ledger against what S3 stores

### Synopsis

Check the accrual ledger against an S3 listing of where its uploads are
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
                 upload's root (&lt;prefix&gt;/uploads/&lt;A&gt;/nested) is counted in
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
                 uploads/&lt;id&gt;/. A direct upload before v0.31.0 stored its
                 files at &lt;prefix&gt;/&lt;path&gt;, outside it, so its data may be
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
it lists &lt;prefix&gt;/uploads/, paginated, which needs only s3:ListBucket on each
bucket. While a tree where a release before v0.58.0 stored its uploads holds
an object or can't be listed (#3167), its open entries stay open, uncounted.
Every object under uploads/&lt;id&gt;/ but its manifests, partial manifests and
compaction backups is the upload's data. It writes only the budget store's
accrual ledger and its listing record (accrual/* on an S3 store; on a local
store, budgets.accrual.json and budgets.accrual-listings.json beside its
file), and only with --apply. With a project it lists every project's
locations too, so it judges that project's entries as a run of every project
does (an upload moved to another project's location is moved there, not
gone), and changes only them. A listing that fails stops the run before it
writes anything, but for one: with a project, S3 denying a location only
other projects' entries are recorded under is a warning, and that run closes
none of the project's entries as gone, or in a move (unlisted).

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


```
cargoship cost budget reconcile [project-id] [flags]
```

### Options

```
      --adopt                     Open entries in the project named for data no open entry stands for
      --apply                     Write the changes to the accrual ledger (default: a dry run that writes nothing)
      --attribute stringArray     UPLOAD:CLASS=TIME: open data counted by no project's budget, upload UPLOAD's in CLASS, in the project named by hand, from TIME, when the copy was made (RFC 3339, or a date in UTC); with --adopt and --note (repeatable)
      --bucket-gone stringArray   A bucket you confirm is gone: close its entries though S3's NoSuchBucket alone doesn't (repeatable)
  -h, --help                      help for reconcile
      --json                      Output as JSON
      --location stringArray      An s3://bucket/prefix to list, besides the entries' own; an entry with no location is matched to one by its upload ID (repeatable)
      --min-age duration          Leave uploads recorded, or closed, this recently before the snapshot for a later run (default 15m0s)
      --moved-at stringArray      UPLOAD=TIME: when the copy where upload UPLOAD is now was made, for a move made with S3 Replication, which its listing can't date (RFC 3339, or a date in UTC); with --adopt (repeatable)
      --note string               Why --attribute is given, recorded with each entry it opens (at most 500 printable characters)
      --region string             AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
  -v, --verbose                   List each entry not re-priced (fallback_price), not just how many there are for each reason
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
      --store string                 Budget store location: a local file path, or s3://bucket/prefix for a shared, durable store (default: $CARGOSHIP_BUDGET_STORE, else the config file's cost_control.budget_store_location, else the local default file). upload, sync and the other budget-checked commands enforce from that default, not from --store
  -t, --trace                        Enable trace messages in output
```

