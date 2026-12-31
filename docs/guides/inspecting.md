# Listing & inspecting uploads

CargoShip can tell you everything about an upload without downloading a single
chunk — it reads the manifest instead, which is small next to the data (it grows
with the number of files). `cargoship info` prints upload-level metadata and
statistics, `cargoship list` enumerates the files inside an upload,
`cargoship dataset` shows the uploads and versions under a prefix, and
`cargoship balance` analyzes how evenly chunks are spread across shards. Full flag
lists live in the [command reference](/reference/commands/inspect).

```bash
cargoship info   s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
cargoship list   s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
cargoship balance s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

## info — upload metadata & statistics

`cargoship info` downloads the manifest and prints identification, storage
location, dataset statistics, compression settings, and shard distribution:

```bash
cargoship info s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

```
📦 Upload Information
   Upload ID:        20261203-9f3a6c2e1b0d4f57
   Created:          2026-12-03T09:14:03-08:00 (6 hours ago)
   Completed:        2026-12-03T09:31:40-08:00 (took 17m37s)
   Source:           /data/genomics
   Hostname:         seq-server-2
   Manifest Version: 2.3
   Manifest Form:    plaintext (not authenticated), s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57/manifest.json.gz
   Format Features:  versioning, frames

📍 Storage Location
   Bucket:           my-bucket
   Prefix:           archives
   Region:           us-west-2

📊 Dataset Statistics
   Total Files:      9914 files
   Total Size:       48.2 GB (uncompressed)
   Compressed Size:  17.9 GB (37.1% of original)
   Space Saved:      30.3 GB (62.9% reduction)

🎯 Shard Distribution
   Total Shards:     10
   Total Chunks:     186 (18.6 chunks/shard avg)
```

