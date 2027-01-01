package cmd

// deleteLong is the help of the delete command (NewDeleteCmd), kept out of
// it so that a sentence added here doesn't grow it (#3156, #3142).
const deleteLong = `Delete a complete CargoShip upload including all chunks, shards, and manifest.

The delete command removes an entire upload from S3:
1. Downloads manifest to identify all S3 objects
2. Lists them, so it counts and deletes only the objects that exist
3. Aborts the multipart uploads left open under its uploads/<id>/ by a run
   that stopped while storing a chunk, whose parts S3 bills until then
4. Deletes its data objects: the chunk archives across all shards, or a
   direct upload's one object per file, from its own uploads/<id>/ (and,
   for a version prune compacted, its chunks and files in those of the
   versions it merged, which hold no manifest now)
5. Deletes every other object under the upload's own uploads/<id>/ that the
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
running. It also refuses while anything else under uploads/<id>/ was written
in the last 5 minutes, since a running upload whose partial manifest can't be
saved shows only by the chunks it stores. A direct one that a release from
v0.31.0 to v0.51.1 stored to a prefix with a // or a . or .. segment
(s3://BUCKET/X//Y) has its files under that prefix with them collapsed,
X/Y/uploads/<id>/ (in its files/ from v0.44.0). They go with it, as a
completed upload's do, and so do the files its run stored in that files/
after it last saved the partial manifest, by the rule a resume deletes those
by: none in an upload root that holds an upload's manifest. A multipart
upload a stopped run left open there is aborted with it only when it is where
the files are (in that files/, or, as its manifest records them before
v0.44.0, directly under X/Y/uploads/<id>/), in no upload root that holds an
upload's manifest or that is below the upload's own; the plan names any
other, Not aborted, and leaves it open. A file there written in the last 5
minutes, or a multipart upload there that received a part in the last 15,
refuses the delete too
(https://github.com/scttfrdmn/cargoship/issues/2568).

An interrupted upload whose partial manifest can't be read (it is corrupt, or
under a KMS key you can't use) is refused, since that manifest says what the
upload stored. If the upload is abandoned, --allow-unreadable deletes it
anyway: every object under its uploads/<id>/, the partial manifest last,
except one another upload's manifest names. Delete takes only the objects
there from a readable partial manifest too, so nothing is missed. The other
checks still apply. One whose partial manifest records another upload ID was
copied or moved here; --allow-relocated deletes only the objects under its
own uploads/<id>/. Such a copy whose partial manifest also records the
prefix it is read under with a leading slash is refused, as its keys name
the original's objects under /PREFIX/uploads/<id>/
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
uploads/<id>/. Delete finds them by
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
uploads/<id>/ (current and pre-#1012, under /PREFIX/ for one held rooted,
and under the prefix with // or . or .. collapsed, as above), and names
each. CargoShip has stored every upload's objects there since v0.31.0, and a
manifest planted under the prefix can name any object of the bucket
(https://github.com/scttfrdmn/cargoship/issues/2653). A direct upload before
v0.31.0 stored each file at PREFIX/<path>: once you have checked that the
manifest is genuine, --allow-outside-objects deletes them with the upload.
The flag also deletes an object at the key a balance --execute from v0.42.0
until #1637 stored a chunk at, in a bucket named "uploads", outside every
upload root of the prefix, which delete refuses when it would delete the
object there: a manifest planted under the prefix places that key by the
prefix and bucket it records. An object the manifest names, at its key or
at such a key, in an upload root, uploads/<id>/, other than this upload's
and outside the prefix's own uploads/ trees, that holds no manifest, delete
never deletes, whatever the flags, refuses nothing over, and lists as Not
deleted, with its root (https://github.com/scttfrdmn/cargoship/issues/2781):
it may be another dataset's data, as a version prune compacted still reads
its ancestors' chunks in their roots once their manifests are gone, and a
manifest planted under a prefix that ends in /uploads names that of the
dataset one level up. Any key with uploads/<segment>/ in it, whatever the
segment, is in such a root, so a chunk such a balance under the prefix
"uploads" stored is kept too. They are kept: check who wrote the manifest,
and that no dataset at the root reads them, before you remove them by hand.
One object
outside them is taken without it: a chunk or file a version
prune compacted names in the uploads/<id>/ of a version prune deleted, which
holds no manifest under any spelling of the prefix, and where nothing was
written in the last 15 minutes and no multipart upload received a part in
them. Otherwise a run may still be storing it before its first manifest, and
delete refuses whatever the flags: run it again later. A file of an upload
a prune before v0.52.0 merged into this version, which that upload stored
under the prefix with its // or . or .. collapsed, refuses nothing: delete
never deletes one, whatever the flags, and lists it as Kept. An object in the
uploads/<id>/ of another upload whose manifest is stored there is that
upload's, as a file under x/y/uploads/<id>/ is under x//y when that upload's
manifest is under x//y/uploads/<id>/. When a manifest here other than this
upload's names it, delete leaves it in place, lists it as Not deleted, and
deletes the rest. One no other manifest names refuses the delete, and
--allow-outside-objects leaves it in place. These checks run again just
before deleting.

It refuses too (exit 1, in a dry run too, and deletes nothing) when an
object it would delete, or a multipart upload it would abort, is in an
upload root nested in its own, uploads/<id>/ below its uploads/<id>/ (or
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

An upload under a fleet writer's prefix, [BASE/]writers/<id>/, may be the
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
v0.45.0 for --prefix /PREFIX, can have objects under /PREFIX/uploads/<id>/,
and such a release stored its manifest there too. Delete reads it there, and
deletes it whole: what it holds under /PREFIX/uploads/<id>/, the objects
there its manifest doesn't name among them, and, when PREFIX has a // or a
. or .. segment, the direct files such a release stored under that prefix
with them collapsed (/X/Y/uploads/<id>/ for /X//Y). The objects there the
manifest doesn't name are named and kept, as that root is also where an
upload to /X/Y was stored. It refuses, in a dry run too, and deletes
nothing, when the listing of /PREFIX/uploads/<id>/ fails, when a final
manifest of the upload is stored both there and under PREFIX/uploads/<id>/,
as a copy of one is, and for a PREFIX such as /X/.., whose files are under
/uploads/<id>/, where nothing tells them from a bucket-root upload's
(https://github.com/scttfrdmn/cargoship/issues/2141). Its check of the
uploads that depend on the one it deletes lists /PREFIX/uploads/ too, for
those such a release stored there: when that upload, or one under
PREFIX/uploads/, records such a prefix, and when that upload, or one under
PREFIX/uploads/ that depends on it, records a manifest format before 2.3,
which every release before v0.51.0 wrote. A listing there that fails
refuses the delete: allow s3:ListBucket on /PREFIX/uploads/. An upload with
no manifest that has objects under /PREFIX/uploads/<id>/, however PREFIX is
spelled, is refused. A multipart upload that such a release's run left open
under /PREFIX/uploads/<id>/ when it stopped while storing a chunk is aborted
with the upload, for one with no manifest and for one whose manifest records
such a prefix, and one still receiving parts refuses the delete, as under
PREFIX/uploads/<id>/ (https://github.com/scttfrdmn/cargoship/issues/2484).
A stale one under /X/Y/uploads/<id>/, which is also where an upload to /X/Y
was stored, is aborted only by the rule one under X/Y/uploads/<id>/ is: the
plan names any other, Not aborted, and leaves it open.
Listing its parts and aborting it take s3:ListMultipartUploadParts and
s3:AbortMultipartUpload on arn:aws:s3:::BUCKET//PREFIX/uploads/<id>/*, which
a grant on BUCKET/PREFIX/* doesn't cover; a refusal of either refuses the
delete, and deletes nothing. If S3 refuses the listing of the objects, or of
the multipart uploads, under /PREFIX/uploads/<id>/ of an upload with no
manifest, the delete is refused when a version under PREFIX/uploads/ records
such a prefix. Otherwise the plan notes where it couldn't look (Rooted
roots:), and that what a release before v0.52.0 stored of the upload there
wasn't looked at, or deleted, and the delete goes on, as before. The
upload's ID isn't judged by its shape. Any other failure of that listing
refuses it. An interrupted upload, or one with no manifest, is refused on
the same terms when S3 refuses delete's read of a final manifest of it under
/PREFIX/uploads/<id>/ and the listing there, as S3 refuses a role whose
s3:GetObject covers only PREFIX/* and whose s3:ListBucket covers only the
prefix PREFIX/; an interrupted upload's own partial manifest counts among
the versions. A release before v0.44.0 stored a completed upload's manifest
there, and a resume of it until v0.51.1 may have left objects under
PREFIX/uploads/<id>/. Allow s3:GetObject on
arn:aws:s3:::BUCKET//PREFIX/uploads/* and s3:ListBucket on the prefix
/PREFIX/uploads/<id>/, and run delete again, as a dry run first:
'Will delete upload: <id>' means it read the upload's final manifest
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
`

