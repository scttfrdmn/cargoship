## cargoship delete

Delete a CargoShip upload from S3

### Synopsis

Delete a complete CargoShip upload including all chunks, shards, and manifest.

The delete command removes an entire upload from S3:
1. Downloads manifest to identify all S3 objects
2. Lists them, so it counts and deletes only the objects that exist
3. Aborts the multipart uploads left open under its uploads/&lt;id&gt;/ by a run
   that stopped while storing a chunk, whose parts S3 bills until then
4. Deletes its data objects: the chunk archives across all shards, or a
   direct upload's one object per file, from its own uploads/&lt;id&gt;/ (and,
   for a version prune compacted, its chunks and files in those of the
   versions it merged, which hold no manifest now)
5. Deletes every other object under the upload's own uploads/&lt;id&gt;/ that the
   manifest doesn't name (a partial manifest, chunks of an interrupted run),
   except one another upload's manifest names: that is kept, and reported
6. Deletes the manifest file
7. Shows summary of deleted objects and the space freed

When a budget store exists, what S3 confirms it deleted closes the upload's
entries in the accrual ledger, and those of any upload whose objects its
manifest names, booking the rest of a storage class's minimum storage
duration for data deleted before it ends. What is still stored after the
delete, by a listing made then, stays open. If that early deletion takes or
keeps a cost budget over its limit, delete warns; it doesn't refuse.

A multipart upload there that received a part in the last 15 minutes is a
run still storing a chunk, so delete refuses until none has. If S3 refuses to
abort one, delete stops before deleting anything, so the upload is as it was,
and exits 1.

