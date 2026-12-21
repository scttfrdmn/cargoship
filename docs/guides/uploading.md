# Uploading data

`cargoship upload` is the canonical way to archive a directory to S3. This guide
covers the options you'll actually reach for; the exhaustive flag list lives in
the [command reference](/reference/commands/upload).

```bash
cargoship upload SOURCE_DIR s3://BUCKET/PREFIX/
```

## Basic upload

```bash
cargoship upload ./my-data s3://my-bucket/archives/
```

CargoShip scans, chunks, shards, compresses, and uploads in parallel, then prints
the upload's `s3://…/uploads/<upload-id>` URL, which every later command takes. A
small tree (at most 1,000 files, under 500 MB, under 5 MB per file on average) is
stored as one object per file instead, a [direct upload](/intro/how-it-works#small-uploads-direct-mode).
Only regular files are stored: symbolic links (which aren't followed), FIFOs,
sockets, devices and empty directories aren't. Each skipped link or special file
is named on stderr, and a source that holds nothing else fails with "nothing to
upload" (exit `1`). The source path itself may be a symbolic link to a directory
(since v0.48.0), or on Windows a junction or a volume mount point (since v0.53.0,
[#2235](https://github.com/scttfrdmn/cargoship/issues/2235)). It is followed,
as `find -H` does, and the upload reads the directory it points to. The links inside that directory are still skipped. The
manifest records the directory as `source_path` and the link as `source_link`.
A source link that doesn't resolve, or points at a file, fails with exit `1` and
names its target. See
[How it works](/intro/how-it-works) for the pipeline, or
[Your first upload](/start/first-upload) for a gentle walkthrough.

## Choosing a storage class

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --storage-class INTELLIGENT_TIERING
```

Common choices: `STANDARD` (default), `INTELLIGENT_TIERING` (S3 auto-tiers cold
data), `GLACIER` / `GLACIER_IR`, `DEEP_ARCHIVE` (cheapest storage, slowest and
priciest retrieval). The class applies to the data objects; manifests are always
stored in `STANDARD`, so `list`, `info`, `verify` and `sync` never need a thaw. The
config file's `storage.default_storage_class` sets the default. To assign classes
**per chunk by file age**, use tier-aware storage:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --auto-tier --tier-strategy tier-aware
```

::: warning Cost implication
`--auto-tier` prompts for confirmation, with either `--tier-strategy`, because it
can store GLACIER and DEEP_ARCHIVE objects (per chunk, or per file in direct mode),
which must be restored before they can be read. Only `--yes`, or a `--tier-max`
of `STANDARD_IA` or `STANDARD` (which keeps everything readable), skips the prompt. With
neither and no terminal to ask on, as in cron or CI, the upload is refused with
exit `2`; `--quiet` doesn't skip the prompt, and piping `y` into it doesn't
answer it. `--tier-max GLACIER` caps how cold anything goes, but still asks. See
[Tier-aware storage](/guides/features/tiering).
:::

## Sharding & compression

CargoShip [automatically selects](/guides/features/sharding) between 4 and 32
shards when `--shard-count` is 0 (the default); if automatic selection fails, it
falls back to 8. Override it, or pick a distribution strategy:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --shard-count 16 --shard-strategy size \
  --compression-level 9
```

- `--shard-strategy` — `round-robin` (default), `hash`, `size`, `type`,
  `directory`. See [Sharding](/guides/features/sharding).
- `--compression-level` — Zstandard 1–22 (higher = smaller + more CPU; the range
  maps onto four effective levels). This **overrides** content-aware selection and
  pins every compressed chunk to one level, including chunks CargoShip would
  otherwise compress lightly. A chunk whose files are mostly already compressed is
  still stored as plain `.tar`. Omit it to keep per-chunk selection. See
  [Compression](/guides/features/compression).

## Deduplication

Skip storing identical files more than once:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ --enable-dedup
```

Off by default. Worthwhile for datasets with redundant files; adds a hashing pass.
It finds duplicates within one upload only, not against earlier uploads.

## Encryption

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --kms-key-id alias/my-key --encrypt-manifest
```

Data objects and manifests are written with SSE-KMS under the key;
`--encrypt-manifest` also envelope-encrypts the manifest, and packs every file into
chunks so no object key names a file. Without `--kms-key-id` (or the config file's
`storage.kms_key_id`), objects get only the bucket's default encryption, and a
config file with `security.require_encryption: true` refuses the upload. See
[Encryption](/guides/features/encryption).

## Integrity checksums

Every upload records a SHA-256 checksum at two levels: per stored chunk, and
**per file**, plus each file's MD5 (for `restore --hash` and the DVC commands).
These are what let [`verify --deep`](/guides/verifying) confirm the stored bytes
still match, and what [restore](/guides/restoring) checks as it writes files back.
Per-file checksums are **on by default**.

```bash
# Faster uploads, but verify --deep can no longer confirm per-file integrity
cargoship upload ./my-data s3://my-bucket/archives/ --no-file-checksums
```

Only use `--no-file-checksums` when upload speed matters more than per-file
verifiability; chunk-level checksums are still recorded either way. Without
per-file checksums a resume can't re-read what it skips: it takes a stored file
as unchanged on its size and modification time alone
([resuming](/guides/resuming#how-it-works),
[#2369](https://github.com/scttfrdmn/cargoship/issues/2369)). See the
[Integrity model](/project/integrity) for what the checksums guarantee.

## Incremental sync

Upload only what's new or changed since a previous run:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --incremental --prev-manifest ./manifest.json.gz
```

`--incremental` needs `--prev-manifest`, a local copy of a manifest the destination
holds (download it with `aws s3 cp`). A file is uploaded when it is new or its size
differs. A same-size file is read and its MD5 compared with the one the previous
manifest recorded, so an edit that keeps both size and modification time is caught;
when the previous manifest has no MD5 (an upload made before v0.46.0 or with
`--no-file-checksums`), a changed modification time counts instead. If nothing has
changed, the upload writes nothing and exits 0, once it has checked that the previous
version still holds its data objects (see **A version a delete left without its
data**, below). The new version joins the previous
upload's dataset, numbered after the dataset's newest version.

The tree is compared with every file of the version `--prev-manifest` names:
the files of its whole chain, merged as `restore` merges them. An incremental
version records only what changed in it, so before v0.52.0, when the comparison
used only those files, a file unchanged since an earlier version was uploaded
again ([#1723](https://github.com/scttfrdmn/cargoship/issues/1723)). If the
versions it builds on can't be read, the upload compares with `--prev-manifest`'s
own files, with a warning: it then uploads more than changed, and loses nothing.

A file is skipped because a version before `--prev-manifest`'s holds it only
once two checks pass, before any "No changes" exit too. The chain must be one a
restore trusts (judged as described under **A plaintext manifest beside
KMS-encrypted data**, below). The file's data object must also be stored. The
upload finds it with one listing of the prefix's `uploads/` tree, from the first
upload that holds such a file to the last, plus one of the legacy `//uploads/`
tree ([#2298](https://github.com/scttfrdmn/cargoship/issues/2298)). Before
v0.54.0, it listed each such upload, and that upload's legacy twin. If either check
fails, the upload compares with `--prev-manifest`'s own files instead, with a
warning that names the reason. So a file whose object an interrupted
`cargoship delete` removed is uploaded again, and a chain a restore refuses is
refused, even when nothing has changed since `--prev-manifest`'s version.

An upload stores regular files only, and never follows a symbolic link. Since
v0.52.0 an incremental upload reads nothing through a link or a special file (a
FIFO, a socket, a device), and leaves each out of the files it uploads
([#1755](https://github.com/scttfrdmn/cargoship/issues/1755)). A file the version
`--prev-manifest` names holds, from its own files or its chain's, that is now a
link or a special file is named on stderr, once:

```text
⚠️  "/data/project/b.txt" is now a symbolic link: not stored; the previous version's copy stands
```

The new version records nothing at that path, so the dataset's file there is still
the previous version's. When that copy is from a version before `--prev-manifest`'s,
its data object is checked as a skipped file's is. If it isn't stored, the upload
compares with `--prev-manifest`'s own files instead, and the warning names each
such path: it can't be uploaded again, and no stored copy of it remains. A new
link or special file is named as a full upload names one (`Skipping "…": symbolic
link (not followed)`). With nothing else changed, the run is "No changes" and
exits 0, so a scheduled run goes on working while the link is there. With other
changes, they are stored, and the note still prints. When the copy is
`--prev-manifest`'s own and its data object isn't stored, the upload exits `1`, as
for any data object that version is missing (below), and the refusal names the
path: it can't be uploaded again, and no stored copy of it remains.
`--json` counts these entries under `skipped`. Before, a link was followed, so one
to a file with the old file's content, or with its size and modification time when
no MD5 was recorded, was taken for the file, and a FIFO could hold the upload.

The new version builds on the upload `--prev-manifest` names, even when that is
not the newest version: it uploads what changed since that version, and the
upload warns that it builds on an older one. Before v0.51.0 it was numbered after
that version, so it could repeat a number the dataset already had. If the
destination can't be listed (a write-only role), it is numbered after
`--prev-manifest`'s version, with a warning.

Since v0.52.0 `--prev-manifest` must be a version of the directory being
uploaded ([#1713](https://github.com/scttfrdmn/cargoship/issues/1713)). Files
are matched by their whole path, so a version of directory B built on a version
of directory A kept A's files that B replaced, and a restore wrote A's files
under their whole path. Such an upload now exits `2` without uploading anything.
A link to the same directory counts as the same directory. Upload without
`--incremental` to start the directory's own chain, or pass `--allow-mixed-roots`
to record the chain anyway, with a warning. `restore` then refuses it without
`--allow-mixed-roots`, and `list` and `info` name its roots.

A Windows directory spelled with other case is the same directory: `C:\data`
and `c:\data`, `C:\Data` and `C:\data`, or `\\server\share` and
`\\SERVER\share`. NTFS and SMB compare names without case, and Windows keeps
the case you type, so such an upload builds on the version
([#1826](https://github.com/scttfrdmn/cargoship/issues/1826)), and each file the
newer version stores replaces the older version's. A deletion that a
`--track-deletes` sync records under either spelling removes the file
([#1982](https://github.com/scttfrdmn/cargoship/issues/1982)). A version can
hold one file under both spellings, as a v0.51.1 `dataset prune` of such a
chain writes one. If both copies hold the same bytes, a restore writes one of
them. If they aren't recorded as the same bytes, nothing records which copy is
newer, so a restore refuses rather than guess, naming both, and the next `sync`
or `upload --incremental` of the source stores the file again. `list` and
`verify` name such files on stderr. Where the source is gone, choose the copy
to restore with `--keep-copy` and its recorded path, which the slash form
(`--keep-copy c:/data/x.txt`) gives with no quotes in any shell
([#1972](https://github.com/scttfrdmn/cargoship/issues/1972)), or restore each
copy by that path (`restore --file`) into a destination of its own.
The names under the root keep their case, so `Foo.txt` and `foo.txt` are still two files. A macOS or
Linux root is compared with its case, even on a case-insensitive volume such as
macOS's default, so spell it as the version records it. When the two spellings
are one directory on such a volume, the refusal says so
([#1943](https://github.com/scttfrdmn/cargoship/issues/1943)). An
`upload --incremental` names the spelling to give. A resume keeps the spelling
its upload was started with, so it gives its usual advice. A `sync` or
`ghostship` cycle of the other spelling isn't refused: it starts a new dataset
of the directory, and since v0.52.0 says so and names the spelling to give
([#1973](https://github.com/scttfrdmn/cargoship/issues/1973), see
[How sync finds the previous version](/guides/sync#how-sync-finds-the-previous-version)).

Since v0.52.0 the same holds for a `--prev-manifest` whose chain already doesn't
share one root, even when it is a version of the directory being uploaded
([#1827](https://github.com/scttfrdmn/cargoship/issues/1827)). There are two such
chains: one whose versions already record two roots (made with
`--allow-mixed-roots`, or before v0.52.0), and one that `dataset prune`
compacted into a manifest with files outside the root it records. Building on
either exits `2` without uploading anything, unless `--allow-mixed-roots`,
which builds on it with the readers' warning. Before, both were built on without
a word, and readers then warned about the chain and restore refused it. A run
that finds no changes uploads nothing, and isn't refused.

Since v0.52.0 the version it builds on is checked before anything is uploaded,
as `sync` checks its own
([#1652](https://github.com/scttfrdmn/cargoship/issues/1652)). The first check
below, against `--prev-manifest`'s own version, comes before the scan, so it
applies to every run. The rest wait for the scan: a run that finds nothing to
upload writes no version, so it skips them. The exception is a scan that skipped
a file because an earlier version holds it, which checks that version's chain
first, as described above.

- **Encryption.** The new version can't have weaker encryption than the one it
  builds on. If that version stored its data under a KMS key, pass
  `--kms-key-id` (another key is allowed). If its manifest is encrypted, pass
  `--encrypt-manifest`. Otherwise the upload exits `2`, even when nothing has
  changed: an unchanged run without the version's `--kms-key-id` exits `2`, not
  `0`. Once the scan finds something to upload, the new version also can't be
  weaker than any other version of the dataset numbered at or after that one:
  one at the same number (a fork) or a newer one. The new version follows them
  all as the newest. A manifest under the destination that can't be read might
  be one of those versions, so it counts too, at the encryption it is stored
  with. Upload without `--incremental` to store a full version without the
  encryption.
- **A plaintext manifest beside KMS-encrypted data.** `--prev-manifest`'s
  version, and each version it chains to, is read and checked in the
  destination as `restore` reads and checks it (see
  [A plaintext manifest beside KMS-encrypted data](/guides/verifying#a-plaintext-manifest-beside-kms-encrypted-data)).
  A plaintext manifest that isn't stored under its data's KMS key is refused,
  and the upload exits `1` without uploading anything: a version built on it
  wouldn't restore. Pass `--trust-plaintext-manifest` if you know the manifest
  is genuine, or upload without `--incremental`. A role that can't read a
  version of the chain checks the versions after it and warns about that one
  and those before it. A role without `s3:ListBucket`, which S3 answers with
  403 for a key that isn't there, is still checked in full.
- **A replaced encrypted manifest.** If `--prev-manifest` records an encrypted
  manifest and the destination holds only a plaintext one for that version,
  the upload exits `1`: CargoShip never writes that, so the plaintext one may
  have replaced it. `--trust-plaintext-manifest` doesn't change this.
- **A chain that can't be read.** If a version the chain needs can't be read,
  for example an older version's manifest was deleted by hand, the upload
  exits `1` without uploading anything: a version built on it wouldn't
  restore the files it doesn't change. Fix the chain, or upload without
  `--incremental` to store a full version.
- **A version a delete left without its data.** A `cargoship delete` removes
  an upload's data objects before its manifest, so a delete interrupted
  between them leaves a manifest whose files are gone. So does removing an
  upload's objects outside CargoShip. If any data object
  `--prev-manifest`'s version names under its own `uploads/<id>/` isn't
  stored, the upload exits `1` without uploading anything
  ([#1746](https://github.com/scttfrdmn/cargoship/issues/1746)), as `sync`
  does. Since v0.52.0 a run with no changes checks this too, before it says
  "No changes". Each run then reads the version's manifest and lists its
  `uploads/<id>/`, which takes one LIST request per 1,000 objects there,
  since S3 lists at most 1,000 a request. A direct upload stores an object
  for each file, so a no-change run on a direct-upload version of 1,000,000
  files costs 1,000 LIST requests; a chunked version has an object for each
  chunk. A version that builds on others costs more on each run: the run
  also reads the manifest of each version in its chain, and lists the whole
  `uploads/<id>/` of each earlier version that holds a file it skips as
  unchanged, at the same one LIST request per 1,000 objects. Before, it
  exited 0, every run, on a version no restore can read
  in full ([#1818](https://github.com/scttfrdmn/cargoship/issues/1818)). If a
  delete of the version was interrupted, the message names the
  `cargoship delete` that finishes it.
  Then upload again on another version of the dataset, or without
  `--incremental` to store every file. The check reads the version's manifest
  in the destination, not your `--prev-manifest` file. `cargoship balance
  --execute` moves an upload's chunks and rewrites its manifest, so a file
  saved before a rebalance names chunks that are gone, and the version is
  still healthy. If S3 or KMS refuses to read that manifest, the
  `--prev-manifest` file is checked instead, with a warning. In that case a
  refusal can't tell a rebalance from a delete, so it names the version's
  delete only to finish one you ran, and says not to run it otherwise.
  Download its manifest again with a role that can read it, or upload
  without `--incremental`. A role that can't list the destination
  skips this check.

The version it builds on is checked again just before the new manifest is
written. If that version was deleted, or rewritten by `dataset prune`, while the
upload ran, the new version isn't recorded and what it stored is deleted (since
v0.51.0, as `sync` does): download the dataset's current manifest and upload
again. A role that can't list the destination skips the check, with a warning.

Since v0.52.0 an incremental keeps its dataset's
[transfer mode](/intro/how-it-works#small-uploads-direct-mode): a version of a
dataset whose versions store each file as its own object is stored that way too,
and a version of a chunked dataset is packed into chunks, whatever the tree's
size now. A chunk-only flag such as `--shard-count` on an incremental of a
direct dataset applies from the next full version, and the upload says so. An
upload without `--incremental` is no full version of the dataset: it starts a
dataset of its own. `cargoship sync --force` of the same directory to the same
destination writes one, numbered after the dataset's newest version.

A file over 5 GiB, which no single object holds, still packs an incremental of
a direct dataset into chunks. `--direct-upload`, `--force-direct-upload`,
`--direct-upload=false` and `--direct-upload-threshold-mb 0` still choose the
mode outright, on an incremental too, and the upload warns on stderr, even under
`--quiet`, when one stores the version the other way from the dataset's:

```text
⚠️  --direct-upload=false packs every file into chunks, but this dataset's versions store each file as its own object, so from this version it mixes the two, and `dataset prune` can't compact a version with the other mode's before it. Prune with a --keep-last that keeps the dataset's full version, or write a full version (sync --force of this directory to this destination; an upload without --incremental starts a dataset of its own) and prune to it
```

`--encrypt-manifest`, which direct mode can't use, packs an incremental of a
direct dataset into chunks too, and the upload warns of it the same way. No
full version helps there:
[`dataset prune`](/guides/inspecting#datasets-and-versions) refuses a
dataset that holds any version with an encrypted manifest, whatever it would
keep. That warning replaces the advice above when `--direct-upload=false` or
`--direct-upload-threshold-mb 0` is set with `--encrypt-manifest`. Since
v0.52.0 an `--encrypt-manifest` incremental of a chunked dataset whose
versions have plaintext manifests warns too
([#1888](https://github.com/scttfrdmn/cargoship/issues/1888)):

```text
⚠️  --encrypt-manifest gives this dataset a version with an encrypted manifest, and `dataset prune` refuses a dataset that holds one, whatever it would keep, so from this version on this dataset can't be pruned
```

Before, each incremental chose afresh from the tree, so one after the
tree grew past a direct-mode threshold, or with a chunk-only flag, mixed the
dataset's modes.

An interrupted `--incremental` upload resumes with the same `--incremental
--prev-manifest` and `--resume`, or with `cargoship resume <upload-id>`. Either
resume judges the version it builds on again, and the resume state records no
trust, so pass again the `--trust-manifest-key` or `--trust-plaintext-manifest`
the upload was started with: `cargoship resume` takes both since v0.55.0
([#2620](https://github.com/scttfrdmn/cargoship/issues/2620)). Since
v0.52.0 a resume whose `--incremental` or `--prev-manifest` disagrees with the
upload's exits `2`; see
[What a resume keeps](/guides/resuming#what-a-resume-keeps). A resume also
keeps the encryption it started with, so when a check above refuses one, it
can't pass another `--kms-key-id` or drop `--incremental`. Other than with
`--trust-plaintext-manifest`, the way past is to start over with
`--force-restart`, and the refusal says so.

For a dedicated sync workflow (including delete tracking), see
[Incremental sync](/guides/sync).

## Cost tracking

Tag an upload to a project so it counts against that project's budget, and its
estimated spend rolls up in reports:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ --project genomics-2026
```

The budget is checked before anything is uploaded; `--ignore-budget` skips the
check. It is checked against what the upload stores: with `--incremental`,
only the new and changed files
([#2609](https://github.com/scttfrdmn/cargoship/issues/2609)). A global ceiling (`budget set --global`) applies with or without
`--project`. `--tag key=value` adds labels to the cost record, and has no effect
without `--project`. See [Budgets & quotas](/guides/cost/budgets) and
[Cost management](/guides/cost/management).

## If the upload is interrupted

Re-run the same command to resume. In a script, add `--resume`: without a
terminal to ask, a re-run starts a new upload instead. Ctrl-C or `SIGTERM` saves
the resume state and exits `130` or `143`. See
[Resuming interrupted uploads](/guides/resuming).

## Files that change during the upload

CargoShip doesn't snapshot the source. It checks each file again once it has
read it, and since v0.53.0
([#1766](https://github.com/scttfrdmn/cargoship/issues/1766)) a file that
vanished, was replaced, or changed on each of its reads is **left out**:

- The upload stores and records every other file and writes its manifest,
  which doesn't list the files it left out.
- It names each on stderr, and in `--json`'s `skipped_files` (`path`,
  `reason`: `vanished`, `replaced` or `changed`, and `detail`), and exits `1`.
  That exit `1` means "stored without these files", not "nothing stored".
- Running the upload again stores them, if they hold still then. A file that
  is written all the time, such as a live database, VM image or log, is left
  out every time: back it up from a filesystem snapshot, or pause its writers
  ([Backing up live data](/guides/backing-up-live-data)).
- An upload that leaves out more than half of its files fails and writes no
  manifest, since a source unmounted while the upload reads it looks the same.

[What is and isn't backed up](/intro/data-safety#files-that-change-during-the-upload)
has the detail: what is checked, on which platforms, and what earlier releases
did.

## JSON output for scripts

`--json` prints one JSON object on stdout when the upload ends. Everything else
(progress, notices, prompts and log lines) goes to stderr, so a script can read
the new upload's ID without parsing the progress lines:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ --json
```

```json
{
  "upload_id": "20261201-544576f6b3d80e29",
  "bucket": "my-bucket",
  "prefix": "archives",
  "manifest_key": "archives/uploads/20261201-544576f6b3d80e29/manifest.json.gz",
  "files": 2,
  "bytes": 13,
  "chunks": 0,
  "direct": true,
  "storage_class": "STANDARD",
  "skipped": {
    "symlinks": 0,
    "special": 0,
    "restore_temp_files": 0
  }
}
```

`direct` says whether the files were stored one object each, and `skipped` counts
the entries not scanned: symbolic links inside the tree, special files, and
since v0.55.0 [a stopped restore's temporary files](/intro/data-safety#a-stopped-restore-s-temporary-files),
which no upload stores. An `--incremental` upload with nothing to upload prints
`"unchanged": true` and an empty `upload_id`. An upload that
[left files out](#files-that-change-during-the-upload) prints this result too,
with `skipped_files`, `error` and `exit_code` set, and exits `1`. A failure
prints `{"error": …, "exit_code": …}` instead, with the same exit code as
without `--json`. So a script that sees exit `1` checks for `skipped_files`
before it treats the upload as failed; the
[`--json` result](/reference/commands/upload#the-json-result-upload-sync)
reference has an example, and lists every field.

## Best practices

::: tip
- **Estimate first** for large datasets: `cargoship estimate ./my-data --show-comparison`.
- **Let the region resolve itself**: CargoShip uses `--region`, then `AWS_REGION`
  or your profile, then the bucket's own region.
- **Pass `--resume` in scripts** so a re-run after an interruption resumes.
- **Leave shard count on auto** unless benchmarking — it's tuned to your workload.
- **Turn on `--enable-dedup`** only when you expect duplicate files; it costs a hash pass.
- **Keep per-file checksums on** (the default) so `verify --deep` and restore can
  confirm per-file integrity; only add `--no-file-checksums` when speed wins.
- **Tag `--project`** from day one so cost reporting is meaningful later.
- **Use `--json`** in scripts that need the upload ID, and `--quiet` in cron;
  keep the progress UI for interactive runs.
:::

## See also

- [upload vs. create upload](/guides/upload-vs-create-upload) — which command to use.
- [Resuming interrupted uploads](/guides/resuming).
- Reference: [`upload`](/reference/commands/upload).