// datasetPruneLong is the help of the dataset prune command
// (newDatasetPruneCmd), kept out of it as deleteLong is.
const datasetPruneLong = `Reclaim storage by deleting old versions of a dataset, keeping the newest N.

Only objects no kept version still references are removed. Each kept version
whose parent is pruned (the oldest kept version, or the oldest of each branch
when the dataset has forked) is first rewritten self-contained (compaction) so
the pruned versions' manifests can be removed without breaking it; the original
is backed up to a ".pre-compact.bak" object first, and the rewrite is verified
before anything is deleted.

The compaction reads the version and the versions it builds on again, and
stores the rewrite only if the version's manifest is still the one it read (an
S3 conditional write). Once it is stored, it checks the versions it builds on
again. When another command, such as balance, rewrote one of them meanwhile,
the compaction isn't stored, or is undone, and its backup removed; when a
version the undone one builds on again was removed meanwhile, the compaction
is stored again if every object it names is stored, and otherwise the error
names that version, and the backup is kept. When another command, such as
delete, removed one before the check, the compaction stands: it is then the
only manifest that names what that version stored. When the check fails, the
compaction and its backup are kept, and the error names the backup to store
again if one was rewritten, once the manifest there is checked to be still
the compaction, by the ETag (or SHA-256) it gives; when the undo of one fails
because another command stored its manifest there, or removed the version,
it says not to. Each way prune deletes nothing and exits 1, saying to run it
again.

The compaction is stored at the version's normalized key, with its backup
beside it, and a manifest of the version that a release before v0.44.0 stored
under the prefix given with a trailing slash is removed, as balance removes
it. A manifest another command, such as balance, stores over the compaction
meanwhile is kept, and so is the backup, and prune exits 1. The backup is
stored only where there is none, so a version with a backup beside it isn't
compacted, and prune exits 1: another prune is compacting it, or one left
the backup. If no prune is running, the error says to delete it: the
version's manifest still builds on the version before it, so the backup
marks no compaction. Every message about a backup gives that one rule: a
backup beside a compaction (no previous_manifest_id) is kept, marked
checked, and one beside a manifest that builds on the version before it is
deleted. Once its check finds the compaction good, it records that on the
backup. Until then the prune that made it may still undo the compaction, and
when the check or the undo fails the backup may be the version as it was. So
a version whose backup doesn't record its check builds on the backup's
versions too: another prune keeps them, warns on stderr with the backup and
its LastModified, and exits 1 once it is done. A backup a release before
v0.52.0 made records nothing. Prune reads the HEAD of the backup at each of
the two keys a self-contained kept version's manifest may have, and its GET
only when it records no check. A version another prune compacted meanwhile
isn't compacted again.

The compaction also checks, in each version it merges, as stored, the files a
balance of a release from v0.31.0 to v0.51.1 moved (#1940), by when each was
balanced against its version's compaction and by its chunk's mark, reading no
chunk's data. When each such file the rewrite keeps is cleared, or is in a
version already marked checked, the rewrite is marked checked
(rebalance_check), so verify --deep doesn't check those files again. For a
version with such files, this costs two HEADs, and a GET of each one stored,
of the backup beside each upload their chunks are under (none for an
incremental version that names only its own chunks), and a HEAD of each such
chunk the order doesn't clear. A check that can't run warns on stderr, and the
rewrite isn't marked.

Before that, in a dry run too, prune checks each version it removes or
compacts as verify --deep does, and refuses (exit 1, nothing changed) when one
holds such a file that verify --deep fails, as MISBALANCED or UNRESOLVED
(#1940): merging it, or removing its version, deletes the chunks a repair or
a check of it reads. Restore any archived chunk the check names first. Then
repair the version with balance --repair, or accept its files with balance
--repair --execute --accept-unresolved, and prune again. It also refuses a
version holding a file whose order can't be told (ORDER UNKNOWN), unless
--accept-unresolved: the compaction that merges it then records it as
unresolved, and verify --deep keeps reporting it (#2432). A version the prune
keeps is checked too, of the files a balance of a version it removes moved,
whose original chunks it deletes. A copy, a version read from a bucket or a
prefix other than the one it records, which balance --repair refuses, is
checked, and refused for any such file, unless --accept-unresolved, which
accepts them, MISBALANCED and UNRESOLVED ones too: merging one deletes its
original chunk in the copy's bucket, which holds its own bytes, the only
copy of them once the dataset was moved there. A compaction that can't
record the files accepted as unresolved isn't done, and the prune deletes
nothing. A check that can't run refuses the prune. A check
costs requests only for a version with such files, as in verify --deep: the
HEADs and GETs of the backups above, a HEAD of each such file's chunk for its
mark, and GETs of chunk data only for the files the order and the mark don't
clear, which in a dry run too can cost retrieval fees (STANDARD_IA,
GLACIER_IR). A prune that keeps being refused, on a schedule, pays them each
run. The compaction's own check reuses these reads. A release before v0.54.0
doesn't check.

Before it plans anything, in a dry run too, prune judges each version it
keeps, and the versions each builds on, as a read of it does and as sync
judges the chain it builds on, by how their manifests and data are stored
(https://github.com/scttfrdmn/cargoship/issues/2614): a plaintext manifest
of data under a KMS key must be stored under that key, as CargoShip has
stored one since v0.44.0. When a version isn't trusted, prune changes
nothing and exits 1: someone who may write to the bucket but not use the key
may have planted it, to have prune delete the data of the files it records
deleted. --trust-plaintext-manifest prunes it anyway, as readers read it with
that flag. Each version costs a HEAD or two, once a run, and each version
prune compacts a few more, before it plans and again before it stores: of up
to three of the objects its compaction names in each upload root, or of each
version's at the prefix root, and of the object that shows how to store the
compaction. The compaction reads the chain again before it stores anything,
and judges it again unless each manifest is the object judged, by its ETag:
only then does it HEAD again what the judgment of the chain HEADs. Either way
it HEADs again, just before it stores, the objects above: those the
compaction names, and the one that shows how to store it. It is stored under
the KMS key of the data a read of it judges it by, or, when none of its data
is under one, as its manifest is stored, with that object's algorithm and
Bucket Key setting: not the key the manifest's content records, which
whoever wrote it chose. Where none of the data it names is found under a KMS
key, none found and none named too, and that manifest is under a key that is
none of the operator's: those --kms-key-id names (repeatable, or
comma-separated), the config file's storage.kms_key_id, and the bucket's
default encryption's, prune refuses, exit 1, before it stores anything, in
a dry run too, and names the key: only whoever stored that manifest vouches
for that key, and the compaction and its backup could be read only while
that key's owner let you (#2697). So it refuses, too, to store the backup of
the version's manifest, stored as that manifest is, under a key none of the
compaction's data is under, unless the operator vouches for it. After a
change of key, as when sync --kms-key-id names a new key while
storage.kms_key_id still names the old, prune so refuses a version with no
data of its own, as a deletion-only sync writes, stored under the new key
over data under the old: vouch for the new key with --kms-key-id, or set
storage.kms_key_id to it. It reads
the bucket's default encryption then (s3:GetEncryptionConfiguration), and
resolves an alias with kms:DescribeKey, or, where that fails, by a data
key generated under it (kms:GenerateDataKey, which a store under the key
takes anyway), as sync does; the AWS managed key alias/aws/s3, a bucket's
default with no key named, resolves by kms:DescribeKey alone. A read of the
default that fails other than by S3's refusal, as a throttle past the SDK's
retries, is the run's error, exit 1, and refuses no key, and so is a resolve
of an alias that fails other than by KMS's answer about the key (not found,
access denied, a key state or key store that refuses it, or a request KMS
rejects as invalid), as a throttle, a 5xx, an expired login or a TLS error
does, where no other key vouches. That data is
the compaction's own, under its upload's root, which vouches for the older
versions' data under another key. That key, the key of the data a read
judges the compaction by, is taken only where the base of the chain, the
version it is built from, shows its data under it too, or the operator
vouches for it, as above, or --trust-manifest-key names it: a version
planted over the dataset by anyone who may store an object under the
prefix, with its own data and its manifest under a key of theirs the
operator may use, had the compaction and its backup stored under that key
(#2752). Prune refuses otherwise, exit 1, before it changes anything, in a
dry run too, naming the key, the version and its chain's base. After sync
--kms-key-id names a new key without --force, or moves a dataset into KMS,
the next prune that compacts needs that key named once, by --kms-key-id or
--trust-manifest-key: the compaction is then its chain's base. A compaction with no data of its own under a KMS key, as one of
a version a deletion-only sync wrote, vouches for none, and a read judges
each object by the key it is stored under, so prune refuses one over data
under more than one key, as after a change of key: write a full version
(sync --force) first. The backup of the version's manifest, and an undo of a
compaction, store it as it was stored when prune read it. A prune that can't
tell how to store a compaction, as when the data that shows its key was
stored over since its manifest, or, where the compaction is stored as its
manifest is, that manifest is stored otherwise than when prune read it to
back it up, or can't store it under one key, refuses before it stores
anything, in a dry run too, exit 1. The data a compaction
is judged by is what it names, not what a version superseded. A flag's
effect is per run, and never launders: the compaction of a chain
--trust-plaintext-manifest let a version of through, an older one too, is
stored as that version's manifest was, never under a key of its data, so a
read without the flag refuses it as before; over data under more than one key
too, which prune refuses without the flag. Where that manifest is under the
key, or one of the keys, of the compaction's data, or one that can't be shown
(data stored over, or a HEAD S3 refused), the compaction is stored with
SSE-S3; where S3 reports no encryption for it, or a HEAD fails otherwise,
prune refuses, exit 1, in a dry run too. Where that manifest, or the
version's own, which its backup is stored as, is under a key none of the
data is under, or the key of the data can't be shown, prune refuses as above
unless the operator vouches for that key. Each object a compaction is judged
by is judged by S3's date of it, as a version's own data is: one stored over
since its version's manifest shows no key.

Nor does prune, in a dry run too, delete the data of a version it removes
that no version it keeps builds on, where that data is under a KMS key that a
chain it keeps doesn't show: none of the data of any of its versions is
found under that key (https://github.com/scttfrdmn/cargoship/issues/2657). A full version planted
at the head, naming no files or files outside KMS, is a plaintext manifest a
read can't tell from a genuine one, and took a --keep-last slot, so prune
deleted the data of every version below it. It refuses instead, exit 1,
before it changes anything, naming both versions and both keys. After a
genuine key rotation (sync --force --kms-key-id naming a new key), pass
--trust-manifest-key with the new key's ARN or ID; after a move of the
dataset's data out of KMS, --trust-manifest-key none. The flag is this run's
word alone and stores nothing differently. --kms-key-id, the keys a
compaction may be stored under (#2697), vouches for none of this. A version
a kept version builds on, as after sync --kms-key-id naming a new key
without --force, is judged in that version's chain, as above, and isn't
asked, and data a version it keeps names, which it keeps, refuses nothing.
Data that only another dataset's manifest under the prefix names, which
prune keeps too, is judged as if deleted: prune asks that manifest again only
once it has compacted, by when one stored over meanwhile may name nothing. So
when a dataset shares data with another, as after an earlier prune split one
in two (#1022), and the kept versions show another key, the prune needs
--trust-manifest-key. Each key is the one S3 reports the data stored under:
a HEAD or two of the data prune deletes of each removed version that no
kept version builds on, in each upload root that data is in, whatever its
manifest records, up to 16 at once, which takes s3:GetObject on that data. Where that HEAD fails, for any
reason, as S3 refuses it without s3:GetObject, or the data was stored over
since its manifest, the key the removed version's manifest records is
taken: the failure alone neither refuses the prune nor ends it, and prune
warns on stderr with how many versions it took so. Without s3:GetObject on
the data, the check reads only the manifests' records, which anyone who may
store an object under the prefix can rewrite: grant s3:GetObject on the
data for it to see the data's keys. Where a HEAD fails so of a kept
version's data, which key it is under can't be seen, and the key its
manifest records is its writer's word: prune refuses unless
--trust-manifest-key names that key, or none for one that records none,
in a chain that shows no key and had no other HEAD fail: none vouches for
no chain whose data is found under a key. So a role without s3:GetObject on
a KMS dataset's data needs --trust-manifest-key with the dataset's key on
each prune that removes a version below a full version. A
key a manifest records by an alias, as sync --kms-key-id records one as
typed, is compared by the key the alias points at now, which prune asks of
kms:DescribeKey, once a run, only where it takes a manifest's record, as
above. That permission is optional: without it, the alias matches only itself, and
--trust-manifest-key naming the alias exactly as recorded, alias/<name> or
its alias ARN, vouches for the alias as the manifest records it, not for the key it points at today. A
HEAD of a kept version's data that fails otherwise is the run's error. A
dataset whose data isn't under a KMS key is pruned as before: only Object
Lock or bucket versioning tells a planted version there from a genuine one.

Before it changes anything, in a dry run too, prune checks that every object
the kept versions name, as each will be once compacted, is stored. When one
isn't, it changes nothing, exits 1, and names the version and the objects,
and whether they were missing already (a delete by hand, a lifecycle rule,
or a delete or balance that didn't finish or is still running) or are keys a
compaction would name that the versions don't read, or that one a prune
before v0.54.0 stored names. A dry run that can't list them warns on stderr
instead. Before it deletes anything, prune lists
the versions again, and deletes nothing and exits 1 when a kept version
builds on one it removes, through its manifest as stored then or through
such a backup. It also checks again that every object the kept versions name
is stored, and when one isn't (another command deleted it while prune ran)
deletes nothing, exits 1, and names the version and the objects. Each check
lists each upload the kept versions name objects in, one LIST request per
1,000 objects, and, for an upload with an object not found there, one more
under its legacy location, where a release before v0.44.0 given the prefix
with a trailing slash stored it. The first check doesn't list again the
uploads of the versions prune removes, which it listed for the plan; a dry
run lists those too.

Once its deletes are done, whether each succeeded or not, it lists the
manifests under the prefix again, final and partial, and exits 1 naming each
version or interrupted upload stored, or stored again, since its last check
before the deletes that builds on a version whose manifest it removed, or
reads an object it sent a delete of, with what to do. It exits 1 too, with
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

A version's manifest names what prune deletes, and anyone who may write
under the prefix can store one that names any object of the bucket
(https://github.com/scttfrdmn/cargoship/issues/2662). So prune judges each
object it would delete that is outside the uploads/<id>/ of every version
it removes, that no other manifest here names, and that S3 stores (a HEAD
of it), at the key a manifest names or at another key prune deletes such an
object at, its pre-#1012 twin or its copy under the prefix with its //
collapsed, or, for a chunk in those roots, the key a release before #1637
read it at when that is outside them and the chunk isn't at its key
(https://github.com/scttfrdmn/cargoship/issues/2734). Before it changes
anything, in a dry run too, it refuses, exits 1, and names each one in no
upload's root. A direct upload before v0.31.0 stored each file at
<prefix>/<path>, and a balance --execute of a release from v0.42.0 to
v0.51.1 stored the chunks it made at the key such a release read them at,
under the prefix "uploads" or in a bucket named "uploads", which a planted
manifest places by the prefix and bucket it records
(https://github.com/scttfrdmn/cargoship/issues/2769): once you have checked
that the manifests are genuine, --allow-outside-objects deletes those in no
upload's root with the versions, and names each, in a dry run too. Any
other such object is another upload's, which prune never deletes, flag or
not, and refuses no prune over: it leaves it in place, names it as Not
deleted, in a dry run too, and prunes the rest. That is another upload's
manifest object, or one in the root of an upload whose manifest is stored
there, at any depth under the prefix, as another dataset's at
PREFIX/<sub>/uploads/<id>/ is, or one in any other upload root,
<base>/uploads/<id>/ in any spelling (q/uploads/, the pre-#1012 q//uploads/,
and /q/uploads/ and /q//uploads/, where a release before v0.44.0 stored the
dataset at s3://b//q) and at any depth: it may be the data of a dataset at
<base>, as a version a prune compacted still reads its ancestors' chunks in
their roots once their manifests are gone, and a balanced chunk's prior key
under a prefix that ends in /uploads is in a root of the dataset one level
up. The Not deleted line of such an object names its key and the root it is
in, and gives no command that deletes it: a version that names another
upload's objects may have been planted by anyone who may write under the
prefix, so check who wrote the versions that name one before you remove it
by hand. The prune still exits 0, and says so on stderr too, as a warning
that names the first such object (#2795). Any key with uploads/<segment>/ in it, whatever the segment, is in
such a root, so prune deletes no such object outside the prefix's own
uploads/ trees: a direct upload's file under a source directory named
uploads (<prefix>/web/uploads/logo/x.png), and, under the prefix "uploads",
whose keys are all in the bucket root's uploads/<x>/, a direct upload's
file in any directory and a balance's chunk at the key that release read it
at, so a genuine balance's chunks are listed there too. An object
another manifest names is kept, and the prune goes on. One in the root of an upload that holds no manifest, final or
partial, is a version's a prune removed, which a version that prune
compacted names, and is deleted; it asks that of each such root with a LIST
or two, and again just before it deletes, once it has compacted. Each object
is judged at every key prune would delete it at: one S3 stores at a key in
another upload root, as a balanced chunk's key a release before #1637 read
it at, under a prefix that ends in /uploads, is in a root of the dataset one
level up, is kept as one in that root.

Prune refuses too (exit 1, in a dry run too, and changes nothing) when an
object it would delete is in an upload root nested in the root of a version
it removes, uploads/<id>/ below its uploads/<id>/ (in any spelling: under
/PREFIX/, or under the prefix with its // or . or .. collapsed), or beside
one: under the prefix the upload there was stored under, where a direct
upload before v0.31.0 stored its files, unless that prefix is the version's
own root. The root and that prefix are matched with their // or . or ..
collapsed too, as a direct upload before v0.52.0 stored its files there.
Such a root is marked by what CargoShip writes in an upload's root: an
object directly in it whose name starts with "manifest." (a manifest,
gzipped, encrypted or partial, or a backup), a chunk under one of its
shard- directories, or a file under its files/, as a direct upload stores
before it saves its first manifest (unless the root is in the own files/
of a direct version it removes, and a version's manifest names the file).
Another upload may be stored there, as one whose prefix is inside
the version's root is, and a version planted or rewritten with PutObject
alone can name its objects; a release before v0.56.0 deleted them
(https://github.com/scttfrdmn/cargoship/issues/2935). The refusal names
each such root, the first 10, with the commands that check what it holds.
cargoship list reads only a final manifest, so a root it can't read may
still hold an upload that is still running, or was interrupted; aws s3 ls
--recursive lists the objects there and when each was written, but no
multipart upload that hasn't completed, which aws s3api
list-multipart-uploads lists. If anything is recent, wait before
--allow-nested-uploads, and check again. A version of
a tree that holds such a file itself, as a web
site's uploads/x/manifest.json, is refused too: the refusal names each such
file a pruned version's manifest names, and says how to tell who wrote it
(aws s3api head-object, or CloudTrail). --allow-nested-uploads prunes as
v0.55.0 did, and names each such root once it is done. It reads each
object there named as a manifest is (manifest.*), whatever the name,
first, at the key it listed: one a later release wrote, or sealed as only
a later release seals one, is refused whatever the flags, and the refusal
says to upgrade cargoship; any other it doesn't read whole, marked with
this release's format floor, is refused too, as prune has no
--allow-unreadable, and the refusal names what gets past it: the grant S3
or KMS refused; enabling the KMS key it is encrypted under, or cancelling
its deletion; restoring an archived one; a retry; or, for one it can't
judge (a release's before v0.58.0, which lacks the marker as a later
format may, one of a name it reads none from, over a bound, or that
doesn't decode), the upgrade first, as a later release may have written
it; if the upgraded release can't read it either, then for an interrupted
upload, whose root holds partial manifests and no final one, cargoship
delete of that root with --allow-unreadable, then the prune again, and
otherwise nothing: this release's prune can't go past it, as no cargoship
command of this release gets past a final manifest it can't read (#3226),
nor judges a file such as a web app's uploads/<name>/manifest.json to be
no upload's (#3227), and prune never says to remove an object by hand, as
a version it keeps, or another upload, may read it. The budget entries
of an upload stored there close with what was deleted only in a budget store
here that records them at that location; one in another store, such as
another machine's, stays open until budget reconcile runs with that store.
To tell, prune lists the roots of the versions it removes, one LIST per
1,000 of their objects, and just before it deletes, each such root an
object it deletes is in. A dry run that can't list them says so and goes
on; the prune refuses then, whatever its flags, --allow-nested-uploads
included: the refusal names the s3:ListBucket on that root S3 refused, or
says to retry once S3 lists it.

Prune also deletes the chunks a balance of a version it removes wrote under
that version's root (shard-N/chunk-rebalance-M) that no manifest names: those
there when it plans, which a dry run and the prompt count, and, listed again
once its deletes are done, those a balance stored while it ran, under each
version whose manifest that listing no longer shows, whatever happened to its
other deletes. Under a version whose manifest is still there, it names them
in a warning and leaves them: that manifest may name them, and a prune run
again deletes them with the version. Each listing is one LIST request per
1,000 objects of each version it removes.

An interrupted upload (one with a partial manifest only) that builds on a
version prune would remove, or names an object it would delete, stops the
prune, in a dry run too: resume it, or delete it, first. So does one whose
partial manifest can't be read; the refusal names the delete that removes it,
unless a later release wrote one of them: the way on from that one is to
upgrade cargoship, and delete refuses while it is there.

A dataset with a version whose manifest records a prefix with a leading
slash, as a release before v0.44.0 recorded one for s3://BUCKET//PREFIX and
create upload before v0.45.0 for --prefix /PREFIX, is refused, in a dry run
too, and nothing is deleted, when objects of that version are under
/PREFIX/uploads/<id>/ or the listing there fails
(https://github.com/scttfrdmn/cargoship/issues/2132). So is one whose PREFIX
has a // or a . or .. segment while objects are under that prefix with them
collapsed, where such a release stored a direct upload's files
(/X/Y/uploads/<id>/ for /X//Y, and /uploads/<id>/ for /X/..). To prune such
a dataset, move each such version's objects to the same keys under
PREFIX/uploads/<id>/, or delete the version with cargoship delete (dry run
first): newest first, once a full version builds on none of them, which the
next sync or upload --incremental of the dataset stores in place of a version
built on them (https://github.com/scttfrdmn/cargoship/issues/2594).

When a budget store exists, what S3 confirms it deleted closes the pruned
versions' entries in the accrual ledger, and those of the versions an earlier
prune deleted whose objects it deletes, booking the rest of a storage class's
minimum storage duration for data deleted before it ends. A version whose
objects a kept version still names stays open on what is left, by a listing
made after the prune. If that early deletion takes or keeps a cost budget
over its limit, prune warns; it doesn't refuse.

WARNING: deletion is IRREVERSIBLE. Use --dry-run to preview. A dataset that
holds any version with an encrypted manifest (--encrypt-manifest) isn't
supported, whatever --keep-last would keep; 'dataset versions' marks those
versions in its MANIFEST column. Nor is compacting a mixed chain: one
whose versions, from the kept version back to its full version, were partly
stored as direct uploads and partly packed into chunks
(https://github.com/scttfrdmn/cargoship/issues/1269). A full version's mode
follows the whole source tree's file count and size, unless upload's
--direct-upload, --force-direct-upload, --direct-upload=false or
--direct-upload-threshold-mb 0 chooses it. A flag that only shapes chunks
(--shard-count, --shard-strategy, a --compression-level other than 0,
--enable-dedup, --frame-size) packs a small tree into chunks too: in upload
since v0.51.0, and in a full version of sync or ghostship run since v0.52.0.
Since v0.52.0 an incremental of upload, sync or ghostship run keeps its
dataset's mode, so a dataset's mode changes only at a full version, except that
a file over 5 GiB, which no single object holds, packs an incremental of a
direct dataset into chunks, and upload's four flags above choose an
incremental's mode outright too. Such a prune is refused. A kept range that
starts at a full version compacts nothing, so it prunes whatever mode the older
versions were stored in. A plain upload starts a dataset of its own, so it is
no full version of an upload --incremental chain's dataset. sync --force of the
same directory to the same destination writes one, and since v0.54.0 so does
upload --incremental in place of a version built on a chain with a version held
rooted (https://github.com/scttfrdmn/cargoship/issues/2141).

A kept version whose chain's versions were uploaded from different source
directories (an upload --incremental --prev-manifest of a parent from another
directory) isn't compacted, so the prune is refused, in a dry run too: the
compacted manifest would merge both into one, with one root. Restore refuses
such a chain, and --allow-mixed-roots compacts it anyway; readers still name
the files outside the root it records, and restore refuses it without the
same flag.

A file that a pruned version holds and no kept version does leaves the backup
with the prune, which names each one, in a dry run too: a file a version
recorded deleted (sync --track-deletes), or one a full version left out. When
every kept version records that its sync doesn't track deletes, the dataset
promises that a file deleted from the source stays in the backup, so a prune
that drops a file no version recorded deleted is refused, in a dry run too;
--allow-dropping-files prunes it anyway. A version written before v0.52.0
records neither, so it only warns. Since v0.54.0 upload --incremental records
it too, for the full version it stores in place of a chain with a version held
rooted, and for a version built on one that records it, so such a dataset is
held to the same promise; one built on any other records neither, as before.`
