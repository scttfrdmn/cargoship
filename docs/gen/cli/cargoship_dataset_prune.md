## cargoship dataset prune

Delete old versions of a dataset, keeping the newest N (garbage collection)

### Synopsis

Reclaim storage by deleting old versions of a dataset, keeping the newest N.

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
--trust-manifest-key naming the alias exactly as recorded, alias/&lt;name&gt; or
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
object it would delete that is outside the uploads/&lt;id&gt;/ of every version
it removes, that no other manifest here names, and that S3 stores (a HEAD
of it), at the key a manifest names or at another key prune deletes such an
object at, its pre-#1012 twin or its copy under the prefix with its //
collapsed, or, for a chunk in those roots, the key a release before #1637
read it at when that is outside them and the chunk isn't at its key
(https://github.com/scttfrdmn/cargoship/issues/2734). Before it changes
anything, in a dry run too, it refuses, exits 1, and names each one in no
upload's root. A direct upload before v0.31.0 stored each file at
&lt;prefix&gt;/&lt;path&gt;, and a balance --execute of a release from v0.42.0 to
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
PREFIX/&lt;sub&gt;/uploads/&lt;id&gt;/ is, or one in any other upload root,
&lt;base&gt;/uploads/&lt;id&gt;/ in any spelling (q/uploads/, the pre-#1012 q//uploads/,
and /q/uploads/ and /q//uploads/, where a release before v0.44.0 stored the
dataset at s3://b//q) and at any depth: it may be the data of a dataset at
&lt;base&gt;, as a version a prune compacted still reads its ancestors' chunks in
their roots once their manifests are gone, and a balanced chunk's prior key
under a prefix that ends in /uploads is in a root of the dataset one level
up. The Not deleted line of such an object names its key and the root it is
in, and gives no command that deletes it: a version that names another
upload's objects may have been planted by anyone who may write under the
prefix, so check who wrote the versions that name one before you remove it
by hand. The prune still exits 0, and says so on stderr too, as a warning
that names the first such object (#2795). Any key with uploads/&lt;segment&gt;/ in it, whatever the segment, is in
such a root, so prune deletes no such object outside the prefix's own
uploads/ trees: a direct upload's file under a source directory named
uploads (&lt;prefix&gt;/web/uploads/logo/x.png), and, under the prefix "uploads",
whose keys are all in the bucket root's uploads/&lt;x&gt;/, a direct upload's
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
it removes, uploads/&lt;id&gt;/ below its uploads/&lt;id&gt;/ (in any spelling: under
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
nor judges a file such as a web app's uploads/&lt;name&gt;/manifest.json to be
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
/PREFIX/uploads/&lt;id&gt;/ or the listing there fails
(https://github.com/scttfrdmn/cargoship/issues/2132). So is one whose PREFIX
has a // or a . or .. segment while objects are under that prefix with them
collapsed, where such a release stored a direct upload's files
(/X/Y/uploads/&lt;id&gt;/ for /X//Y, and /uploads/&lt;id&gt;/ for /X/..). To prune such
a dataset, move each such version's objects to the same keys under
PREFIX/uploads/&lt;id&gt;/, or delete the version with cargoship delete (dry run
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
held to the same promise; one built on any other records neither, as before.

```
cargoship dataset prune S3_URL --dataset-id ID --keep-last N [flags]
```

### Options

```
      --accept-unresolved                       Prune though a version it removes or compacts holds files a balance before v0.52.0 moved whose order can't be told (ORDER UNKNOWN), accepting them as they are: a compaction that merges them records them as unresolved, and verify --deep keeps reporting them. It accepts MISBALANCED and UNRESOLVED files only in a copy, which balance --repair refuses; balance --repair repairs or accepts them in any other version
      --allow-dropping-files                    Prune a dataset whose kept versions don't track deletes even though files that only the pruned versions hold leave the backup
      --allow-mixed-roots                       Compact a kept version whose chain's versions were uploaded from different source directories into one manifest (restore then refuses it, and readers warn, without the same flag)
      --allow-nested-uploads                    Delete the versions though some of what it deletes is in, or beside, an upload root nested in its own, uploads/<id>/ below it, that holds what CargoShip writes in an upload's root (a manifest, a chunk or a file under files/ (unless a manifest it read names it, in its own files/)), which it otherwise refuses: another upload may be stored there. It deletes them as releases before v0.56.0 did and names each such root once it is done. It reads each manifest there first: one a later release wrote is refused whatever the flags (#3166), and one it can't read is refused too. A root it can't list is refused whatever the flags. The budget entries of an upload stored there close only in a budget store here that records them at that location; budget reconcile closes the others
      --allow-outside-objects                   Also delete the objects the pruned versions' manifests name outside their own uploads/<id>/, at their keys or at the keys a release before #1637 read their chunks at, which prune otherwise refuses: the files of a direct upload before v0.31.0, at PREFIX/<path>, and the chunks a balance --execute from v0.42.0 to v0.51.1 made in a bucket named "uploads". Check the manifests are genuine first: a planted one can name any object of the bucket. Never deletes one in any upload's root, <base>/uploads/<id>/ in any spelling and at any depth, nor an upload's manifest: those are left in place and listed as Not deleted, with their roots, with or without it, and refuse no prune, as is any whose key has uploads/<segment>/ in it: a direct upload's file under a source directory named uploads, and under the prefix "uploads" a balance's chunk. Each may be another dataset's: check who wrote the versions that name one before you remove it by hand
      --dataset-id string                       Dataset ID to prune (from 'cargoship dataset list')
      --dry-run                                 Preview what would be pruned without deleting
      --force                                   Skip the confirmation prompt
  -h, --help                                    help for prune
      --keep-last int                           Keep the newest N versions; delete older ones (required, >= 1)
      --kms-key-id strings                      A KMS key (ID, ARN or alias) the dataset's writers store it under, as sync's --kms-key-id names it; repeatable, or comma-separated, and added to the config file's storage.kms_key_id. Prune stores a compaction as before. Where none of the data it names is under a KMS key, it stores it under the key its manifest is stored under only when that is one of these keys or the bucket's default encryption's, and refuses otherwise, as it refuses the backup of a manifest under a key none of the data is under (#2697). Where its chain's base doesn't show the key of the data it is judged by, it stores it under that key only when that is one of these keys, the bucket's default encryption's or one --trust-manifest-key names, and refuses otherwise (#2752). After a change of key, name the new key here once, or set storage.kms_key_id to it
  -r, --region string                           AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --trust-manifest-key key-arn|alias|none   Prune though the versions it keeps show their data under this KMS key (a key ARN or key ID, or an alias, alias/<name> or its alias ARN, exactly as a manifest records it, which vouches for the alias as recorded, not for the key it points at today; repeatable, or a comma list), or with none under no KMS key, while data it deletes is under another, as after a key rotation or a move out of KMS, or record it so where S3 refuses a HEAD of their data; without it such a prune is refused, as a version planted at the head may have taken the dataset's place (#2657). A key it names also lets a compaction be stored under it where its chain's base doesn't show it, as after sync --kms-key-id named a new key without --force (#2752). It vouches for this run alone, and stores nothing differently
      --trust-plaintext-manifest                Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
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