An interrupted upload, which has no final manifest, only the partial manifest
its run saved, is deleted the same way from its partial manifest, which goes
last. Since a running upload saves that partial manifest every 30 seconds,
delete refuses one saved less than 5 minutes ago: the upload may still be
running. It also refuses while anything else under uploads/&lt;id&gt;/ was written
in the last 5 minutes, since a running upload whose partial manifest can't be
saved shows only by the chunks it stores. A direct one that a release from
v0.31.0 to v0.51.1 stored to a prefix with a // or a . or .. segment
(s3://BUCKET/X//Y) has its files under that prefix with them collapsed,
X/Y/uploads/&lt;id&gt;/ (in its files/ from v0.44.0). They go with it, as a
completed upload's do, and so do the files its run stored in that files/
after it last saved the partial manifest, by the rule a resume deletes those
by: none in an upload root that holds an upload's manifest. A multipart
upload a stopped run left open there is aborted with it only when it is where
the files are (in that files/, or, as its manifest records them before
v0.44.0, directly under X/Y/uploads/&lt;id&gt;/), in no upload root that holds an
upload's manifest or that is below the upload's own; the plan names any
other, Not aborted, and leaves it open. A file there written in the last 5
minutes, or a multipart upload there that received a part in the last 15,
refuses the delete too
(https://github.com/scttfrdmn/cargoship/issues/2568).

An interrupted upload whose partial manifest can't be read (it is corrupt, or
under a KMS key you can't use) is refused, since that manifest says what the
upload stored. If the upload is abandoned, --allow-unreadable deletes it
anyway: every object under its uploads/&lt;id&gt;/, the partial manifest last,
except one another upload's manifest names. Delete takes only the objects
there from a readable partial manifest too, so nothing is missed. The other
checks still apply. One whose partial manifest records another upload ID was
copied or moved here; --allow-relocated deletes only the objects under its
own uploads/&lt;id&gt;/. Such a copy whose partial manifest also records the
prefix it is read under with a leading slash is refused, as its keys name
the original's objects under /PREFIX/uploads/&lt;id&gt;/
(https://github.com/scttfrdmn/cargoship/issues/2514).

A manifest a later release wrote (its format floor, or a format feature this
release doesn't know) is refused whatever the flags, and the refusal says to
upgrade cargoship: the upload's own, final or partial, one in the version
chain it builds on, one under the prefix, which may build on it, and one in
an upload root nested in its own, which --allow-nested-uploads deletes with
it. --allow-unreadable, --allow-dependents and --allow-nested-uploads don't
get past it. One a release before v0.58.0 wrote is refused with the way on
from it, and, as another manifest that can't be read, --allow-unreadable
goes past it where it goes past one; in a nested upload root, it is one of
what --allow-nested-uploads deletes
(https://github.com/scttfrdmn/cargoship/issues/3166).

A run that stopped before it saved any manifest (a sync that was interrupted
or crashed, a failed ghostship cycle) leaves only its objects under
uploads/&lt;id&gt;/. Delete finds them by
listing that prefix, and refuses while anything there was written in the
last 15 minutes.

WARNING: This operation is IRREVERSIBLE. All data will be permanently deleted.

Anyone who may PutObject under the prefix may have written the manifest, so
delete judges it as a read does before it plans anything, and refuses (exit
1, in a dry run too) one a read doesn't trust: a plaintext manifest of data
stored under a KMS key that isn't stored under that key, or one sealed under
another key than its data's or its parent's. --trust-plaintext-manifest and
--trust-manifest-key accept one, as for restore. --trust-plaintext-manifest
also accepts a manifest read from its encrypted object whose content records
no manifest encryption, which CargoShip never seals: delete is the way to
remove such a plant, and takes only its own roots' objects without
--allow-outside-objects. A version whose parent isn't stored, or that links
into another dataset, is judged on its own, with a warning; one whose chain
can't be read for any other reason, as a corrupt parent or one under a KMS
key that can't be used, is refused, unless --allow-unreadable, which judges
it on its own too, with a warning. Otherwise fix the read and retry.

It refuses too (exit 1, in a dry run too, and deletes nothing, its manifest
neither) when the manifest names a data object outside the upload's own
uploads/&lt;id&gt;/ (current and pre-#1012, under /PREFIX/ for one held rooted,
and under the prefix with // or . or .. collapsed, as above), and names
each. CargoShip has stored every upload's objects there since v0.31.0, and a
manifest planted under the prefix can name any object of the bucket
(https://github.com/scttfrdmn/cargoship/issues/2653). A direct upload before
v0.31.0 stored each file at PREFIX/&lt;path&gt;: once you have checked that the
manifest is genuine, --allow-outside-objects deletes them with the upload.
The flag also deletes an object at the key a balance --execute from v0.42.0
until #1637 stored a chunk at, in a bucket named "uploads", outside every
upload root of the prefix, which delete refuses when it would delete the
object there: a manifest planted under the prefix places that key by the
prefix and bucket it records. An object the manifest names, at its key or
at such a key, in an upload root, uploads/&lt;id&gt;/, other than this upload's
and outside the prefix's own uploads/ trees, that holds no manifest, delete
never deletes, whatever the flags, refuses nothing over, and lists as Not
deleted, with its root (https://github.com/scttfrdmn/cargoship/issues/2781):
it may be another dataset's data, as a version prune compacted still reads
its ancestors' chunks in their roots once their manifests are gone, and a
manifest planted under a prefix that ends in /uploads names that of the
dataset one level up. Any key with uploads/&lt;segment&gt;/ in it, whatever the
segment, is in such a root, so a chunk such a balance under the prefix
"uploads" stored is kept too. They are kept: check who wrote the manifest,
and that no dataset at the root reads them, before you remove them by hand.
One object
outside them is taken without it: a chunk or file a version
prune compacted names in the uploads/&lt;id&gt;/ of a version prune deleted, which
holds no manifest under any spelling of the prefix, and where nothing was
written in the last 15 minutes and no multipart upload received a part in
them. Otherwise a run may still be storing it before its first manifest, and
delete refuses whatever the flags: run it again later. A file of an upload
a prune before v0.52.0 merged into this version, which that upload stored
under the prefix with its // or . or .. collapsed, refuses nothing: delete
never deletes one, whatever the flags, and lists it as Kept. An object in the
uploads/&lt;id&gt;/ of another upload whose manifest is stored there is that
upload's, as a file under x/y/uploads/&lt;id&gt;/ is under x//y when that upload's
manifest is under x//y/uploads/&lt;id&gt;/. When a manifest here other than this
upload's names it, delete leaves it in place, lists it as Not deleted, and
deletes the rest. One no other manifest names refuses the delete, and
--allow-outside-objects leaves it in place. These checks run again just
before deleting.

It refuses too (exit 1, in a dry run too, and deletes nothing) when an
object it would delete, or a multipart upload it would abort, is in an
upload root nested in its own, uploads/&lt;id&gt;/ below its uploads/&lt;id&gt;/ (or
below its root under /PREFIX/, for one held rooted), or beside one: under
the prefix the upload there was stored under, where a direct upload before
v0.31.0 stored its files, unless that prefix is this upload's own root.
The root and that prefix are matched with their // or . or .. collapsed
too, as a direct upload before v0.52.0 stored its files there. Such a root
is marked by what CargoShip writes in an upload's root: an object directly
in it whose name starts with "manifest." (a manifest, gzipped, encrypted or
partial, or a backup), a chunk under one of its shard- directories, a file
under its files/, as a direct upload stores before it saves its first
manifest (unless the root is in this upload's own files/ and its manifest,
final or partial, names the file), or a multipart upload. Another
upload may be stored there, as one whose prefix is inside this upload's
root is, and a release before v0.56.0 deleted it with this one, its
manifest too (https://github.com/scttfrdmn/cargoship/issues/2877). The
refusal names each such root, the first 10, with the commands that check
what it holds. cargoship list reads only a final manifest, so a root it
can't read may still hold an upload that is still running, or was
interrupted; aws s3 ls --recursive lists the objects there and when each
was written, but no multipart upload that hasn't completed, which aws s3api
list-multipart-uploads lists. If anything is recent, wait before
--allow-nested-uploads, and check again. A direct upload of a tree that holds such a file
itself, as a web site's uploads/x/manifest.json, is refused too: the
refusal names each such file its manifest names, and says how to tell
whether this upload wrote it (aws s3api head-object, or CloudTrail). So is
an interrupted direct upload of a tree that holds uploads/x/files/, when it
stored a file there after its last partial manifest, which doesn't name it:
nothing tells that file from another upload's, and the refusal says it may
be this upload's own, and how to tell.
--allow-nested-uploads deletes them as v0.55.0 did, and names each such
root once it is done. It reads each object there named as a manifest is
(manifest.*), whatever the name, first, at the key it listed, and deletes
the root with the flag alone only when it reads each one whole, marked
with this release's format floor: one a later release wrote, or sealed as
only a later release seals one, is refused whatever the flags, and the
refusal says to upgrade cargoship; any other is refused unless
--allow-unreadable is given as well, which deletes it unjudged, and the
refusal names what else gets past it: the s3:GetObject on its key, or the
kms:Decrypt on a sealed one's key, that S3 or KMS refused; enabling the
KMS key it is encrypted under, or cancelling its deletion; restoring an
archived one; a retry; or, for one it can't judge (a release's before
v0.58.0, which lacks the marker as a later format may, one of a name it
reads none from, over a bound, or that doesn't decode), the upgrade first,
as a later release may have written it, and then --allow-unreadable, or,
for a release's before v0.58.0, that release's cargoship delete. The
budget entries of an upload stored there close
with what was deleted only in a budget store here that records them at
that location; one in another store, such as another machine's, stays open
until budget reconcile runs with that store. It looks again just before
deleting, in each such root an object it deletes is in, and at the
multipart uploads it aborts. A look that fails, that one or the first,
refuses the delete whatever the flags, --allow-nested-uploads included: the
refusal names the s3:ListBucket on that root (or
s3:ListBucketMultipartUploads) S3 refused, or says to retry once S3 lists
it.

Before deleting, it refuses if the upload is still needed: if a newer
version chains through it or another upload names its objects (a compacted
version, or one that reuses its data), or if a manifest under the prefix can't
be read, so a dependent can't be ruled out. An interrupted upload counts by
its partial manifest, since resume would finish it on those objects; resume
it, or delete it, first. It checks again just before
deleting, after the confirmation prompt. If the uploads under the prefix
can't be listed at all, it refuses outright.

Once its deletes are done, whether each succeeded or not, it lists the
manifests under the prefix again, final and partial, and exits 1 naming each
version or interrupted upload stored, or stored again, since its last check
before the deletes that builds on a version whose manifest it removed, or
reads an object it sent a delete of, with what to do. What --allow-dependents
or --allow-unreadable let past isn't judged again. It exits 1 too, with
"couldn't confirm that no version needs what it removed", when it can't read
one, or a version its chain names, or the listing fails, or when anything
is left of an interrupted upload whose partial manifest went meanwhile, or
what is left can't be listed. It can't see one stored after that listing: nothing keeps one from being stored
while it runs until the fence of
https://github.com/scttfrdmn/cargoship/issues/3112, so until then don't run
it on a dataset while a sync, an upload, a resume or a balance writes to it.
Nor does it read the manifests a release before v0.44.0 stored under
/PREFIX/uploads/. What to do on each exit 1:
https://cargoship.app/reference/recovery#delete-or-prune-a-version-stored-while-it-ran-may-not-restore

It also refuses, its dry run too (exit 1), a version holding a file that a
balance of a release from v0.31.0 to v0.51.1 moved and that verify --deep
fails, as MISBALANCED or UNRESOLVED (#1940): deleting it deletes the chunks
a repair or a check of the file reads. It checks those files as verify
--deep does, and so costs requests only for a version that has them: GETs
of chunk data, in a dry run too, can cost retrieval fees (STANDARD_IA,
GLACIER_IR). Restore any archived chunk the check names first. Then repair
the version with balance --repair, or accept its files with balance
--repair --execute --accept-unresolved. It refuses a version holding a file
whose order can't be told (ORDER UNKNOWN) too, unless --accept-unresolved
(#2432). A version that depends on it, as --allow-dependents leaves one, is
checked as well, of the files a balance of it moved. A copy, which balance
--repair refuses (another bucket, prefix or upload ID), is checked, but
warns only; an interrupted upload, or one that saved no manifest, isn't
checked. A check that can't run refuses the delete. A release before
v0.54.0 doesn't check.

A version that is the last of its dataset to hold some files takes them out
of the backup: files no other version of the dataset holds, and no version
recorded deleted, as when a later full version (sync --force) left out the
files deleted locally. A version that chains through it, which
--allow-dependents leaves unrestorable, holds none of them after the delete.
Delete names them, in a dry run too. When every other
version records that its sync doesn't track deletes, the dataset promises
that a file deleted from the source stays in the backup, so the delete is
refused, as dataset prune refuses the same loss, and checked again after the
prompt; --allow-dropping-files deletes it anyway. --allow-dependents doesn't
override this refusal: with it, a delete also needs --allow-dropping-files when
the dataset's syncs don't track deletes, since the dependents it leaves
unrestorable keep none of the files. A version written before v0.52.0 records
neither, so it only warns.

A full version (sync --force, or a fleet cycle's after its cache expired)
that records it replaced the upload counts, for restore --as-of, browse
--as-of and dataset diff with a date, from no earlier than the upload
(#2886), and so does one that replaced a version built on it, which
--allow-dependents leaves. When the delete would lower that time, as when a
writer whose clock was behind recorded the version, delete stores its
manifest again recording the time it counted from (not_before), after every
check and before it deletes anything, as dataset prune does for a version it
keeps (#3005, #3053); without it, a date before the upload would take such a
version once the upload is gone. The summary names each such version, in a
dry run too. A stamp that only the check after the prompt finds, or finds at
another time, refuses the delete before anything is written, with
--allow-undated-replacement too: run it again. Delete refuses (exit 1, in a
dry run too) when it can't store one: a manifest that is encrypted
(--encrypt-manifest), one at a key a release before v0.44.0 wrote, or one
another command stored again since it was read; and a write S3 refuses stops
the delete before anything is deleted. --allow-undated-replacement deletes
it anyway, leaving each such version counted from its own time, which it
names on stderr. When a write fails after the prompt, a version after it
that then needs a time the summary didn't show, or a time other than the one
it showed, is left so too and named, and the delete goes on: delete writes
nothing the summary didn't show. Object Lock doesn't stop the write, as it
doesn't stop dataset prune. A release before v0.57.0 doesn't store it.

An upload under a fleet writer's prefix, [BASE/]writers/&lt;id&gt;/, may be the
version that writer builds on. When the writer's heartbeat there checked in
within the last 2h (fleet monitor's default threshold), or within twice its
cycle when its heartbeat reports a longer one, and names the upload as the
newest version of a source, delete warns, in a dry run too, and names the
writer. Stop the writer before deleting it.

The upload is named by its S3 URL, as upload prints it, or by --bucket,
--prefix and --upload-id. A flag given with the URL must agree with it.

An upload copied or moved here, whose manifest records another prefix or
another upload ID, is refused unless --allow-relocated is given. With it, only
the copy's own objects are deleted, never the original's.

An upload whose manifest records a prefix with a leading slash, as a release
before v0.44.0 recorded one for s3://BUCKET//PREFIX and create upload before
v0.45.0 for --prefix /PREFIX, can have objects under /PREFIX/uploads/&lt;id&gt;/,
and such a release stored its manifest there too. Delete reads it there, and
deletes it whole: what it holds under /PREFIX/uploads/&lt;id&gt;/, the objects
there its manifest doesn't name among them, and, when PREFIX has a // or a
. or .. segment, the direct files such a release stored under that prefix
with them collapsed (/X/Y/uploads/&lt;id&gt;/ for /X//Y). The objects there the
manifest doesn't name are named and kept, as that root is also where an
upload to /X/Y was stored. It refuses, in a dry run too, and deletes
nothing, when the listing of /PREFIX/uploads/&lt;id&gt;/ fails, when a final
manifest of the upload is stored both there and under PREFIX/uploads/&lt;id&gt;/,
as a copy of one is, and for a PREFIX such as /X/.., whose files are under
/uploads/&lt;id&gt;/, where nothing tells them from a bucket-root upload's
(https://github.com/scttfrdmn/cargoship/issues/2141). Its check of the
uploads that depend on the one it deletes lists /PREFIX/uploads/ too, for
those such a release stored there: when that upload, or one under
PREFIX/uploads/, records such a prefix, and when that upload, or one under
PREFIX/uploads/ that depends on it, records a manifest format before 2.3,
which every release before v0.51.0 wrote. A listing there that fails
refuses the delete: allow s3:ListBucket on /PREFIX/uploads/. An upload with
no manifest that has objects under /PREFIX/uploads/&lt;id&gt;/, however PREFIX is
spelled, is refused. A multipart upload that such a release's run left open
under /PREFIX/uploads/&lt;id&gt;/ when it stopped while storing a chunk is aborted
with the upload, for one with no manifest and for one whose manifest records
such a prefix, and one still receiving parts refuses the delete, as under
PREFIX/uploads/&lt;id&gt;/ (https://github.com/scttfrdmn/cargoship/issues/2484).
A stale one under /X/Y/uploads/&lt;id&gt;/, which is also where an upload to /X/Y
was stored, is aborted only by the rule one under X/Y/uploads/&lt;id&gt;/ is: the
plan names any other, Not aborted, and leaves it open.
Listing its parts and aborting it take s3:ListMultipartUploadParts and
s3:AbortMultipartUpload on arn:aws:s3:::BUCKET//PREFIX/uploads/&lt;id&gt;/*, which
a grant on BUCKET/PREFIX/* doesn't cover; a refusal of either refuses the
delete, and deletes nothing. If S3 refuses the listing of the objects, or of
the multipart uploads, under /PREFIX/uploads/&lt;id&gt;/ of an upload with no
manifest, the delete is refused when a version under PREFIX/uploads/ records
such a prefix. Otherwise the plan notes where it couldn't look (Rooted
roots:), and that what a release before v0.52.0 stored of the upload there
wasn't looked at, or deleted, and the delete goes on, as before. The
upload's ID isn't judged by its shape. Any other failure of that listing
refuses it. An interrupted upload, or one with no manifest, is refused on
the same terms when S3 refuses delete's read of a final manifest of it under
/PREFIX/uploads/&lt;id&gt;/ and the listing there, as S3 refuses a role whose
s3:GetObject covers only PREFIX/* and whose s3:ListBucket covers only the
prefix PREFIX/; an interrupted upload's own partial manifest counts among
the versions. A release before v0.44.0 stored a completed upload's manifest
there, and a resume of it until v0.51.1 may have left objects under
PREFIX/uploads/&lt;id&gt;/. Allow s3:GetObject on
arn:aws:s3:::BUCKET//PREFIX/uploads/* and s3:ListBucket on the prefix
/PREFIX/uploads/&lt;id&gt;/, and run delete again, as a dry run first:
'Will delete upload: &lt;id&gt;' means it read the upload's final manifest
there, so the upload is complete, and a version built on it may be there
too; don't delete it unless you mean to remove that completed upload. Only
'Will delete interrupted upload:' or 'Will delete upload with no manifest:'
is of one that didn't complete. No flag overrides the refusal
(https://github.com/scttfrdmn/cargoship/issues/2988). Each line of the plan
that says what the delete leaves unlisted, unlooked at, undeleted or open
(Not listed:, Not looked at:, Not deleted:, Not aborted:) is marked ⚠️, as
is each Kept: line of what may be the upload's; a Kept: line of what other
uploads name isn't.

Use --dry-run to preview what would be deleted without actually deleting.
Use --yes to skip the confirmation prompt (for automation). It overrides none
of the checks: --allow-dependents and --allow-unreadable each override one,
and make whatever depends on the upload unrestorable. --force is a deprecated
alias for --yes.

Examples:
  # Delete an upload (with confirmation)
  cargoship delete s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718

  # Using flags
  cargoship delete --bucket my-bucket --prefix cargoship --upload-id 20261201-a1b2c3d4e5f60718

  # Dry run to see what would be deleted
  cargoship delete s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --dry-run

  # Delete without the confirmation prompt (automation); still refused if
  # anything depends on the upload
  cargoship delete s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --yes


```
cargoship delete [s3://bucket/prefix/uploads/upload-id] [flags]
```

### Options

```
      --accept-unresolved            Delete though the version holds files a balance before v0.52.0 moved whose order can't be told (ORDER UNKNOWN), accepting them as they are. It doesn't accept MISBALANCED or UNRESOLVED files; balance --repair does
      --allow-dependents             Delete even though newer versions chain through this upload or other uploads name its objects (they become unrestorable, and keep none of its files: when the dataset's syncs don't track deletes, a delete that drops files no other version holds also needs --allow-dropping-files), or the backup a prune left beside a version it compacted builds on it (the compaction may still be undone, and the undo then chains that version to a manifest that is gone, #2826)
      --allow-dropping-files         Delete the last version of its dataset that holds some files though the dataset's syncs don't track deletes, so the files leave the backup with it
      --allow-nested-uploads         Delete the upload though some of what it deletes, or aborts, is in, or beside, an upload root nested in its own, uploads/<id>/ below it, that holds what CargoShip writes in an upload's root (a manifest, a chunk, a file under files/ (unless a manifest it read names it, in its own files/), or a multipart upload), which it otherwise refuses: another upload may be stored there. It deletes them as releases before v0.56.0 did and names each such root once it is done. It reads each manifest there first: one a later release wrote is refused whatever the flags (#3166), and one it can't read is refused too, unless --allow-unreadable is given as well, which deletes it unjudged. A root it can't list is refused whatever the flags. The budget entries of an upload stored there close only in a budget store here that records them at that location; budget reconcile closes the others
      --allow-outside-objects        Also delete the objects the manifest names outside the upload's own uploads/<id>/, which delete otherwise refuses: the files of a direct upload before v0.31.0, at PREFIX/<path>, and a chunk at the key a balance before #1637 stored it at outside every upload root. Check the manifest is genuine first: a planted one can name any object of the bucket. Never deletes another upload's, whose manifest is stored in its root, nor any object in another upload root, uploads/<id>/, whatever the segment (#2781): those are left in place
      --allow-relocated              Delete a copied or moved upload, whose manifest records a different prefix or upload ID; only its own objects, under --prefix and its own uploads/<id>/, are removed
      --allow-undated-replacement    Delete the upload even though delete can't store again, with the time --as-of counts it from, a full version (sync --force) that counts from the upload's time: one whose manifest is encrypted (--encrypt-manifest), at a key a release before v0.44.0 wrote, changed since delete read it, or whose write S3 refuses. --as-of, and dataset diff with a date, then count that version from its own time, which may be behind, so a date before the upload can take it, or a version built on it (#3053)
      --allow-unreadable             Delete even though some upload manifests under the prefix can't be read (any of them that depends on this upload becomes unrestorable); for an interrupted upload whose own partial manifest can't be read, delete every object under its uploads/<id>/; for a version whose chain can't be read, judge its manifest by its own data alone. None of these goes past a manifest a later release wrote, which is refused whatever the flags (#3166)
  -b, --bucket string                S3 bucket name (or provide S3 URL as argument)
      --dry-run                      Show what would be deleted without actually deleting
  -h, --help                         help for delete
  -p, --prefix string                S3 prefix for upload (default: empty)
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
  -u, --upload-id string             Upload ID to delete (or provide S3 URL as argument)
  -y, --yes                          Skip the confirmation prompt (for automation); overrides none of the safety checks
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

