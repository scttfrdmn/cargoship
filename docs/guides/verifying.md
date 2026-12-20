# Verifying integrity

`cargoship verify` checks an upload at three depths, described under "Three
levels" below. Plain `verify` and `--quick` read only the manifest, and HEAD a
few data objects. Only `--deep` reads the data:

- **Plain `verify` checks the manifest.** It downloads the manifest
  (its size grows with the number of files) and confirms it is internally consistent: shard counts, file counts
  and size totals agree, and no metadata is missing or malformed. It doesn't
  download or hash any stored data. For a plaintext manifest it HEADs up to
  three of each version's data objects, to see how they are stored. When S3
  has no object at one of those keys, nor at any other key a read looks for
  it at, `verify` names the key and fails, since a restore of it fails
  ([#2133](https://github.com/scttfrdmn/cargoship/issues/2133)). It can't tell
  you whether any other chunk in S3 is missing, nor whether one is corrupted
  or replaced. A pass means the manifest is consistent, not that the data is
  intact.
- **`verify --deep` checks the data.** It re-downloads the stored objects and
  re-hashes them against the checksums recorded at upload time. This is the only
  check that proves the bytes in S3 are the bytes you uploaded.

The full flag list lives in the [command reference](/reference/commands/inspect).

```bash
cargoship verify S3_URL
```

## What plain verify checks

The manifest records every file, the chunk that holds it, and per-shard and
upload-level totals. Plain `verify` re-derives those relationships from the
manifest alone and confirms they still hold:

- the manifest parses and is the expected version,
- shard counts, chunk and file references, file counts and byte totals agree,
- no metadata entries are missing or malformed,
- no file of the dataset is at a path that other files are under, such as a
  file `d` beside `d/x.txt`. A restore can't write both. One version can hold
  such a pair when a `dataset prune` compacted it from a chain merged before
  [#2195](https://github.com/scttfrdmn/cargoship/issues/2195), and the error
  names the file. Before, `verify --deep` passed it. Since v0.54.0, when the
  version records that its source ignores case, and no version the dataset
  holds files of records that its source keeps case, a file `dir` beside
  `Dir/x.txt` is such a pair too, and so is `ä` beside `Ä/x.txt`, as a restore
  to a destination that ignores case refuses them
  ([#2297](https://github.com/scttfrdmn/cargoship/issues/2297)). A source that
  holds two such names in one directory, as NTFS can hold `straße` beside
  `strasse/`, records that it keeps case, so its names, and those of a dataset
  that holds its files, are compared exactly. A version written before v0.54.0
  records nothing of its source. When it is the version checked, its names are
  compared with case, as before. When it is an older version, the checked
  version's answer stands, so `verify` still fails a `Dir/x.txt` that such a
  release's sync kept beside `dir`,
- which checksums the manifest records. It warns when it records none, because
  then `--deep` has nothing to check the data against,
- for a plaintext manifest, that the few data objects it HEADs are there (see
  [A plaintext manifest beside KMS-encrypted data](#a-plaintext-manifest-beside-kms-encrypted-data)
  below).

It doesn't compare any checksum with stored data. Because it reads only the
manifest and a few object heads, it finishes in seconds even for a
multi-terabyte upload. For a version
written by `sync`, it checks the manifest of each version in the chain, and
`--deep` verifies the merged dataset that version restores.

```bash
cargoship verify s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718
```

```
📥 Downloading manifest: s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/
✅ Manifest downloaded successfully
   Manifest form: plaintext (not authenticated), s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/manifest.json.gz

🔍 Validating manifest integrity...
   Mode: Full validation (all checks)

✅ Validation: PASS

📊 Dataset Summary:
   Upload ID:        20260721-a1b2c3d4e5f60718
   Total Files:      4 files
   Total Size:       37 B
   Storage:          direct (one object per file)
   Checksums:        sha256 for 4 of 4 files

✅ Manifest is consistent and describes 4 files
   💡 Run with --deep to download each file's object and check it against its sha256 checksum
```

That run was against a small [direct upload](/intro/how-it-works#small-uploads-direct-mode),
which has no chunks or shards: each file is its own object, with its own
checksum, and `Checksums` says how many files have one. A chunked upload's
summary shows `Total Shards` and `Total Chunks` as well, and its `Checksums`
line counts chunks too, for example `sha256 for 186 of 186 chunks (per frame),
9,914 of 9,914 files`: a framed chunk records a checksum per frame rather than
one for the whole object, and `--deep` checks either. A shard with no chunks
is normal when an upload has fewer chunks than shards. `Manifest form` says which manifest was read: a plaintext
manifest isn't signed, so `verify` (even `--deep`) proves the data matches *that*
manifest, not that the manifest is the one written at upload. An
`--encrypt-manifest` manifest is authenticated by its KMS key.

When a check fails, `verify` prints the specific error with the field, expected
value, and actual value, then exits non-zero:

```
❌ Validation: FAIL

❌ Errors: 1
   • Shard count mismatch
     Field:    shard_count
     Expected: 10
     Actual:   9
```

## Three levels: quick, full, deep

`verify` runs at three depths, trading cost for assurance:

- **`--quick`** checks the manifest's version, metadata and shard counts only. Use
  it as a cheap smoke test.
- **Full** (the default) runs every manifest check above. It reads only the
  manifest, so it finishes in seconds whatever the upload's size, and it reads
  none of the stored data.
- **`--deep`** performs **data-level** verification: it re-downloads every stored
  object and recomputes its SHA-256, comparing against the checksums recorded at
  upload time, then reads each chunk's files and checks each one. This is the
  only level that catches bit-rot or tampering in the stored data itself. A
  corrupted or missing object fails the check and exits non-zero. Because it
  transfers the archive data, it incurs GET requests and egress, so run it
  periodically for long-term archives rather than on every check.

```bash
# Cheap metadata smoke test
cargoship verify s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 --quick

# Data-level integrity — re-download and re-hash the stored bytes
cargoship verify s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 --deep
```

A passing deep verify of the same direct upload ends like this:

```
🔬 Verifying per-file content checksums...
📊 File Verify: 4 OK, 0 covered by chunk digest, 0 corrupted, 0 missing, 0 unverifiable (of 4 files)
✅ Deep verification PASS — 4 files match the manifest, each verified by its own checksum against its own stored object
```

Deep verify uses the per-file checksums recorded at upload time when they are
present (on by default for `upload` and `sync`; opt out with
`--no-file-checksums`, which the `ghostship` agent deliberately does not offer).
When a file has no checksum of its own, it is verified through its chunk's digest
instead and reported as **covered by chunk digest** — a pass, since a matching
chunk digest proves the bytes, but one that localises corruption to a chunk rather
than to a single file. A file is only **unverifiable**, and only then a failure,
when nothing recorded vouches for its bytes.

Chunk-level checksums are checked regardless. For the full mechanics and the three
outcomes, see the [Integrity model](/project/integrity).

An object in GLACIER, DEEP_ARCHIVE or an INTELLIGENT_TIERING archive tier can't be
read until it is restored, so
`--deep` can't check it. It reports the object as **ARCHIVED** (counted
separately from missing and corrupted) and the verification fails, because nothing
in that object was read. Restore it (`cargoship restore` requests the retrieval),
then run `verify --deep` again.

### Files an old balance moved

A `balance` of a release from v0.31.0 to v0.51.1 of a version that `dataset
prune` compacted could store another version's bytes under a file's name
([#1930](https://github.com/scttfrdmn/cargoship/issues/1930)): it read the
file from the first chunk with the ID of its own, and a compacted version holds
a chunk 0 of each version it merged. It stored those bytes under a digest of
the chunk it built, so with no per-file checksum (`sync` before v0.38.0, or
`--no-file-checksums`) the chunk and file checks above pass it, and `restore`
restores the other version's bytes.

Since v0.52.0 `--deep` checks each file such a balance moved, in each version's
manifest as stored: an entry that names a `chunk-rebalance-*` chunk and records
no origin (`rebalanced_from`), as no balance before v0.52.0 records one
([#1940](https://github.com/scttfrdmn/cargoship/issues/1940)). Each is judged
in this order:

1. **When it was balanced, against the compaction.** A version balanced while
   it named only its own chunks can't hold another version's bytes, and is
   clean without reading them. The `.pre-compact.bak` backup prune leaves
   beside a version it compacts is that version's manifest from before the
   compaction. When it names the balance's chunk, the balance came first, and
   the file is clean. When it doesn't, the balance came after the compaction,
   and the file is at risk. A file in a chunk of a version prune merged into
   this one is judged the same way, by that version's backup. The backup's
   content decides, not when it was stored, so a copy of the archive (`aws s3
   sync` or `cp`, rclone, s5cmd, S3 Batch Operations, a change of storage
   class) changes nothing. An incremental version was never compacted, and is
   clean. So is a full version with no backup, such as one a `sync --force`
   stored. A full version with a backup is judged by it, though its manifest
   names only its own chunks: a balance from v0.31.0 to v0.51.1 of a compacted
   version could drop the other versions' chunks it read files from. A backup
   is a copy of the manifest as stored, so a version written under another
   prefix and moved has a backup that records that prefix. A chunk key it
   names matches the file's when the two are equal relative to the prefix
   each manifest records, or name the same object, as a full key that a
   release before v0.42.0 recorded does. A version
   a release before v0.44.0 stored at `<prefix>//uploads/` (at a bucket root,
   `/uploads/`) can also have a backup there: a prune before v0.52.0 left one
   there, and a later prune stores one at `<prefix>/uploads/`. With two, a
   balance is clean only if a backup of the plain manifest names its chunk.
2. **The chunk's mark.** A balance of v0.52.0 or later stores the user
   metadata `cargoship-rebalance: by-key` on each chunk it builds of files that
   each record their origin. A chunk with it is clean, though an older prune
   dropped the origins when it merged the version.
3. **The content.** The file's per-file SHA-256, or for a duplicate its
   original's, vouches for it. With none, it is compared with its copy in the
   chunk it came from: the version's chunk, not a balance's, that lists its
   path with a member of its size and mtime. The mtime matches to the second:
   the archiver's tar header holds it rounded to the nearest second, so the
   two may be up to a second apart, either way.

What is left is reported under `🔎 Files a balance before v0.52.0 moved`:

- **MISBALANCED**: its bytes differ from its checksum, or from its copy in its
  original chunk, or its size from its entry's. Restoring it restores those
  bytes.
- **UNRESOLVED**: it is at risk, and nothing vouches for it: no checksum, and
  no stored chunk holds it with its size and mtime (the balance deleted the
  chunk it vacated), or two hold it with different bytes, or a chunk it needs
  is archived and not restored.

Either fails `--deep` with `❌ Balanced files FAIL`, exit `1`, and names the
command for each failing version:
[`cargoship balance <version> --repair`](/guides/inspecting#repairing-what-an-older-balance-moved-repair-since-v0-52-0).
`--repair` points each MISBALANCED file whose original chunk still holds its own
bytes back at that chunk. It is a dry run until `--execute`. Until you run it,
`dataset prune` and `delete` refuse that version, their dry runs too, exit `1`,
with nothing changed (since v0.54.0: a release before it doesn't check, so stop
any scheduled prune or delete that one runs). Since v0.54.0 `balance
--execute` refuses it too, until it is repaired
([#2450](https://github.com/scttfrdmn/cargoship/issues/2450)); don't balance it
with a release before, which can remove those chunks. For a file it can't repair, if the source still holds the file,
`sync --force` stores a full version with its own bytes. If the bucket has S3
Versioning, the manifest's noncurrent version from before the balance names the
original chunks, as a last resort.

A file whose order can't be told, and that nothing vouches for, is a warning,
`⚠️  order unknown: N moved files`, with exit `0`. But since v0.54.0
`dataset prune` and `delete` refuse its version, as they refuse a failing one,
until you pass them `--accept-unresolved`
([#2432](https://github.com/scttfrdmn/cargoship/issues/2432)), and so does
`balance --execute`
([#2450](https://github.com/scttfrdmn/cargoship/issues/2450)). A prune that
merges such a file into a later version's compaction then records it in that
compaction's `rebalance_check.unresolved`. Without that record, the merged
entry would read as clean. Its order can't be told
when the backup of a version that names other versions' chunks is gone, or
when a backup is stored but can't be read: it is gone by the time it is read,
it is archived, or it isn't a manifest. Such a backup clears nothing, though
another backup can still show the file at risk. The remedy is the same. A
backup a lifecycle rule moved to an archival class, such as GLACIER or
DEEP_ARCHIVE, is named, with `⚠ the compaction backup s3://… is in the GLACIER
storage class and can't be read until it is restored`: restore it (S3
`RestoreObject`; `cargoship restore` doesn't restore it), then run `verify
--deep` again. Once you accept such files as they are,
`balance --repair --execute --accept-unresolved` marks the version checked,
recording them as unresolved, so they aren't checked again. `verify --deep`
still reports the files a version's mark records, as
`accepted as unresolved, as they are: …` with a `⚠️  accepted as unresolved`
warning, exit `0`.

When the check of a file's content needs a chunk that is archived and not
restored, `dataset prune` and `delete` name the chunk, and say to restore it
first. Restored, the check reads it, and may clear the file or repair it.

Two cases read as clean, with no per-file checksums and the backup gone:

- a version prune compacted, balanced by such a release, then merged into a
  later version by another prune;
- a full version prune compacted that a balance from v0.31.0 to v0.51.1 left
  naming only its own chunks. Nothing in it shows it was compacted, so the
  check can't tell it from a full version never compacted.

Where a checksum exists, `--deep` still finds wrong bytes. A manifest marked
checked (`rebalance_check`) isn't checked again.

The check adds requests to `--deep` only for the files such a balance moved,
and reads data only for those the order and the mark don't clear:

- None for an incremental version whose manifest names only its own chunks.
- Otherwise, two HEADs of the `.pre-compact.bak` beside each upload a moved
  file's chunk is under, one at `<prefix>/uploads/<id>/` and one at
  `<prefix>//uploads/<id>/` (at a bucket root, `uploads/<id>/` and
  `/uploads/<id>/`), and a GET of each one stored. So a full version that names
  only its own chunks costs two HEADs. One that a release before v0.44.0
  stored under `s3://bucket//prefix`, and so records the prefix `/prefix`,
  costs a third, at `/<prefix>/uploads/<id>/`, where a prune of such a
  release left its backup
  ([#2144](https://github.com/scttfrdmn/cargoship/issues/2144)).
- For each moved file the order doesn't clear, a HEAD of its chunk, for the
  mark.
- For each one the mark doesn't clear either, a GET of its chunk, and with no
  per-file checksum, of each chunk that lists its path. Each chunk is read
  once, where restore reads it. A chunk at the `<prefix>//uploads/` key a
  release before v0.44.0 stored an archive at is asked for at
  `<prefix>/uploads/` first, so its HEAD and its GET each cost one more
  request, answered 404.

### A plaintext manifest beside KMS-encrypted data

An encrypted manifest (`--encrypt-manifest`) is authenticated by its KMS key.
Nothing authenticates a plaintext one. When an upload's data is stored under a KMS
key, CargoShip stores its plaintext manifest under the same key (since v0.44.0).
Storing an object under the key takes the right to use the key. So `--deep` checks
how each version's plaintext manifest is stored against how that version's data is
stored. Since v0.51.0 it fails when the manifest isn't stored under the data's key:
someone who can write to the bucket, but can't use the key, may have replaced an
encrypted manifest with it, for example to leave a file out. `restore` (and the
DVC remote, which runs it), `restore jobs download`, `download`,
`browse` and the archive shell's `get`, `cat` and `head` refuse such a manifest
the same way, and write nothing from it. Since v0.52.0 `sync` and `ghostship
run` also refuse to build a new version on one
([#1629](https://github.com/scttfrdmn/cargoship/issues/1629)), and so does
`upload --incremental` on its `--prev-manifest`'s chain
([#1652](https://github.com/scttfrdmn/cargoship/issues/1652)): that version
wouldn't restore.

Since v0.52.0 this covers every plaintext manifest of the chain a version
resolves to, and the one read above all
([#1615](https://github.com/scttfrdmn/cargoship/issues/1615)). Each is checked
against the data it decides: the first of its own data objects that's found, or
for a version that stores none (one that records only deletions), the data of the
version before it. When `dataset prune` compacted such a version, it names the
pruned versions' objects, and is checked against those
([#2495](https://github.com/scttfrdmn/cargoship/issues/2495)). CargoShip looks
for up to three objects of each version, each
at its `p//uploads/…` key too (an archive synced to a trailing-slash prefix before
v0.44.0 is stored there, [#1105](https://github.com/scttfrdmn/cargoship/issues/1105)).
A version none of whose objects is found, because they were deleted or because
S3 refuses a HEAD of a missing object to a reader without `s3:ListBucket`,
doesn't block the read, unless a version sealed over plaintext ones is above it
([#2569](https://github.com/scttfrdmn/cargoship/issues/2569), below). The check moves on to the version before it, and when no
data under a KMS key is found there either, the manifest is checked against each
object read of that version. Before, a version was checked only against the objects under
its own `uploads/<id>/`, so a planted manifest that named no data of its own
passed, though it decided which of its ancestors' files were read. A version
that changed the KMS key is checked against its own data's key, so a chain
synced under one key and then another still reads. So does one pruned after the
change ([#1618](https://github.com/scttfrdmn/cargoship/issues/1618)). The
version `dataset prune` rewrites self-contained names the pruned versions'
objects, which are stored under the old key, and their manifests are gone. A
version whose manifest is stored under the key of its own data, or is
encrypted, is trusted for the objects of other versions it names. Any other
version that names them is checked against their key, so a planted manifest
still can't. A version whose only data is the pruned versions' objects, as a
compacted deletion-only version's is
([#2495](https://github.com/scttfrdmn/cargoship/issues/2495)), isn't trusted for
them: none of them is its own, so each one read is checked against how its
manifest is stored. A version that changed the KMS key, none of whose own
data under a KMS key is seen, because its objects are missing or S3 refuses
their HEADs (as it does for a missing object to a reader without
`s3:ListBucket`), is checked against the older version's data, under the other
key, and isn't trusted. The refusal says none of its own data under a KMS key
was seen, and why ([#2570](https://github.com/scttfrdmn/cargoship/issues/2570)),
so check those objects and the reader's permissions before passing
`--trust-plaintext-manifest`. If they are missing, store them again under the
key its manifest records, or write a full version (`sync --force`); if no one
you know deleted them, treat the dataset as tampered with. A version linked to
one that records another dataset is refused as well, whatever its manifest's
form.

A version that names no data at all and records a KMS key for its data is
checked against how its own manifest is stored, not against the data before it
([#2194](https://github.com/scttfrdmn/cargoship/issues/2194)). It is trusted when
its manifest is stored under a KMS key, as a writer that can't see the data
trusts one. A deletion-only sync after a key change writes such a version: its
manifest records the new key and is stored under it, and the data before it is
under the old key. Before, it was checked against that old key and refused, and
every reader and every later sync refused the dataset. A manifest that names no
data and is stored under the bucket's SSE-S3 default, or that records no KMS key,
is still checked against the data before it, and so is one over a version
`dataset prune` compacted, against the pruned objects
([#2495](https://github.com/scttfrdmn/cargoship/issues/2495)). A genuine one
is refused this way: a dataset synced without `--kms-key-id` stores its
manifests under the bucket's default encryption, so once that default changes,
a sync that only deleted files stores a version that names no data and records
no key under the new default. If that is how the refused version was written,
pass `--trust-plaintext-manifest`, or run the next sync with `--force` to
upload every file as a full version that doesn't build on it.

A plaintext version that builds on a version whose manifest is encrypted is
checked against that version's data, not against its own
([#2232](https://github.com/scttfrdmn/cargoship/issues/2232)). Its own data, or
its manifest, stored under some KMS key shows only that its writer could use
that key, and anyone who may write to the bucket may use the AWS managed
`aws/s3` key. No CargoShip writer stores such a version since v0.52.0, so one
stored under another key than the encrypted version's data is refused. One
written before the v0.52.0 release gets a warning instead: an
`upload --incremental` without `--encrypt-manifest` after a key change stored
it that way. No version is trusted for the objects of an encrypted version it
names, since a prune can't compact an encrypted chain. A writer that can't see
the data checks such a version by the key the encrypted version records.

Plain `verify` and `--quick` read no data, so they can't refuse the manifest.
They read how the data is stored, with HEAD requests, and warn when `--deep`
would refuse the manifest. From the version read down its chain, they HEAD
each version's first data object, or, when S3 has no object there, each of up
to three of its objects, until one is there. They stop at the first one stored
under a KMS key, and only then HEAD the manifest object too. Below a version
sealed over a plaintext one, they go on, past data under the key it is sealed
under, down to the first encrypted version, since each key there must be that
key ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). So must the
key each version's manifest records for its data, when it names one: data under
the seal key whose manifest records another key is a change of key between the
two, which `verify` reports as not trusted and every read refuses unless both
keys are trusted ([#2575](https://github.com/scttfrdmn/cargoship/issues/2575)).
A recorded alias is judged by the key it names now, resolved with one
`kms:DescribeKey` for each alias; when that is denied, or the alias isn't
found, `verify` notes the alias and judges the version as before, unless S3
dates that version's data after its manifest, which isn't stored under that
data's key: that data then shows no key, and the seal key needs
`--trust-manifest-key`, or the role `kms:DescribeKey` on the alias, even when
a version further below has its data under the seal key
([#2562](https://github.com/scttfrdmn/cargoship/issues/2562)). When it
fails for any other reason, the version is `not checked`: for a retry to get
past when KMS or the network may not repeat the failure (a throttle, a 5xx, a
timeout), and otherwise once what the failure names is fixed. Data there stored outside KMS since
v0.52.0 while its manifest records a KMS key, an alias included, resolved or
not, shows no key either, and is `not checked` as below. Data there under the
seal key is judged by its version's own check too, which HEADs that version's
manifest. Data whose manifest that check refuses doesn't vouch for the seal
key: the seal key then needs `--trust-manifest-key`, even when
`--trust-plaintext-manifest` gets past the check
([#2562](https://github.com/scttfrdmn/cargoship/issues/2562)). That is up to
two more HEADs for each plaintext version below the first encrypted one, one
of its data and one of its manifest, until a full version, or a
`dataset prune` that compacts those versions, shortens the chain. They go on
past a HEAD there that fails, or data stored over, too, which shows no key,
under a KMS key when its manifest records no key (unless the manifest is
stored under that key, #2562) as outside one: `verify` then says `Manifest storage: not checked`,
naming the version below whose data's key wasn't shown, and `--deep` and every read refuse
the manifest whatever is trusted, as no flag can name that key
([#2541](https://github.com/scttfrdmn/cargoship/issues/2541)). A version there
none of whose objects they look for is there, or whose HEADs S3 refuses, shows
no key either, and anyone who may delete objects can make a version so: since
[#2569](https://github.com/scttfrdmn/cargoship/issues/2569) `--deep` and every
read refuse the sealed version whatever is trusted, and plain `verify` says
`Manifest storage: not checked`, naming that version, beside a
`❌ Data object missing` line for each of its objects that is missing. Store
the missing objects again under the KMS key their version's manifest records
(when it records none, under the dataset's key, and its manifests too unless
they are stored under it already), and it reads with no flag.
Or write a full version (`sync --force`): the new version reads with no flag,
and the sealed version is still refused, as is a read that selects it. A HEAD
that S3 refused of the
sealed version's own data is `not checked` too when that version is the one
`verify` reads; when it is an older one, `verify` doesn't say so yet
([#2557](https://github.com/scttfrdmn/cargoship/issues/2557)). A version there
that names no data and records a KMS key, as a sync that only deleted files
writes one, takes a HEAD of its manifest: stored under the key the version is
sealed under, it counts as data under that key, and they go on below it
([#2501](https://github.com/scttfrdmn/cargoship/issues/2501)). So a move to a new
key by a sync that only deleted files is a change of key, which needs both keys
trusted. A version that stores no data of its own takes no HEAD of data, unless
`dataset prune` compacted it: then they HEAD the pruned versions' objects it
names, as its own ([#2495](https://github.com/scttfrdmn/cargoship/issues/2495)),
and one found missing fails `verify` as below. A plaintext version that builds on
one whose manifest is encrypted is judged by the key that version's envelope
is sealed under as well, as `--deep`, `dvc`, `list` and `info` judge it,
with a HEAD of its manifest, whatever the HEADs of its data found: missing,
refused or failed. When the key isn't trusted, `verify` says the manifest is
not trusted, beside any data object missing; a trusted key's note shows
there too ([#2421](https://github.com/scttfrdmn/cargoship/issues/2421),
[#2464](https://github.com/scttfrdmn/cargoship/issues/2464)). When a HEAD
failed as well, each such HEAD's error is on a line of its own after that,
`Manifest storage: not fully checked:`
([#2505](https://github.com/scttfrdmn/cargoship/issues/2505)). That line, and a
`Manifest storage: not checked:` line for a HEAD that failed with nothing
refused, says to run the command again where a failure S3 or the network may
not repeat stopped the check. A HEAD S3 refused gets no such advice, and nor
does a version left unchecked for data below a sealed one that wasn't seen or
was stored over, which stays so: those lines, and the refusals of `--deep` and
of a read, name the ways out instead, storing the data again or writing a full
version. For a HEAD S3 refused, they name first what a reader needs when the
objects are there: `s3:GetObject` on them, and `kms:Decrypt` on their key to
read them. A
read refused for a plaintext version beside such a version says, after the flag
it names, that the rest is unchecked whatever is trusted. A version
refused for its data found outside KMS, as stored over or by how its manifest
is stored ([#2397](https://github.com/scttfrdmn/cargoship/issues/2397)),
doesn't end the HEADs: they go on below it as they would past data outside
KMS, to name what is missing there. A HEAD there that fails ends them, and is
on the `not fully checked` line too
([#2527](https://github.com/scttfrdmn/cargoship/pull/2527)), or, when the
refusal was trusted on request, on the `not checked` line. Each HEAD that
failed is said once, though two versions' checks stop at it
([#2557](https://github.com/scttfrdmn/cargoship/issues/2557)). The exit code reports the
manifest's consistency, and, since v0.52.0, each data object those HEADs found
missing: S3 answered not found at its key and at every other key a read looks
for it at, so `verify` prints `❌ Data object missing: s3://…` and fails
([#2133](https://github.com/scttfrdmn/cargoship/issues/2133)). Before, it said
`Manifest storage: not checked: HEAD s3://…` and passed. A
HEAD S3 refuses doesn't show that the object is gone, since S3 refuses a HEAD
of a missing object to a reader without `s3:ListBucket`, so it is still
`Manifest storage: not checked`, and the exit code is left alone. Only `--deep`
checks the older versions' manifests, and every data object.

A manifest written before v0.44.0 was stored under the bucket's default
encryption, so it can't be checked this way, and gets a warning instead. If you
know a refused manifest is genuine, pass `--trust-plaintext-manifest`. One
written after the v0.44.0 release by an older CargoShip, or rewritten by hand,
is an example, as is one a sync without `--kms-key-id` that only deleted files
wrote after the bucket's default encryption changed, as above.

A framed chunk that records neither a whole-object checksum nor a checksum on
every frame is reported **STRUCTURE ONLY**. `--deep` checks that its frames tile
the object and each starts with a zstd header, but it has no checksum to compare,
so it doesn't count the chunk as OK. That alone doesn't fail the check. Its files
pass only by their own checksums, and any without one are unverifiable.

Add `--verbose` for per-error and per-warning detail. As with `info`, address the
upload by its S3 URL or by `--bucket`/`--prefix`/`--upload-id`. `-r`/`--region` is
rarely needed: the region comes from `AWS_REGION` or your profile, else the
bucket's own.

Give several URLs to verify several uploads in one run. `verify` checks each of
them in turn, all of them whatever any one finds, and exits `1` if any fails. It
logs each failure, and then which uploads failed, as it logs any command's
error. An upload given twice is verified once, with a warning. It parses every
URL before it reads any upload, so a malformed one exits `2` with nothing
checked. The flags apply to each URL, and a flag that disagrees with one is a
usage error.

```bash
cargoship verify s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 \
  s3://my-bucket/archives/uploads/20260722-e5f6a7b8c9d0e1f2 --deep
```

## Exit codes & CI

`verify` is designed to gate automation. It sets a clear exit code:

| Code | Meaning |
|------|---------|
| `0`  | All checks passed |
| `1`  | Verification failed (errors found, in any upload given) |
| `2`  | Bad invocation — unknown flag, no bucket or upload ID, an invalid S3 URL |

A failed check is `1`, not `2`: the command ran correctly and the answer was
"this archive does not match". `2` means the command line itself was wrong, so
retrying it will not help. See [Exit codes](/reference/exit-codes) for the
CLI-wide contract.

That makes it a drop-in step in scripts, cron, and CI pipelines:

```bash
cargoship verify s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 --deep \
  || { echo "archive data check failed" >&2; exit 1; }
```

It's a good gate to run immediately after an upload, before a restore, and on a
schedule for compliance or audit requirements. For an audit that has to show the
data is intact, use `--deep`: a plain or `--quick` pass says nothing about the
stored bytes.

## Best practices

::: tip
- **Run `--deep` right after upload** to catch an incomplete or corrupted
  transfer while the source data is still around.
- **Run plain `verify` before a Glacier restore** so you don't pay to thaw data
  whose manifest is broken. It reads no data, so it works while the chunks are
  still archived; `--deep` doesn't.
- **Schedule a periodic `--quick` sweep** across critical uploads and alert on a
  non-zero exit. It catches a damaged or missing manifest cheaply, but reads no
  data.
- **Run `--deep` on a slower cadence** for long-term archives. It's the only
  level that detects bit-rot in the stored data, at the cost of GET requests and
  egress.
- **Use `--verbose`** when a check fails to see exactly which field diverged.
:::

## See also

- [Integrity model](/project/integrity) — what the byte-identity claim is and how
  `--deep` and verify-on-restore make it checkable.
- [Listing & inspecting uploads](/guides/inspecting).
- [Verify & restore it](/start/verify-and-restore) — the round-trip walkthrough.
- [Concepts: manifest](/intro/concepts#manifest).
- Reference: [Inspection & retrieval](/reference/commands/inspect).