(Abridged; `info` also prints compression settings and storage-efficiency
figures.) The compression level is the one most chunks were compressed at, since
content-aware selection picks a level per chunk. For an upload made before
v0.51.0 it shows `not recorded`, and the share of original is worked out from the
chunk sizes: those manifests recorded placeholders (level 3, 100%) instead of
what the upload achieved. `Manifest Form` says whether the manifest was plaintext or envelope
encrypted. `Format Features` lists the
[format features](/reference/format/#format-features) the manifest uses; a
release that doesn't know one the manifest requires refuses to read it. A [direct upload](/intro/how-it-works#small-uploads-direct-mode) shows
`Storage: direct (one object per file)` and its stored size and object count
instead of the compression and shard figures.

You can address the upload with an S3 URL (shown above) or with flags for
backward compatibility:

```bash
cargoship info --bucket my-bucket --prefix archives --upload-id 20261203-9f3a6c2e1b0d4f57
```

- `--verbose` adds per-shard statistics (chunk counts, per-shard sizes,
  compression) — handy before a `--shard-ids` download.
- `--json` emits the manifest as JSON for scripting.
- `-r`/`--region` selects the region (default: `AWS_REGION` or the profile, else the bucket's region; [how the region is chosen](/start/aws-setup#region)).

## list — enumerate files

`cargoship list` shows the files in an upload. Name the upload by its S3 URL, as
`upload` prints it, or with `--bucket`/`-b`, `--prefix`/`-p` and `--upload-id`/`-u`:

```bash
# Everything in the upload
cargoship list s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57

# The same upload, named with flags
cargoship list --bucket my-bucket --prefix archives --upload-id 20261203-9f3a6c2e1b0d4f57

# Only files matching a glob
cargoship list s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 --pattern "*.csv"

# Full detail (chunk & shard placement)
cargoship list s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 --verbose
```

`list` prints each file's path as the manifest records it, which is the absolute
path at upload time. `--pattern` is a shell glob matched against the path
relative to the uploaded directory, that full path, or the file's name: `"*.csv"`
matches by name, and `"run1/*"` matches the files in `run1/` (since v0.51.0;
before, a directory needed the full path). `--verbose` adds chunk and shard placement for
each file, which pairs well with selective [downloads](/guides/downloading).

## Datasets and versions

Every `upload` starts a **dataset**; each `sync` (or `upload --incremental`) of the
same source adds a **version** to it. The `dataset` commands read the manifests
under a prefix:

```bash
# Every dataset under the prefix, with its version count
cargoship dataset list s3://my-bucket/archives

# One dataset's versions, newest first, with each version's upload ID
cargoship dataset versions s3://my-bucket/archives --dataset-id 20261203-9f3a6c2e1b0d4f57

# What changed between two versions (numbers, or dates)
cargoship dataset diff s3://my-bucket/archives --dataset-id 20261203-9f3a6c2e1b0d4f57 --from 2 --to 3
```

```
Dataset 20261203-9f3a6c2e1b0d4f57 — 2 version(s):
VER    UPLOAD ID                    TYPE          FILES       SIZE  CREATED           MANIFEST
v2     20261204-5118bfdd0c2e7a41    incremental       1        4 B  now               plain
v1     20261203-9f3a6c2e1b0d4f57    full              4       37 B  1 day ago         encrypted
```

The dataset ID is the upload ID of its first version. A plain upload is a dataset
with one version, so `dataset list` is also the way to find an upload whose ID you
didn't note. In `dataset versions`, each version's `FILES` and `SIZE` count what
that version uploaded, not the whole dataset. In `dataset list` they are the
whole dataset, every version merged (since v0.47.0; they used to be the newest
version's own counts).

`dataset diff` compares a file both versions hold by its SHA-256 when both record
one, and otherwise by its size, then by its MD5 when both record that. Since
v0.56.0 ([#2887](https://github.com/scttfrdmn/cargoship/issues/2887)), when the
two can't be compared by either hash, as when a version comes from
`sync --no-file-checksums` or from before v0.38.0, a file of the same size is
modified, unverified, when the versions
name another stored object for it or another modification time. It was stored
again, and its bytes may differ: the line reads
`~ PATH (unverified: stored again at the same size, …)`, the summary counts it
(`~2 modified (1 unverified)`), and `--json` lists it in `modified` and in
`modified_unverified`. Before, it counted as unchanged.

Since v0.52.0, `dataset versions` has a `MANIFEST` column, and its `--json` the
`manifest_encrypted` and `readable` fields
([#1937](https://github.com/scttfrdmn/cargoship/issues/1937)). They say which
versions have an encrypted manifest (`--encrypt-manifest`), which
`dataset prune` refuses a dataset for. Since v0.54.0 a manifest stored
encrypted is marked `encrypted`, and prune refuses it, even when its content
doesn't record manifest encryption
([#2452](https://github.com/scttfrdmn/cargoship/issues/2452)): CargoShip
records that in every manifest it encrypts, so another writer stored that one.
Prune refuses such a version as possible tampering, not as an encrypted
dataset: find out who wrote it before you act on the dataset
([#2463](https://github.com/scttfrdmn/cargoship/issues/2463)).
Only its own manifest names a version's
dataset, so without `kms:Decrypt` on the key of an encrypted one, the command
can't tell which dataset it belongs to. It lists such a version, as
`encrypted, unreadable` (`"readable": false`), only when its dataset is known
without it: the dataset's first version, whose upload ID is the dataset ID, or
one that a version it read builds on. Its version, type, files, size and time
are then unknown, shown as `—` (zero or empty in `--json`), and a warning on
stderr names it with its error. Another warning names each of the other
encrypted manifests under the prefix that it couldn't decrypt, since any of
them could be a version of the dataset. Only a denial counts: S3 denying the
manifest's GET, or KMS denying the Decrypt of its data key. An encrypted
manifest that can't be read for any other reason (a throttle, a KMS error, or
an `InvalidCiphertextException` from its binding to its upload, which a
manifest copied from another upload fails) isn't listed, and the warning for
manifests that couldn't be read names it with its error. A key policy that
allows `kms:Decrypt` only for a given encryption context also denies a
manifest that isn't this upload's, so there a substitution reads as a denial,
and the version is listed as `encrypted, unreadable`. The warning that names
it still gives KMS's error.

`list` and `info` on an incremental version's upload show the whole dataset as of
that version, as `restore` and `download` do (since v0.51.0; they used to show
only the files that version uploaded). `info` also prints what the version stored
itself, and `list --json` adds it as `version_files` and `version_bytes`.

When a dataset's files don't share one source root (a chain uploaded from more
than one directory, see
[Restoring](/guides/restoring#restoring-a-dataset-version)), `list` and `info`
warn, and since v0.52.0 `list --json` and `info --json` say so on stderr and
in a `mixed_source_roots` field
([#1827](https://github.com/scttfrdmn/cargoship/issues/1827)). It holds `roots`,
each root with the `upload_ids` of the versions that record it, newest first;
or, for a compacted chain, `outside_root`: the root the manifest records, how
many `files` aren't under it, and the `first` of them. `info --json` adds the
field after the manifest's own members. The field is left out when the files
share one root. When `info --json` can't resolve the version's chain, it still
prints the version's manifest, says why on stderr, and adds
`"mixed_source_roots_unknown": true` in place of the field.

To restore a version, see
[Restoring a dataset version](/guides/restoring#restoring-a-dataset-version). To
reclaim space, `dataset prune` deletes old versions while keeping every object a
kept version still needs:

```bash
cargoship dataset prune s3://my-bucket/archives --dataset-id 20261203-9f3a6c2e1b0d4f57 \
  --keep-last 5 --dry-run
```

`prune` refuses to compact a chain that mixes direct and chunked versions, and
datasets with encrypted manifests; see [Incremental sync](/guides/sync#tracking-deletions).

Since v0.55.0 prune refuses, in a dry run too and with nothing changed, what
someone who may write under the prefix could have planted. Each refusal names
the version, and what to pass once you know it is genuine:

- **A version a read refuses.** Prune judges each version it keeps, and the
  versions each builds on, as `restore` does, before it plans
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). For a
  plaintext manifest stored outside its data's KMS key, as after a copy of the
  dataset that didn't keep its objects under the key, find out where it came
  from ([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted))
  before you pass `--trust-plaintext-manifest`.
- **A change of KMS key.** Two refusals, each naming the kept version's
  upload ID, the key and the flag that vouches for it:
  - A prune that would delete data under a key the versions it keeps don't
    show, as after `sync --force --kms-key-id NEW`, is refused until
    `--trust-manifest-key NEW` (the new key's ARN or ID), or
    `--trust-manifest-key none` after a full version out of KMS
    ([#2657](https://github.com/scttfrdmn/cargoship/issues/2657)).
    `--kms-key-id` vouches for none of this.
  - A prune that would store a compaction under a key its chain's base
    doesn't show, as after `sync --kms-key-id NEW` without `--force`, or a
    move into KMS, is refused until `--kms-key-id NEW` or
    `--trust-manifest-key NEW` names it, once
    ([#2752](https://github.com/scttfrdmn/cargoship/issues/2752)). For a
    version with no data of its own under the new key, as a deletion-only
    sync writes, only `--kms-key-id NEW` does
    ([#2697](https://github.com/scttfrdmn/cargoship/issues/2697)). Neither
    refuses where `storage.kms_key_id` or the bucket's default encryption
    already names the new key.

  Vouch only for a change you made: check with `dataset versions`, or your
  sync's log, that the upload ID it names is one your own sync wrote, at that
  time. If it isn't, find out who stored that version before you prune, by
  CloudTrail data events
  ([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).
- **Objects outside the versions' roots.** Prune refuses to delete an object a
  manifest names in no upload root until `--allow-outside-objects`, and,
  but with `--allow-nested-uploads` (below), never deletes another upload's
  objects: it lists them as `Not deleted`
  ([#2662](https://github.com/scttfrdmn/cargoship/issues/2662)). A direct
  upload before v0.31.0 stored its files that way. Pass the flag once you have
  checked who wrote the manifests of the versions it removes, by CloudTrail data
  events against your own record of the uploads
  ([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).

Since v0.56.0 prune also refuses, in a dry run too and with nothing changed,
while an object it would delete is in, or beside, an upload root nested in
the root of a version it removes (`uploads/<id>/…/uploads/<other>/`) that
holds an object named like a manifest, a chunk under `shard-N/`, or a file
under `files/`, as a direct upload stores before its first manifest
([#2935](https://github.com/scttfrdmn/cargoship/issues/2935)). Another upload
or dataset may be stored there, and a version planted or rewritten with
`s3:PutObject` alone can name its objects. The refusal names each root, the
first 10, with the commands that check what it holds. `cargoship list` reads
only a final manifest, so a root it can't read may still hold an upload that
is running or was interrupted; `aws s3 ls --recursive` lists the objects there
and when each was written, and `aws s3api list-multipart-uploads` the
multipart uploads it doesn't show. If anything there is recent, wait and check
again. Pass `--allow-nested-uploads` only once nothing there is wanted: it
prunes as v0.55.0 did, and names each root
([Upgrading](/start/upgrading#v0-56-0-delete-prune-balance-and-scuttle)).

A prune that compacts also HEADs the data the compaction names, to store the
compaction as that data is stored, so its role needs `s3:GetObject` on the
data, not only on the manifests. See
[Upgrading](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle) for
every case.

Since v0.57.0, a prune that removes the version a kept version continues, and
doesn't compact the kept one, stores the kept one's manifest again when a read
by date (`--as-of`) would count it from an earlier time without that version: a
full version (`sync --force`) recorded by a writer whose clock was behind
counts from the version it replaced. The manifest records that time as
`not_before`, and nothing else changes: prune sets that field in the JSON as
stored and keeps every other byte, a field a later release recorded included
([#3005](https://github.com/scttfrdmn/cargoship/issues/3005)). The plan prints a
`Stamp:` line for each, in a dry run too. A version prune compacts, and that
another prune compacted meanwhile, is stored again the same way when it would
count from an earlier time. The write is on condition that the manifest is
still the one prune read (`If-Match`), and is stored as that manifest is, so
the role needs `s3:PutObject` on it. Object Lock doesn't stop it, as it doesn't
stop a compaction: a legal hold or retention keeps the stored version of the
manifest as it is, and the write stores a new one. Prune refuses before it
writes anything, in a dry run too, when that manifest isn't the one it listed,
or is at the key a release before v0.44.0 used. When the write itself fails, it
stops before any delete. Each refusal names a `--keep-last` that keeps the
version the kept one continues, so the kept one needs no such write.

Since v0.52.0, the compaction reads the version and the versions it builds on
again, and stores the self-contained manifest only if the version's manifest is
still the one it read (`If-Match` on the ETag it read). Once that is stored, it
checks the versions it builds on again. When another command rewrote one of
them meanwhile, such as a `balance` that stored its rebalanced manifest and
deleted the chunks it vacated, the compaction isn't stored, or is undone, and
its `.pre-compact.bak` is removed. Once an undo is stored, the versions are
checked once more. When one was removed meanwhile, the compaction is the only
manifest that names what that version stored: when every object it names is
stored, prune stores it again, on condition that the undo is still there, and
the version restores. Otherwise the error names the version, says a restore
can't get past it, and why the compaction isn't stored again, and the backup
is kept. When another
command removed one before the check, such as a `delete`, or a `prune` of a
release before v0.52.0, the compaction stands: it is then the only manifest
that names what that version stored, and the error says whether every object
it names is still stored. When the check fails (S3 refuses it, or the
compacted manifest can't be read back), the compaction and its
`.pre-compact.bak` are both kept, and the error names the backup to store as
the version's manifest again if a version was rewritten meanwhile. It says to
check first that the manifest there is still the compaction, whose ETag it
gives, with the `aws s3api head-object` command to read it, or, when S3 gave
the compaction's write no ETag, its SHA-256: another command, such as a
`balance` of the version, may have stored its manifest there since, and the
backup would replace it. Before v0.52.0 it said to store the backup again
without that check. Each way prune deletes nothing and exits `1`, saying to
run it again. Before, it stored
a manifest that named the chunks the balance had deleted, so the version's
files no longer restored, and it said the version was compacted.

Since v0.54.0, each manifest the compaction reads must also be the one prune
listed and checked, at the same key and with the same ETag, before it writes
anything ([#2470](https://github.com/scttfrdmn/cargoship/issues/2470)). When
another command rewrote one in between, the version isn't compacted, prune
deletes nothing and exits `1`, and the error names the version that changed and
says to run prune again. Two examples are a `balance --execute` that re-keyed a
file prune's check of balanced files had accepted, and one that moved the
manifest of a version a release before v0.44.0 stored at `<prefix>//uploads/`
to the normalized key. In a dataset with more than one branch, a branch prune
compacted before the refusal keeps its compaction and its `.pre-compact.bak`,
and the versions it no longer needs are still stored: the next prune compacts
the other branch and deletes them.

Since v0.52.0 the compaction also checks, in each version it merges, as stored,
the files a balance of a release from v0.31.0 to v0.51.1 moved
([#1940](https://github.com/scttfrdmn/cargoship/issues/1940)). It judges them
as [`verify --deep`](/guides/verifying#files-an-old-balance-moved) does, by
when each was balanced against its version's compaction and by its chunk's
mark, but reads no chunk's data. When each such file the self-contained
manifest keeps is cleared, or is in a version already marked checked, prune
marks the manifest checked (`rebalance_check`), so `verify --deep` doesn't
check those files again. Otherwise the manifest isn't marked, and `verify
--deep` checks them, as before. The check costs requests only for a version
with such files: two HEADs, and a GET of each one stored, of the
`.pre-compact.bak` beside each upload such a file's chunk is under (none for an
incremental version that names only its own chunks), and a HEAD of each such
chunk the order doesn't clear. A check that can't run, such as one S3 denies a
HEAD, warns on stderr, and the compaction goes on, unmarked.

The compaction is stored at `<prefix>/uploads/<id>/`, with its
`.pre-compact.bak` beside it. A version that a release before v0.44.0 stored
at the legacy `<prefix>//uploads/<id>/`, for a prefix given with a trailing
slash, has its manifest there removed once the compaction is stored, as
`balance --execute` removes it, so the version keeps one manifest. Both
commands store a version's manifest at the normalized key, on condition that
the manifest there is still the one they read, so of a prune and a balance
that read the same manifest of one version, the one whose write lands second
fails, and stores nothing. A balance may also read the compaction itself and
store its manifest over it while prune removes the legacy original. Prune
stores the compaction again when that removal took it too, as on a store
that keeps both keys in one file, but only while the compaction is still
there, so the balance's manifest stands. Prune then deletes nothing, keeps
the `.pre-compact.bak`, and exits `1`. The error says not to store the backup
over the balance's manifest, to check the version with `verify --deep`, and,
if that fails, not to prune the dataset or delete the version until it is
repaired ([#1940](https://github.com/scttfrdmn/cargoship/issues/1940)). It
says the same when storing the compaction again fails for another reason, as
what is there then can't be told. A balance does the same with its own
manifest: it stores it again after removing the legacy original only while
it is still there, so of two balances of one such upload, the second's
manifest stands, and the first keeps the chunks it vacated and exits `1`.
Nothing names those chunks then, so it lists them, to delete once `verify
--deep` passes on the upload; it says so too when another command, such as
delete, removed the manifest meanwhile.
Before v0.52.0 the legacy original stayed, with the backup beside it.
Readers read the compacted manifest, which they look for first, and prune reads
a backup beside either key.

Once its check finds the compaction good, or standing, the compaction records
that on its `.pre-compact.bak`, as the user metadata
`cargoship-compaction: checked`. Until then, the prune that made the backup may
still undo the compaction, which builds the version on the versions the backup
builds on again. When the check fails, or the undo does, the backup may be the
only manifest of the version as it was. The error says to store it again once
the manifest at its key is checked to be still the compaction, and not to when
another command has stored its manifest there, or removed the version: that
command may have deleted objects the backup names. Before v0.52.0 a failed
undo said to store the backup whatever was there. So a version whose backup
doesn't record its check builds on those versions too. Another prune keeps
them, and prints a `⚠️ Keep: version …` line on stderr that names the backup
and its LastModified, which is when its compaction began.
It prunes whatever else it would, says `Nothing to prune` when nothing else is
left, and exits `1`, in a dry run too. A backup a release before v0.52.0 made
records nothing, so it counts as one whose compaction may still be undone.
Since v0.55.0 prune reads those backups before it plans
([#2802](https://github.com/scttfrdmn/cargoship/issues/2802)). Before, a plan
made without them could refuse a compaction that keeping them makes needless,
such as that of a version whose parent they keep, in a chain that mixes direct
and chunked versions, and the backups were never read. A `delete` refused for
the files only its version holds names the `dataset prune` that removes the
version alone only when no such backup builds on it: that prune would keep it.

Prune reads the HEAD of the backup beside each self-contained kept version, at
both keys its manifest may have, and its GET only when the HEAD records no
check. A backup that a lifecycle rule moved to an archive storage class
(GLACIER, DEEP_ARCHIVE, or an Intelligent-Tiering archive tier) can't be read
until it is restored. When such a backup records no check, prune stops with an
error that says to restore it, and once it is restored, to record on it that
its compaction is checked and keep it, as the version's manifest is a
compaction (the rule below). Restored alone, it still records no check, and
every prune keeps the versions it builds on and exits `1`. Before v0.55.0 it
also said to copy it elsewhere and delete it, which loses what tells
`balance` that the version is a compaction.

The backup is stored only where there is none (`If-None-Match` on its copy),
and records which compaction stored it, so a prune removes only a backup it
stored. A prune that finds a backup beside a version it compacts doesn't
compact that version, deletes nothing, and exits `1`: another prune is
compacting it, or a backup was left. The version's manifest still builds on
the version before it, so if no prune is running, the error says to delete
the backup, by the rule below. Before v0.52.0 it stored its own backup over
that one. When the version changes while prune stores its backup, prune
removes the backup it stored, and exits `1`, saying to run it again.

A prune leaves such a backup while it runs. It leaves it for good when it is
interrupted, when it can't check its compaction or record that it did, or when
it can't undo the compaction; in each case that prune says so. If no prune is
running (compare the backup's LastModified with when the last one ran), the
version's manifest was a compaction when prune read it, so record on the backup
that its compaction is checked, as prune does once its check passes, and keep
it where it is; the warning gives the `aws s3api copy-object` that sets
`cargoship-compaction: checked` on it, and the check that the manifest is
still the one prune read. Then run prune again. Before it
deletes anything, that run checks that every object the kept versions name is
stored. If it finds an object the compacted version names missing, the
compaction named an object that another command deleted, such as a `balance` of
a version it merged. Store the backup at the key the warning names, where the
version's manifest is read from, and the version is as it was before the
compaction. Its manifest is then a copy of the backup, so delete the backup: a
prune doesn't compact a version with a backup beside it. A version another
prune compacted while this one ran isn't compacted again.

**What to do with a `.pre-compact.bak`: one rule.** It depends on the version's
manifest, which every message names. A compaction records no
`previous_manifest_id` (and, from v0.55.0, a `compaction` record). A backup
beside a compaction marks it: record on it that its compaction is checked, and
keep it. A backup beside a manifest that builds on the version before it marks
nothing: delete it. That is a prune that stopped after storing the backup and
before storing the compaction, or a backup stored over its compaction, which
undoes it. While it is there, no prune compacts the version, and a writer that
can't read its manifests takes the version for compacted. Act only once no
prune is running, as one leaves its backup there while it compacts.

Prune says what the manifest was when it read it, or that it may be the
compaction prune sent, and gives the check that the manifest is still that
object, as it may have changed by the time you act: its ETag, which

```bash
aws s3api head-object --bucket BUCKET --key PREFIX/uploads/ID/manifest.json.gz --query ETag --output text
```

prints, compared with the value the message names, such as `"0123abcd"`, in
S3's quotes, or the same value without them, on a store that gives ETags
without quotes. Prune names it in that form whatever form it read the ETag in:
a store's listing may give it without the quotes its HEAD gives. For a
compaction the store gave no ETag for, it is the manifest's SHA-256: a download
to a file, and the platform's hash of it (`shasum -a 256` on Unix,
`Get-FileHash -Algorithm SHA256` in PowerShell). If it matches, take its
branch. If it doesn't, the manifest changed since: neither mark the backup nor delete it,
and run prune again, which reads the manifest again, and names the backup, with
what to do with it where the backup stops what that prune does. So too if the check can't be made (S3 refuses the read, or
the key is gone), or where prune couldn't tell. Where the store gave no ETag
for the manifest prune read, nothing tells that it is still that object, and
the message takes no branch.

Every prune, and its dry run, names each `.pre-compact.bak` its listing finds
beside a version it keeps, in an `ℹ️` note on stderr: the backup's key, the
version it is beside, and the ETag of the version's manifest prune read, or
that S3 gave none. That is one beside a version that builds on the version
before it, which it doesn't compact, and one beside a compaction that records
no check, whether or not it keeps a version the prune would remove. Of one
beside a compaction, at either key below, the note says that while it records
no check, a prune keeps the versions it builds on, and one that would remove
such a version says so.

The listing finds a backup at two keys. A prune stores its own at
`PREFIX/uploads/ID/manifest.json.gz.pre-compact.bak`, beside the version it
compacts, and stops on one already there. So of a backup at that key beside a
version that builds on its parent, the note says that a prune that compacts the
version stops on the backup, and says then what to do with it. The listing
also walks `PREFIX//uploads/`, where releases before
[#1012](https://github.com/scttfrdmn/cargoship/issues/1012) stored an upload's
manifests. A backup there stops no compaction: a prune that compacts the
version stores its own backup at the other key, and goes ahead. Its note names
it, and says no more of it.

A note asks for no write, and doesn't change the exit code. It comes before
prune has checked the versions it keeps, and a backup at the key a prune stores
its own at may be one a prune running meanwhile has just stored. What to do
with a backup is said only where it stops what that prune does. A backup at
that key beside a version the prune compacts is named where it stops that
compaction. One at the other key doesn't stop it: once the compaction is
stored, the next prune names the backup as one beside a compaction. A backup
beside a version the prune removes is beside no version once that is removed.
Before v0.58.0 prune named a backup only where it kept a version or stopped a
compaction, so one beside a version it kept and didn't compact was never named
again.

Each check is a plain command, quoted for the platform's shell, that runs as
it is in a POSIX shell and in PowerShell. Before v0.58.0 the check read the
manifest's content with `aws s3 cp … - | gunzip | jq …`, a pipe PowerShell
doesn't run, which needs `gunzip` and `jq`
([#3162](https://github.com/scttfrdmn/cargoship/issues/3162)). Whether the
manifest is a compaction is what prune read of it; what you check is only that
the manifest is still that object.

A `prune --dry-run` that finds a backup at the key the prune stores its own at,
beside a version the prune would compact, says so, with the same rule, and
exits `1`, as the prune does: the prune stores its own backup only where there
is none, and stops on that one.
Before v0.58.0 the dry run didn't look, and exited `0`. Both say first not to
act on the backup while another prune of the dataset may be running, as it may
be the one that prune stored, which its undo reads.

Before v0.55.0 that advice, and that of the errors of a compaction prune can't
check or undo, was to copy the backup elsewhere and delete it. A compaction
before v0.55.0 records nothing else that says it is one, and `balance` reads
the backup to tell
([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)): without it,
`balance --execute` takes a compaction whose merged entries are in a layout it
doesn't recognize for wholly its own, moves those files, and deletes the
chunks they vacate, which may be a merged version's. Since v0.55.0 a
compaction also records itself in its manifest (`compaction`), and the
messages give the rule above.

Before it deletes anything, prune lists the versions again. It deletes nothing
and exits `1` when a kept version builds on one it removes: through its
manifest as stored then, such as one an undo stored again, or through a backup
that doesn't record its check. It also checks that every object the kept
versions name is stored. It lists the objects of each upload a kept version
names an object in, one LIST request per 1,000 objects there, as `delete` lists
what it deletes. For an upload with an object it doesn't find there, it lists
the upload's legacy `<prefix>//uploads/<id>/` location as well, where a release
before v0.44.0 stored the objects of a prefix given with a trailing slash. When
one isn't stored (another command
deleted it while prune ran, or an interrupted `delete` did), prune deletes
nothing, exits `1`, and names the version and the objects. Without these
checks, a second `prune` during a compaction removed the version the
compaction's undo then built the kept version on, and with a `balance` during
the compaction too, every file of the kept version was lost.

Prune also deletes the chunks a `balance` of a version it removes wrote under
that version's root that no manifest names. When it plans, in a dry run too,
it lists the objects of each version it removes, one LIST request per 1,000
objects there, and counts the chunks a balance that failed left there, or one
still running wrote, in an `Also delete:` line; the prompt counts them too.
Once its deletes are done, it lists those versions again and deletes the
chunks a balance of one stored while prune ran, whose manifest, the only one
that names them, prune deleted, in an `Also deleted` line. It does so for each
version whose manifest that listing no longer shows, even when S3 refused
another of its deletes, as Object Lock does. S3's answer to the deletes isn't
taken as showing a manifest gone; the listing is.
Under a version whose manifest is still there, it names those chunks in a
warning and leaves them: that manifest may be the balance's, which names
them, and a prune run again once it can be deleted deletes them with the
version. A balance whose manifest write lands after the deletes finds the
manifest gone, deletes its own new chunks, and says the version was deleted,
with nothing to run again. Only a balance's chunks,
`shard-N/chunk-rebalance-M`, are deleted this way: a file of yours under a
version's root, or a dataset whose
prefix is below one, stays. When a listing fails, prune warns that such
chunks, if any, are left in place. When the listing of a version before the
plan fails and the one once the deletes are done doesn't, the plan couldn't
count what a failed balance left there, so the `Also deleted` line for that
version says the chunks are a failed balance's or ones stored while prune
ran. Before v0.52.0 they were left in place,
billed, with nothing naming them.
A kept range that starts at a full version compacts nothing, so it prunes
whatever mode the older versions were stored in.

`verify` checks a pruned dataset like any other. The version prune rewrote
self-contained holds the chunks of every version it merged, each with the chunk
and shard numbers its own upload gave it, so verify checks those against that
upload. Before v0.51.0 every pruned dataset failed with "Duplicate chunk (shard 0,
id 0)", or "invalid shard ID 0" when the newest kept version only recorded
deletions, though it restored and synced correctly.

## balance — shard distribution

Adaptive sharding usually spreads data evenly, but skewed file-size
distributions can leave one shard much larger than the rest. `cargoship balance`
reports the imbalance ratio (largest shard ÷ average). An upload is flagged
imbalanced when that ratio exceeds the `--threshold` (default `2.0`). The ratio is
never below 1, so a `--threshold` below 1 is a usage error (exit `2`); before
v0.52.0 it flagged every upload.

```bash
# Read-only analysis
cargoship balance s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

```
✓ Manifest loaded: 9,914 files across 10 shards

📊 Initial Balance:
   Imbalance ratio: 1.34x (largest/avg)
   💡 Shards are well balanced. No rebalancing needed.
```

Since v0.55.0 the analysis counts, and a balance moves, only the upload's own
files ([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)). A version `dataset prune` compacted lists the files of the
versions it merged too, each in a shard of the upload that stored it, whose
shard IDs number that upload's shards, not this one's. `balance` leaves them
where they are and says how many, with the uploads that stored them:
`🔗 3 files of other upload (20261201-a1b2c3d4e5f60718) left where they are`
(`OtherUploadsFiles` and `OtherUploads` in `--format json`). A compacted
version so balances as it did before the prune, and the shard statistics a
balance stores count its own files. Before, a balance took a merged file's
shard ID for one of the version's own. It counted and moved a file in another
upload's shard 0 as one in the version's shard 0, wrote its bytes again under
the version's `uploads/<id>/`, and, once it had vacated that upload's chunk,
deleted it and booked the early deletion against the pruned version's budget
entry. It never counted or moved a merged file in a shard past the version's
shard count, and said nothing of it. The analysis of a version a balance
before v0.55.0 balanced counts its own files, not the statistics that
balance stored. So does the analysis of an upload whose manifest lists a file
a failed run of a release before v0.42.0 never stored
([#902](https://github.com/scttfrdmn/cargoship/issues/902)): a balance or a
repair before v0.55.0 counted that file in shard 0, though no move can take
it out of there.

`balance` tells whose an entry is from its key: the `<id>` of its
`uploads/<id>/`. Only a compacted version, which lists the entries of the
versions it merged, and an incremental version, which can list a file in its
ancestor's chunk, list another upload's entries. So every entry of an upload,
or of a full version a sync stored, is its own, whatever its key. But no
release stores a chunk outside its upload's `uploads/<id>/`, so since v0.57.0
`balance --execute` refuses, before it plans, a chunk the
manifest takes as its own that is outside it, or whose key balance reads it at
(its own when S3 lists it there, and otherwise each other key balance may read
it at) is in the root of another upload stored there, with its manifest or
still without one, naming each; `--execute` checks again any other key S3 then
gives a chunk at, before it writes anything. Its dry run makes the same check
before it plans, and plans all the same: it shows its plan, then says
`--execute` would be refused, and why, exit `1`. A rewritten manifest can name
another dataset's chunk so, which a balance deleted once it vacated it
([#3010](https://github.com/scttfrdmn/cargoship/issues/3010),
[destructive commands](/reference/commands/destructive)). Since
v0.55.0 `balance` refuses, before reading a chunk or writing anything, as
`--execute` and as a dry run, a compacted or an incremental version, or any manifest that
lists another upload's entries, that names an object whose key names no
upload under its prefix: `refusing to rebalance: 1 entry of the manifest
names an object whose key names no upload under its prefix (uploads/<id>/):
…` (`UnattributedEntries` and `UnattributedKeys` in `--format json`). It
can't tell whether such an entry is the version's own or another version's,
and it deletes the chunks it vacates. The analysis's counts leave such entries
out, so its status is `❔ UNKNOWN`, and `--format json`'s `IsBalanced` is
`false`. A direct upload is not refused: a
balance moves none of its files. Since v0.55.0 a compaction records itself in
its manifest (`compaction`), which `balance` reads, and says so where it
changes whose an entry is: `🔗 dataset prune compacted <id> (its manifest
records it, …)`. Nothing in a compaction
before v0.55.0 says it was compacted but the keys of the merged versions'
entries, so for a manifest with such a key that records no compaction,
`balance` HEADs the `.pre-compact.bak` that `dataset prune` keeps beside a
version it compacts, and says when it finds one: `🔗 dataset prune
compacted <id> (its backup is s3://…), so its manifest may list other
uploads' entries`. A HEAD that fails other than as a missing object's leaves
that unknown, as a backup that may be there isn't taken as gone: the analysis
warns, `⚠ couldn't tell whether dataset prune compacted upload <id> …`, and
goes on as v0.54.0 did; a dry run says `⛔ This balance --execute would be
REFUSED: …`, shows no plan, and exits `1`; `--execute` refuses, exit `1`. A
`--repair` that changes the manifest does the same (`⛔ This balance --repair
--execute would be REFUSED: …`, and `refused` in `--format json`), and so does
its `--execute`; one that changes nothing warns and goes on, exit `0`. S3 answers a HEAD
of a missing key with 403, as it answers one it denies, to a caller without
`s3:ListBucket` on the bucket. So a role that balances, or dry-runs a balance
of, a version whose manifest has such a key needs `s3:ListBucket`, beside the
`s3:GetObject` it reads the manifest with. A compaction before v0.55.0 whose
backup is gone, as prune's advice before v0.55.0 said to delete it, can't be
told, and is taken for wholly its own: if prune compacted such a version (it
printed `✅ Compacted upload …` for it), don't run `balance --execute` on it.

To plan a redistribution without touching data, use `--dry-run`; to actually
rewrite chunk placement, use `--execute`:

```bash
# Show the rebalancing plan only
cargoship balance s3://my-bucket/.../20261203-9f3a6c2e1b0d4f57 --dry-run

# Use a looser threshold (3x instead of 2x)
cargoship balance s3://my-bucket/.../20261203-9f3a6c2e1b0d4f57 --threshold 3.0

# Apply the rebalance (modifies data)
cargoship balance s3://my-bucket/.../20261203-9f3a6c2e1b0d4f57 --execute
```

::: warning --execute modifies your archive
`--execute` moves files between shards, rewrites the manifest, and then deletes
the chunks it replaced. Run with `--dry-run` first to review the plan (files moved,
bytes, chunks affected, how many shards it moves files from and to, and the
imbalance it leaves), and run `verify --deep` afterwards. Before v0.51.0, the dry
run's "Projected imbalance" repeated the current ratio, and its shard counts were
each half the shards affected. It refuses an
encrypted upload (the new chunks and manifest wouldn't carry its encryption) and a
copied or moved one. Since v0.54.0 `--execute`, `--dry-run` and `--repair` also
refuse, before anything is written, an upload read from its encrypted manifest
whose content records no manifest encryption: CargoShip seals only a manifest
that records it, so another writer stored this one
([#2463](https://github.com/scttfrdmn/cargoship/issues/2463)). Before, a dry run
planned it, and `--execute` wrote its new chunks, failed at the manifest's
write, and deleted them. `--tag-chunks` tags the chunks it writes for lifecycle
templates. Since v0.52.0 a chunk it writes also carries the user metadata
`cargoship-rebalance: by-key` when each file it moves into it records its
origin, with no permission beyond `s3:PutObject`: see
[`rebalanced_from` and `rebalance_check`](/reference/format/manifest#rebalanced-from-and-rebalance-check-since-v0-52-0).
`balance` also supports `--format json` for scripting.
:::

Since v0.55.0 `--execute`, `--dry-run` and `--repair` judge the upload's
version chain as `restore` does, before they plan or write anything, and
refuse one a read refuses, exit `1`
([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). They take
`--trust-plaintext-manifest` and `--trust-manifest-key` (a key ARN or ID) for
a manifest you know is genuine: find out where it came from first
([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).
No flag gets past a chain that can't be read, as when the version it builds on
was deleted. `--execute` also refuses a chunk under a KMS key that its new
chunks, written under the bucket's default encryption, wouldn't be under, and a
dry run says it would. To balance such chunks, make that key the bucket's
default encryption first. The run reads the default with
`s3:GetEncryptionConfiguration`, and resolves it with `kms:DescribeKey` when it
names its key by an alias or names none. A dry run of an encrypted upload says
`--execute` would refuse it, and exits `1`
([#2843](https://github.com/scttfrdmn/cargoship/issues/2843)). See
[Upgrading](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle).

Since v0.54.0 an `--execute` that moves nothing, as of an upload already
balanced at its `--threshold`, stores nothing. It ends with
`✅ Nothing moved, so the manifest is left as it is` and exits `0`
([#2542](https://github.com/scttfrdmn/cargoship/issues/2542)). Before, it
said "Uploading updated manifest", and stored the manifest it had read,
unchanged. A manifest a release before v0.44.0 stored at the
`<prefix>//uploads/` key was moved to the normalized one. It doesn't change
the manifest, so a `prune` it overlaps isn't refused. A signal that stops
such a run exits `130` or `143`, as below, since it stores nothing.

Since v0.55.0 a balance moves a file only to a shard it leaves smaller than
the shard it moves from was. A move that leaves the two the same size only
swaps them, so a balance makes one only to move the last file out of a chunk
it has already moved others out of: that frees the chunk, and the bytes moved
out of it stop being stored twice. `--execute` and `--dry-run` move nothing
when the plan's moves wouldn't lower the imbalance ratio. Such a run says
`No rebalancing possible - moving whole files can't lower the imbalance`
and, with `--execute`, stores nothing, as above
([#2629](https://github.com/scttfrdmn/cargoship/issues/2629)). A file isn't
split across shards, so an upload of one file, or a version of a dataset
that changed one file, is as imbalanced after any balance, and the
analysis says so rather than recommend one. Before, such a run rewrote the
file's chunk into another shard and deleted the original, `4.00x → 4.00x`,
again on every run, or carried out a plan that raised the ratio, such as
`2.50x → 2.75x`. Each run uploaded the moved bytes again and deleted a chunk
early, which in a class with a minimum storage duration is billed as
early deletion.

When a step fails before the updated manifest is stored, such as writing a
new chunk or the manifest itself, `--execute` deletes the new chunks it wrote,
and the previous manifest stays as it was. A new chunk it can't delete is
named in the error, so you can delete it by hand. Each run's new chunks have
keys of their own, so the cleanup of a run that fails can't delete the chunks
of another run of the same upload, such as an overlapping cron run, and a
retry writes new keys rather than reusing the old ones.

`SIGINT` (Ctrl-C) or `SIGTERM` stops `--execute` the same way, wherever it
lands before the manifest's write: at the question, or while it writes
chunks. It deletes the new chunks it wrote, leaves the manifest as it was, and
exits `130` for `SIGINT`, `143` for `SIGTERM`. A signal while the manifest's
write is in flight reads the manifest back, as a write with no answer does:
when S3 stored it, the balance stands; when S3 refused the write, or it was
never sent, the new chunks are deleted; otherwise S3 may still store it, so
the new chunks are kept and named. Either way the manifest read back is as it
was, and it exits `130` or `143`. Once the manifest is stored, the balance
stands: it finishes removing the chunks it vacated, given up to a minute after
the signal, warns that the signal arrived after the manifest was stored, and
exits `0`, or `1` when what follows fails. A signal that arrives as the run
fails on its own doesn't make that failure an interruption: it exits `1` with
the run's own error, and says the signal arrived. A second signal ends it at
once, which can leave the new chunks it wrote, named by nothing, or, once the
manifest is stored, the chunks it vacated. Before v0.52.0 `balance` caught no
signal: one ended it at once, and the new chunks it had written were left,
billed, with nothing naming them.

When the manifest's write fails, `balance` reads the manifest back first:

- **It names any of the new chunks:** S3 stored the write and the response
  was lost, so the balance completes. When it names only some, another
  command, such as another balance, has moved files out of the rest since,
  and its manifest is the one kept. Before v0.52.0 that balance said its
  manifest wasn't stored, and left the chunks it vacated, with nothing naming
  them. For an upload a release before v0.44.0 stored at
  `<prefix>//uploads/`, the manifest balance stores again once it removes the
  legacy copy is the one it read back, on condition that it is still there,
  so a third command's manifest stored meanwhile stands, and balance exits
  `1`. Before v0.52.0 that was a plain write, which stored the read-back over
  the third command's manifest, which then named chunks that command had
  deleted.
- **It can't be read:** every new chunk is kept and named in the error.
- **S3 refused the write:** it answered every attempt with a 4xx, or the write
  was refused before it was sent. Nothing was stored, so the new chunks the
  manifest as read back doesn't name are deleted.
- **The write got no answer, timed out or got a 5xx:** S3 may still store it,
  so every new chunk is kept and named in the error.

When the new chunks are kept, the error says
`Don't delete them: S3 may have stored this write, or may still store it, and the manifest it stores names them`.
The run deletes nothing. Whichever way the write goes, it leaves chunks that
no manifest names, and they stay billed. The error gives both outcomes, with
the count and bytes of each, and the root they are under:

> This balance deletes nothing, so what it leaves under s3://&lt;bucket&gt;/&lt;prefix&gt;/uploads/&lt;upload-id&gt;/ that no manifest names, billed, depends on the write: if S3 stores it, the N chunk(s) this run vacated that no other upload names (X bytes); if it doesn't, the M new chunk(s) it wrote (Y bytes)

If S3 stores the write, the chunks the balance vacated are left, since it
stopped before it deleted them. The count is the chunks the balance would
have deleted once the manifest was stored. A chunk another upload names,
such as a version that `dataset prune` compacted, isn't counted, and
neither is one that another upload may own. If the balance can't list the
other uploads, the error says it can't tell. If S3 doesn't store the write,
its new chunks are left.

When to run `balance --execute` again depends on the write:

- **The write was conditional on the manifest the balance read.** Run it
  again now. It rebalances the upload from the manifest S3 has stored by
  then, whichever write that is. S3 refuses the earlier write once the new
  run has stored its manifest, so the earlier write can't replace it.
- **The write was a plain one,** because S3 gave no ETag for the manifest
  the balance read. The error says
  `Run balance again once nothing under s3://<bucket>/<prefix>/uploads/<upload-id>/ has been written for 15 minutes`.
  Until then, the earlier write may still land and replace the manifest a
  new run stores. That manifest would then name chunks the new run deleted.

Either way, the new run deletes neither set.

Before v0.58.0 the error said `If the upload's manifest names none of them, delete them`.
But S3 can store the write after a read of the manifest that doesn't name
them, and the manifest it stored then named the chunks the delete removed
([#3160](https://github.com/scttfrdmn/cargoship/issues/3160)). The error
didn't say what was left
([#3177](https://github.com/scttfrdmn/cargoship/pull/3177)).

Before v0.52.0, the new chunks were left in place, billed, with nothing naming
them.

Since v0.52.0, `--execute` stores the updated manifest only if it is still the
one the run read, with an S3 conditional write (`If-Match` on the ETag it
read). So when two runs on one upload overlap, such as two cron runs, only the
first to store its manifest succeeds. The other finds the manifest changed,
deletes the new chunks it wrote, deletes no vacated chunk, and exits `1`:

```text
Error: another balance, or another writer, changed the manifest of 20261203-9f3a6c2e1b0d4f57 while this balance ran, so this rebalance isn't stored: the manifest is as that one left it, and no vacated chunk was deleted. Run balance again to rebalance the upload as it is now: … (the new chunks it wrote are deleted)
```

Run `balance` again to rebalance the upload as the other run left it. Before,
both runs stored their manifest, and the one stored last named none of the
other run's new chunks, which were left in place, billed, with nothing naming
them, and neither run said so. Since v0.58.0, on an S3-compatible store that
doesn't implement conditional writes (it answers `NotImplemented`), the write
fails, and isn't sent again without its condition. `balance` deletes no vacated chunk and exits `1`
with `this S3-compatible store doesn't support conditional writes (If-None-Match / If-Match), which CargoShip requires so that two writers can't silently overwrite a manifest`.
Before, such a store got a plain write, so the last of two overlapping runs won
([#3138](https://github.com/scttfrdmn/cargoship/issues/3138); see
[S3-compatible stores](/reference/limits#s3-compatible-stores)). Since v0.52.0, a manifest read with no
ETag, which a store or proxy may drop, leaves nothing to condition the write on,
so it is a plain one, and `balance`, `dataset prune` and `upload --dvc-auto`
print a warning that says so. A write whose condition can't apply, because the
manifest records another bucket than the one it was read from, which is where
the write goes, is refused before anything is sent. Before v0.52.0 it was a
plain write to that other bucket: `dataset prune` of a dataset copied or
replicated from another bucket stored the undo of a compaction there, over the
original's manifest, and kept the compaction. prune now stores the undo in the
bucket it runs against, as it does the compaction, and `balance` stores a
manifest that records no bucket in the one it was read from (#2090).

A release before v0.16.0 recorded each chunk's key with its bucket in it, as a
bucket-qualified path or a path-style URL. A copy of such an upload in another
bucket is read there, because restore and verify drop the key's bucket, but
`dataset prune` refuses a prune there that would compact a version with one,
before it writes or deletes anything, in a dry run too (#2154). The error says
`prune does not yet support a copy whose keys name the bucket it was copied from`,
and names the version it would compact, the version with the key, both
buckets and the key. Before, prune wrote the compaction, whose keys then named
objects that aren't stored in that bucket. The deletions were then refused,
saying another command had deleted those objects, which left the version
compacted without the objects it named, until
`manifest.json.gz.pre-compact.bak` was put back. Such a copy can't be
compacted in the bucket it was copied to, so keep the dataset unpruned there.
If its versions are the ones stored in the bucket its keys name, as a
replica's are, prune the dataset in that bucket instead. A version written on
the copy is stored only in the copy's bucket, so a prune in the original
bucket doesn't remove it; it prunes the original dataset. A prune of the copy
that compacts nothing, such as one with nothing to prune, isn't refused. A
copy whose keys don't name a bucket, as every release since v0.16.0 records
them, is pruned in the bucket it was copied to.

A chunk an earlier release stored at another key
([archive layout](/reference/format/archive-layout)) is read there. When that
key is in the folder of an upload stored there, such as the same upload
copied to the bucket root, the chunk there may be that upload's, so `--execute`
doesn't delete it. Since v0.52.0 it lists these under `Kept:`. Before, it said
nothing, and the chunk stayed, still billed.

### Storage classes and early deletion

`--execute` writes the new chunks in the storage class of the chunks they come
from. It reads that class from each source chunk (HeadObject) before it writes
anything, and `--dry-run` reports it. Before v0.51.0, every new chunk was
written as STANDARD, whatever class the upload was in.

`--execute` refuses an upload before writing anything when the chunks it would
read are in:

- **GLACIER, DEEP_ARCHIVE, or an INTELLIGENT_TIERING archive tier.** These can't
  be read until they are restored. Restore them first (`cargoship restore --all`
  without `--wait` requests the retrieval), then run `--execute` while the
  restored copies last.
- **More than one class**, as an `--auto-tier` upload's chunks are. A new chunk
  mixes files from several old ones, so it has no single class to keep.

S3 bills a chunk deleted before its class's minimum storage duration (30 days for
STANDARD_IA and ONEZONE_IA, 90 for GLACIER_IR, 90 for GLACIER, 180 for
DEEP_ARCHIVE) for the days remaining. When the chunks a rebalance vacates are that
young, `--dry-run` estimates the charge at the us-east-1 list price. `--execute`
shows the same estimate and asks before writing anything. `--yes` skips the
question. With no terminal to ask on and no `--yes`, it refuses (exit 2).

A chunk's age is counted from when it was written. A lifecycle rule that moved a
chunk into its class restarts the count, and S3 doesn't report when that
happened. So for vacated chunks written longer ago than the minimum, balance
prints a note rather than an estimate, and doesn't ask.

`--format json` reports the read-only analysis. The `--dry-run` and `--execute`
reports are text only, so since v0.51.0 either one with `--format json` is a
usage error (exit 2). Before, they printed text where a script expected JSON.

### Repairing what an older balance moved (`--repair`, since v0.52.0)

A `balance --execute` of a release from v0.31.0 to v0.51.1, run on a version
that `dataset prune` compacted, could store another version's bytes under a
file's name ([#1930](https://github.com/scttfrdmn/cargoship/issues/1930)).
Since v0.52.0 `verify --deep` reports such a file as MISBALANCED
([files an old balance moved](/guides/verifying#files-an-old-balance-moved)).
`--repair` checks each file such a balance moved, as `verify --deep` does. It
points each MISBALANCED file back at its original chunk: the version's own
chunk, not a balance's, that holds the file with the bytes its SHA-256 records,
or, with no checksum, with the file's size and mtime, to the second. It writes
no chunk and deletes none
([#1940](https://github.com/scttfrdmn/cargoship/issues/1940)).

Without a per-file checksum, a size and an mtime to the second don't always
tell a file's own copy from another version's. A sync stores a file again when
its mtime changes by less than a second, and once the old balance deleted the
file's own chunk, the only copy left with that size and mtime can be another
version's. So with no checksum, `--repair` points a file back only when the
balance's chunk provably holds another version's bytes: a size other than the
file's, or the same bytes as another copy of the file the version lists.
Otherwise the file is left as it is, as MISBALANCED that it can't repair,
since the balance's chunk may hold the file's own bytes.

That proves what the balance's chunk holds, not that the copy it points the
file back at is the file's own: the size and mtime still pick that copy. So
when a file was stored again at the same size within a second, and its own
chunk is gone, the copy can be another version's. If the file's content had
gone back to an older version's, `--repair` points it at the other version's
bytes. If the balance's chunk holds it at another size, the file is reported
REPAIRED onto the other version's copy, though its own bytes were gone
already. Either way the version is marked checked. Where that matters, keep
per-file checksums (the default, unless `--no-file-checksums`): with them,
`--repair` picks the copy by its bytes, and `verify --deep` checks each file's.

```bash
# Show what it would repair: a dry run that stores nothing, and exits 1 when a file is damaged
cargoship balance s3://my-bucket/.../20261203-9f3a6c2e1b0d4f57 --repair

# Store the repair
cargoship balance s3://my-bucket/.../20261203-9f3a6c2e1b0d4f57 --repair --execute
```

`--execute` stores the repaired manifest and marks the version checked
(`rebalance_check`), so `verify --deep` doesn't check it again. When an original
chunk is stored and holds a moved file's same bytes, that chunk is recorded in
the file's `rebalanced_from`. The balance's chunk stays listed, for
`dataset prune` and `delete` to reclaim. Like `--execute`, the write is
conditional on the manifest still being the one it read. When another command
changed the manifest meanwhile, nothing is stored and it exits `1`: run it
again. For an upload stored at `<prefix>//uploads/` by a release before v0.44.0,
it removes the legacy copy of the manifest, as `--execute` does. If that
removal fails after the repair is stored, run `--repair --execute` again: it
finds the version marked, and removes the copy. It keeps a copy S3 stored after
the manifest, and says why: a release before v0.44.0, which reads and writes
only that key, may have stored it since, as the only manifest that names its
chunks. It then reads the manifest back
and checks each entry it changed. If that read fails, `verify --deep` checks
what the stored manifest names; a rerun of `--repair` doesn't check the files it
repaired again.

Some files can be neither vouched for nor repaired:

- **MISBALANCED, can't be repaired:** no stored chunk holds the file's own
  bytes, or, with no checksum, the balance's chunk holds no other version's copy
  of it. The reason names each chunk it couldn't read, as archived and not
  restored: restore those, and run it again.
- **UNRESOLVED:** no stored chunk holds the file as its entry records it, or two
  hold it with different bytes.
- **Order unknown:** when the file was balanced, compared with the compaction,
  can't be told.

Each kind leaves the version unmarked. With an UNRESOLVED file, or a
MISBALANCED one it can't repair, `--execute` exits `1`. An order-unknown file
is a warning, with exit `0`, as in `verify --deep`. If the source still holds
these files, `sync --force` stores a full version with their own bytes.
`--accept-unresolved` marks the version checked, recording those files in
`rebalance_check.unresolved`. Use it once you accept them as they are.

Since v0.54.0, `dataset prune` and `delete` refuse a version with a
MISBALANCED or an UNRESOLVED file that isn't marked checked, their dry runs
too, exit `1`, with nothing changed. Merging such a file into a compaction, or
removing its version, deletes the chunks its repair or its check reads. Each
refusal names the commands for the version, and any archived chunk to restore
first. Once `--repair --execute` repairs the version, or `--accept-unresolved`
marks it checked, they go ahead.

So does `balance --execute` without `--repair`, before it writes anything
([#2450](https://github.com/scttfrdmn/cargoship/issues/2450)): it deletes the
chunks it vacates, which can be the chunk that holds such a file's own bytes,
the one the repair points back at. `--dry-run` shows its plan, then
`⛔ This balance --execute would be REFUSED: refusing to balance: …`, exit `1`.
An upload `--threshold` calls balanced isn't checked, as nothing is moved.
Since v0.55.0 neither is one that no move of a whole file makes less
imbalanced, which a balance leaves as it is
([#2658](https://github.com/scttfrdmn/cargoship/issues/2658)). Before, the
check refused that balance, exit `1`, though it would have written nothing.
Before v0.54.0 only `--repair` checked: a plain `--execute` moved such a file
and the files beside it, and could delete its own bytes.

They also refuse a version with an order-unknown file
([#2432](https://github.com/scttfrdmn/cargoship/issues/2432)). Their own
`--accept-unresolved` gets past that, and accepts only those files. A prune
records them in the merging compaction's `rebalance_check.unresolved`, so
`verify --deep` keeps reporting them. A balance moves them with no origin
recorded, so `verify --deep` keeps reporting them too.

Two more cases:

- **A version the command keeps.** It is checked too, for the files a balance
  of a version the command removes moved. A compaction an earlier prune left
  standing can name such a file without listing its original chunk.
- **A copy.** One read from a bucket, prefix or upload ID other than the one it
  records is checked. `--repair` refuses a copy, so `delete` only warns: it
  deletes the copy's chunks only with the version. `dataset prune` refuses
  the copy's files, MISBALANCED and UNRESOLVED ones too, until its
  `--accept-unresolved`, which accepts them all. A prune merges such a file
  and deletes its original chunk in the copy's bucket, which holds the file's
  own bytes, and once the dataset was moved there, the only copy of them.
  Repair the original upload and copy it again, or restore the files first.

A compaction that can't record the files `--accept-unresolved` accepted, as
it can't mark a merge that keeps another file no check cleared, isn't done,
and the prune deletes nothing.

A release before v0.54.0 doesn't check, so don't run its prune or delete on
such a dataset.

A repair that points a file back at its original chunk recounts the shard
statistics from the version's own entries, as a balance does. Since v0.55.0,
of a compacted or an incremental version whose manifest names an object whose
key names no upload under its prefix, which a recount can't count in any
shard, it keeps the statistics the manifest records instead, and says so: `⚠
The shard statistics are kept as the manifest records them, not recounted: 1
entry of the manifest names an object whose key names no upload under its
prefix (uploads/<id>/): …` (`shard_stats_kept` in `--format json`). Each file
it repairs it moves in them, out of the shard the rebalance chunk is in and
into the one a recount counts it in, and prints each move, such as `⚠ In them
a.txt (38 bytes) is no longer counted in shard 1: its original chunk is in no
shard of this upload` (`shard_stats_moved` in `--format json`, with
`from_shard` and `to_shard`, `-1` for none). It still repairs and marks the
version.

`--repair` records nothing in the budget store. It writes no data object and
deletes none. The pre-#1012 manifest copy it removes is a manifest, and no
accrual entry counts manifests: `delete` and `dataset prune` close entries only
for the data objects they delete.

`--format json` reports what `--repair` found and did, whether it was a dry run
or not. `--threshold`, `--tag-chunks` and `--yes` don't apply to `--repair`, so
they are usage errors with it (exit `2`). `--accept-unresolved` is a usage error
without `--repair`, `--execute` or `--dry-run`: the analysis checks nothing.
Before v0.54.0 it was one without `--repair`.

## A copied or moved upload

An upload copied or moved to another upload ID still has a manifest that records
the original ID, and the keys it names are the original upload's. Since v0.51.0
`info`, `list`, `verify`, `restore`, `download` and `browse` refuse such a
manifest, with exit `1` and an error saying it records a different upload ID
([#1426](https://github.com/scttfrdmn/cargoship/issues/1426)). Read as the copy,
it named the original's objects, so `verify --deep` could pass after the copy's
data was gone. `--allow-relocated` reads the copy from its own objects, with a
warning that names the upload it was copied from.

## Best practices

::: tip
- **Start with `info`** to confirm an upload completed and to see its size and
  compression before planning a download or restore.
- **Use `--json`** (info, list) or `--format json` (balance) to feed dashboards and CI.
- **`list --verbose`** reveals which shard holds a file, so you can pull just
  that shard with `download --shard-ids`.
- **Leave sharding on auto** — only reach for `balance --execute` when `info`
  shows a genuinely lopsided distribution.
:::

## See also

- [Verifying integrity](/guides/verifying) — check an upload against its checksums.
- [Downloading & extracting](/guides/downloading) — get files back out.
- [Concepts: manifest](/intro/concepts#manifest) — what these commands read.
- Reference: [Inspection & retrieval](/reference/commands/inspect).
