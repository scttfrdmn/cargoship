# Archive & Manifest Format Spec

This is the authoritative, versioned specification for the CargoShip on-disk and
on-S3 storage format. It is written for **tooling authors** — anyone building a
reader, mounting layer, verifier, or migration tool that must consume CargoShip
archives without running CargoShip itself.

The format is **open, transparent, and portable** by design. Every chunk can be
extracted with standard `tar` and `zstd`, every direct-upload object is the file
itself, and every upload is described by a gzip-compressed JSON manifest you can
parse with any language.

<a id="recovery-without-cargoship"></a>

**Recovering without CargoShip.** Standard tools (`gunzip`, `jq`, `tar`, `zstd`,
the AWS CLI) recover an upload whose manifest isn't encrypted, given read access
to its objects, and `kms:Decrypt` on the key for SSE-KMS objects. Objects in
GLACIER, DEEP_ARCHIVE or an INTELLIGENT_TIERING archive tier must be restored
first (`s3:RestoreObject`), which can take hours. An `--encrypt-manifest`
manifest also needs its KMS key and an AES-256-GCM decrypt (see
[Encryption](/reference/format/encryption)).
[Manual extraction](/reference/format/archive-layout#manual-extraction-with-standard-tools)
gives the steps.

::: tip This spec describes the wire format, not the CLI
For command behavior and flags, see the [Command reference](/reference/commands/upload).
For the conceptual model behind chunks and shards, see
[How it works](/intro/how-it-works). This page is the contract that governs the
bytes and JSON on S3.
:::

## The seven pages

| Page | Covers |
|------|--------|
| [Archive layout & shard keys](/reference/format/archive-layout) | The `tar`/`.tar.zst` container, the S3 key scheme (including the `writers/` segment and the direct-upload `files/` layout), upload IDs, shard assignment, and per-object S3 metadata. |
| [Compression](/reference/format/compression) | The content-adaptive zstd level table, the plain-`.tar` fallback, and how a reader detects which applies. |
| [Manifest schema](/reference/format/manifest) | Every struct in the manifest JSON — `Manifest`, `FileEntry`, `ChunkEntry`, `ShardEntry`, and all optional metadata blocks — with exact field names, types, and JSON tags. |
| [Encryption](/reference/format/encryption) | The `EncryptionMetadata` block, S3 server-side data encryption, and the KMS-envelope-encrypted manifest wrapper. |
| [Split files](/reference/format/split-files) | The `{path}.part{N}` naming and `CARGOSHIP.*` PAX records used when a single large file spans multiple chunks. |
| [Reading archives (Go)](/reference/format/library-api) | Using the `github.com/scttfrdmn/cargoship/pkg/manifest` package to parse manifests, query files, and extract from chunks. |

## Format versioning

The format version is carried in the manifest's top-level `version` field. It is
independent of the CargoShip product version. The current format version is
**2.3**.

The format is **additive**: every field is either part of the core or an
optional (`omitempty`) block, and the reader ignores fields it does not
recognize. There is one format, not a family of parsers; the `version` string
records which optional capabilities a given manifest may use, and would only
change its major digit for a genuinely breaking change.

Since v0.58.0, CargoShip reads only what v0.58.0 and later releases write: the
[format floor](#format-floor-since-v0-58-0). A manifest of any version that an
earlier release wrote is refused.

| Format version | Status | Notes |
|----------------|--------|-------|
| `2.3` | **Current** — written since v0.51.0; read since v0.58.0 only with the format floor's marker | Adds `required_features`, the [format features](#format-features) a reader must understand, and the `direct` and `encrypted-manifest` feature names. |
| `2.2` | Refused since v0.58.0 | Added optional dataset-versioning identity (`dataset_id`, `version_ordinal`; `versioning` feature) on top of 2.1, and the optional `writer_id` (`writers` feature). |
| `2.1` | Refused since v0.58.0 | Added the optional random-access frame index (`format_features`, `ChunkEntry.frames`, `FileEntry.archive_offset`) on top of 2.0. |
| `2.0` | Refused since v0.58.0 | Core format. |

The version constant is defined in the source as:

```go
const (
	// ManifestVersion is the current manifest format version.
	ManifestVersion = "2.3"

	// FormatFeatureFrames marks a manifest whose chunks carry a random-access
	// frame index (#436). Must-understand.
	FormatFeatureFrames = "frames"

	// FormatFeatureDirect marks a direct upload: one object per file, no
	// chunks (#166). Must-understand.
	FormatFeatureDirect = "direct"

	// FormatFeatureEncryptedManifest marks a manifest stored
	// KMS-envelope-encrypted (--encrypt-manifest; #163). Must-understand.
	FormatFeatureEncryptedManifest = "encrypted-manifest"

	// FormatFeatureFloor is the format floor's marker (#3166): every
	// manifest v0.58.0 and later write. Must-understand.
	FormatFeatureFloor = "floor-v0.58"

	// FormatFeatureVersioning marks a manifest carrying dataset-versioning
	// identity (dataset_id, version_ordinal; #521). May be ignored.
	FormatFeatureVersioning = "versioning"

	// FormatFeatureWriters marks a writer-isolated upload (writer_id set;
	// objects under writers/<id>/; #520). May be ignored.
	FormatFeatureWriters = "writers"
)
```

### Format features

`format_features` lists the optional features a manifest uses.
`required_features` (format 2.3) repeats the ones a reader must understand to read
the manifest correctly: a reader that doesn't know one of those could misread the
manifest. Every name in `required_features` is also in `format_features`.

| Feature | Marks | A reader that doesn't know it |
|---------|-------|-------------------------------|
| `frames` | At least one chunk carries a random-access frame index (`chunks[].frames`, `files[].archive_offset`). | **Must refuse** the manifest. |
| `direct` | A direct upload: each file is its own object under `files/`, and the manifest records no chunks. | **Must refuse** the manifest. |
| `encrypted-manifest` | The manifest was stored KMS-envelope-encrypted. The marker is inside the envelope, in the decrypted manifest. | **Must refuse** the manifest. |
| `floor-v0.58` | The [format floor](#format-floor-since-v0-58-0): v0.58.0 or later wrote the manifest. Every manifest since v0.58.0 lists it. | **Must refuse** the manifest. v0.51.0 to v0.57.x refuse it with "this archive needs a newer cargoship". |
| `versioning` | Dataset-versioning identity (`dataset_id`, `version_ordinal`). | May ignore it. |
| `writers` | A writer-isolated upload (`writer_id`, keys under `writers/<id>/`). | May ignore it. |

A reader:

- **Refuses** a manifest whose `required_features` names a feature the reader
  doesn't know. CargoShip fails with "this archive needs a newer cargoship" (exit
  1) and names the feature.
- **Ignores** a name in `format_features` that it doesn't know.
- **Refuses** a manifest whose `required_features` doesn't list `floor-v0.58`,
  as one a release before v0.58.0 wrote (see
  [Format floor](#format-floor-since-v0-58-0)).

A new feature that changes how a manifest must be read goes in both lists, with a
minor version bump. One that only adds information goes in `format_features`
alone.

::: warning Protection starts with v0.51.0
Readers up to v0.50 check only the major version and ignore both lists, so they
read a manifest that needs a feature they don't know. A future feature that
those readers would misread still needs a major version bump.
:::

### Format floor (since v0.58.0)

CargoShip is alpha. v0.58.0, the alpha reset
([#3111](https://github.com/scttfrdmn/cargoship/issues/3111)), dropped the code
that read what earlier releases wrote. So v0.58.0 and every later release write a
marker, the format floor, in their data, state and config, and refuse anything
without it, everywhere they read it, with one fact:

```text
written by a release before v0.58.0
```

The fact follows the name of what was refused, and then the way on from that
kind, once; a refused read exits 1. A message that lists several refusals
states each way on once: one that more than one of them gives, or one that
a refusal it only counts gives, comes once after the list, as "for each one
a release before v0.58.0 wrote:" and the way on. Only a final manifest's way on is to restore the
data with that release and upload it again: "restore it with that release's
signed binary (still downloadable), then upload it again". The release that
wrote the data still reads it: its signed binary stays downloadable from the
[releases page](https://github.com/scttfrdmn/cargoship/releases). Each other
kind's way on is in the table below.

| What | The marker | Refused without it |
|------|------------|--------------------|
| A manifest: final, and encrypted, once decrypted | `floor-v0.58` in `required_features` (and so in `format_features`) | Every read of it: restore, verify, info, sync's previous version and the versions `sync --force` numbers after, an incremental upload's newest version, a resume's too (`upload --resume`, `resume`, `create upload --resume`), delete, prune, balance. A resume that reads the others under its prefix only for what they name, and removes none of it, warns of it, naming the object. The way on: restore it with that release's signed binary, then upload it again; before the next sync or agent cycle over its prefix, also remove its upload with that release's `cargoship delete` |
| An interrupted upload's partial manifest, encrypted too | `floor-v0.58` in `required_features`, as a final manifest | Every read of it: `upload --resume`, `resume`, delete, prune. The upload has no final manifest to restore, so the way on: "finish the upload with that release's signed binary (still downloadable), with `cargoship upload --resume` or `cargoship resume <upload-id>`, or delete it with that release's `cargoship delete`". `cargoship delete --allow-unreadable` deletes every object under its `uploads/<id>/` too |
| An encrypted manifest's envelope | `binding_version` 1 or later (identity binding, [#1426](https://github.com/scttfrdmn/cargoship/issues/1426)) | Before it is decrypted. The way on is a manifest's |
| Resume state, the parent snapshot beside it | `"format_floor": "v0.58"` | `resume`, an upload that resumes, and `resume list` and `resume clean` (but `clean <id>`, which removes it), which list or clean the rest first, and a `resume clean` that reads it again under the upload's lock. Each names the state file. `upload` and `create`, which pass over it, warn of it. The way on: `cargoship resume clean <id>` removes it |
| A restore job | `"format_floor": "v0.58"` | `restore jobs`, and a restore that continues a job. The way on: finish its restore with that release's signed binary, or remove the file |
| The manifest cache: an entry, a pending version, a last scan, a rewrites record | `"format_floor": "v0.58"` | Every sync cycle, `--force` too, before it uploads or writes anything. For one a later release wrote, upgrade cargoship: until then it refuses every cycle, `--force` too. Then move each file the refusal names as written by a release before v0.58.0 out of the cache directory. If the prefix still holds uploads a release before v0.58.0 stored, remove each with that release's `cargoship delete` too, after restoring what you need from it with that release: a cycle that may list the manifests there is refused while one can't be read, and a `--force` while the floor refuses one. Then run the `cargoship sync --force` the refusal gives |
| A fleet heartbeat (`writers/<id>/status.json`) | `"format_floor": "v0.58"` | `fleet status`, `fleet monitor` and its alert, and the dashboard's Fleet view. `delete`'s live-writer check, which only warns, warns of it. Each names the heartbeat, with the way on: upgrade the writer's agent, or, for a later release's, cargoship. The Fleet view names five, by writer ID, and counts the rest, which `fleet status` names |
| A config file (`.cargoship.yaml`) and a fleet config | the top-level line `format_floor: v0.58` | Every command that reads it. A config file that sets no key, as an empty one, needs none. The way on: add the line to it, a fleet config file given to `ghostship validate-config`, `sign-config` or `run --config` included. The signed config an agent pulls needs the line added, then to be signed again with `ghostship sign-config`, and published |
| The fleet config an agent last adopted, saved in its baseline (`~/.cargoship/fleet-baseline/`) | the config's `format_floor: v0.58` | `ghostship run`, which names the baseline file: remove it, and the next pull adopts the signed config as a first adoption, with no rollback check against the removed one. `ghostship validate-config --baseline FILE` too: add the line to that local copy |

A marker other than this release's is a later release's floor, refused with
"written by a later release than this one; upgrade cargoship to read it". So
is a manifest that needs a format feature this release doesn't know, or is a
newer major format version ("this archive needs a newer cargoship: …; upgrade
cargoship to read it"). No refusal of what a later release wrote says to
remove, move or clean it, or to fix access: the way on is to upgrade. No
delete or prune deletes an upload, whatever its flags, while a later
release's manifest is involved: the upload's own, final or partial, one in
the chain it builds on, one under its prefix, which may build on it, or one
in an upload root nested in its own, which `--allow-nested-uploads` deletes
with it. `--allow-unreadable`, `--allow-dependents` and
`--allow-nested-uploads` don't get past it. Nor does `--allow-nested-uploads`
get past a nested root it can't list, or, without delete's `--allow-unreadable`,
one whose manifest it doesn't read whole, marked with this release's floor:
either may hold a later release's upload. One a release before v0.58.0
wrote is known only by the marker it lacks, which a later format may lack
too, so it is one of these. Past a nested object it doesn't judge, prune
names no command that deletes or removes it: after the upgrade, it says
this release's prune can't go past it, as the nested root may sit beside
files a kept version or another dataset reads, and no CargoShip command of
this release gets past a final manifest it can't read yet
([#3226](https://github.com/scttfrdmn/cargoship/issues/3226),
[#3227](https://github.com/scttfrdmn/cargoship/issues/3227)).
A resume state and the parent snapshot beside it are
one unit: a removal reads both, and keeps both when a read refuses either,
but for a snapshot that is this release's own older form, or damaged, which
is removed with the state
(see [What a write or a removal keeps](#what-a-write-or-a-removal-keeps-since-v0-58-0)).
`resume clean`, an upload ID's included, keeps a later release's state with
its parent snapshot, its lock file and its budget reservation, and fails.
A parent snapshot no state is left for that a later release saved, that the
file system won't read, or that a release before v0.58.0 saved is kept, and
a `resume clean` that finds it fails; one that is this release's own older
form, or damaged, is removed, with a note, as its owner is gone. A resume refuses a parent snapshot the floor refuses
before it writes anything. A resume of a version that follows another in
its dataset, and `sync --force`, refuses a manifest under its prefix the
floor refuses before it stores anything: it could be the newest version the
upload follows, or hold the number it takes.

Why a `required_features` entry rather than a format version bump: the field
exists since 2.3, so the schema doesn't change, and the next version number is
left to the manifest's redesign. A v0.51.0 to v0.57.x reader refuses the marker
as a feature it doesn't know, so the refusal is loud both ways. A minor bump to
2.4 would be read by those releases as compatible. A release before v0.51.0
knows neither `required_features` nor a reason to refuse a later 2.x minor, so
no marker would stop it: don't read data of v0.58.0 or later with one.

### Local state: one schema (since v0.58.0)

Local state has one schema, the one v0.58.0 writes
([#3170](https://github.com/scttfrdmn/cargoship/issues/3170)). A field every
release since then writes is required, and a missing one isn't read as an
older release's default. Each refusal of a resume state or a restore job
exits 1, names the file and the field, deletes and writes over nothing, and
gives the way on once.

Each record is written from its Go type by `encoding/json`, which writes
every field whose tag has no `omitempty`, `false`, `0` and `""` included.
So every key of such a field is required, at every depth, in every record
below: a reader checks the document's own keys against its type, and a
record that lacks one is refused as damaged, never read as `false` or `0`.
A key whose value is `null` counts as missing, unless its field can hold
`null` (a pointer, list, map or raw value): `encoding/json` reads `null`
into any other field as no value at all, so `"encrypt_manifest": null`
would read as `false`. The table lists what else each requires.

Each record type's required keys are pinned to a schema version, a
constant of its package (`resume.StateSchema`, `resume.SnapshotSchema`,
`restore.JobSchema`, `manifestcache.SchemaVersion` and the cache's
`PendingSchema`, `LastScanSchema` and `RewritesSchema`), in a golden file
a test checks. A field a later release adds is optional, with its
default stated where it is read, unless that release steps the schema
version and decides, then, what becomes of the records written at the old
one. A required key added without that step would have every record an
earlier release wrote refused at once, and the ways on, `resume clean`
and running a restore again, lose an upload's progress and bill a second
retrieval.

| What | Required, beyond every key its type always writes | The way on |
|------|----------|------------|
| Resume state | `settings`. In it, `cycle`, when there, is `sync` or `ghostship`; a state that records `deleted_paths` records `cycle`; one that records `cycle` records `track_deletes`; one that records `previous_upload_id` records `cycle` or `allow_mixed_roots`; `frame_size` is `0` or at least 64 KiB. `chunk_size_mb` is the fixed chunk size, `0` for adaptive | `cargoship resume clean <id>` removes it |
| Parent snapshot | A final manifest it holds with no ETag is in `unlisted` | A resume warns, and takes the snapshot anew, as one it can't read, which replaces the file |
| Restore job | `upload_id`, with `prefix`, the upload's location; and an absolute `output_dir` | Run the restore again, which saves a new job, then remove the file |
| Manifest cache entry, last scan, versions found rewritten | Nothing more | Each is read as a record it can't use, as a corrupt one is, and the cycle replaces it with a sound one, and says so (below) |
| Pending version | Nothing more | It is kept, and the cycle says so; remove it, and until then a version a cycle couldn't confirm it stored isn't looked for |

A form a release before v0.58.0 wrote keeps its detection, though it is no
longer read ([#3170](https://github.com/scttfrdmn/cargoship/issues/3170)):

- A restore job a release before v0.47.0 saved in
  `$XDG_DATA_HOME/restore-jobs` ([#1245](https://github.com/scttfrdmn/cargoship/issues/1245)),
  which releases up to v0.57.0 moved into the job store, isn't moved. Each
  `restore jobs` command warns of it, naming the file, with the floor's way
  on: finish its restore with that release's signed binary, or remove the
  file.
- A manifest cache entry an agent before v0.52.0 kept under a relative watch
  path as written ([#1939](https://github.com/scttfrdmn/cargoship/issues/1939)),
  which releases up to v0.57.0 moved to the absolute path's key, isn't
  moved. A cycle refuses it as the floor refuses a record of the cache,
  naming it, so a writer that can't read its manifests doesn't start a new
  dataset beside the one it names.

The manifest cache is a cache. An entry of an older `schema_version`, as
a later release that raises it finds one v0.58.0 wrote, is a miss: the
cycle reads its dataset from S3 again, and the next save that S3's stamp
of the manifest it caches vouches for writes over it. A writer that can't read its
manifests then starts a new dataset of the watch path. The pending version
recorded beside the entry is kept. An entry of a newer `schema_version` is
a later release's, refused as a later release's floor is, and no writer of
the cache writes over it: upgrade cargoship to read it.

### What a write or a removal keeps (since v0.58.0)

Each write over, and each removal of, a resume state, a parent snapshot, a
restore job, or a manifest cache entry, pending version, last scan or
record of the versions found rewritten reads the record first, with every
check a read of it makes, and classes what it finds
([#3170](https://github.com/scttfrdmn/cargoship/issues/3170)). The format
floor's check comes before the body is decoded, so a later release's
record is known by its mark even where its body doesn't decode:

| Class | What the read found |
|------|----------|
| A later release's | The floor mark names a later release |
| This release's own older form | One with this release's mark that lacks a key every record of its kind records, one of an older `schema_version`, or an entry of an older view state |
| Below the floor | A record a release before v0.58.0 wrote (no mark). It is an older form by class, but the [format floor](#format-floor-since-v0-58-0) refuses it ([#3166](https://github.com/scttfrdmn/cargoship/issues/3166)) |
| Damaged | This release's mark with a body that doesn't decode or doesn't check (a key, a checksum), or no mark that can be found and no body that decodes |
| Unreadable | The file system won't read it (permission, I/O, not a regular file) |

What becomes of each depends on the record's kind
(`internal/keep`'s kind table, which every record is listed in):

| Kind | Records | Why | A later release's, an unreadable one, or one below the floor | This release's own older form or a damaged one |
|------|----------|------------|------|------|
| State | Resume state, restore job, pending version | It holds progress, or the one record of a manifest sent, that no other copy holds | Kept | Kept |
| Cache | Manifest cache entry, last scan, versions found rewritten, parent snapshot | It is rebuilt from the store, or from the source, with nothing lost but the work | Kept | Replaced by a sound replacement, with a note |

A record below the floor is kept whatever its kind: the floor refuses it,
and a record is never written over or removed because a release before
v0.58.0 wrote it. A sound replacement of a cache record leaves it as it
is, and the refusal names it, with the floor's way on.

A record kept is kept as it is: nothing is written or removed, and the
error names the record and its file, with the way on once: for a later
release's, to upgrade; for a resume state, `cargoship resume clean <id>`;
for the others, to remove the file, or for a restore job, once its restore
is finished or no longer wanted. A command that will save a resume state
under an upload ID whose state is kept refuses before it stores anything,
whether it resumes the upload or not. A ghostship agent keeps a failed
cycle's state it can't read, and says so. The removals that keep a record
are each form of `resume clean` but one given an upload ID, `restore jobs
clean`, a completed upload's removal of its state, and a ghostship agent's
retire of a failed cycle's state. A resume state and the parent snapshot
beside it are one unit: a removal that keeps either keeps both. A snapshot
that is this release's own older form, or damaged, doesn't keep the state:
it is a cache record whose owner is going, so it is removed with the
state, with a note. A `resume clean` that keeps a state, for any reason
(a read refuses it, the read under its lock included, the read under its
lock finds it is no longer one to clean, the snapshot beside it is kept,
its budget reservation can't be marked or a run holds it, or its removal
fails), leaves its lock file too: a lock file goes only with a state the
clean removed.

A cache record is replaced only by a sound replacement, written atomically
(a temp file, synced, then renamed over it; nothing is removed first):

- a manifest cache entry, by a save S3's stamp of the bytes it caches
  vouches for: the response to the cycle's write of the manifest, a read
  of it, or a listing whose ETag is that of the manifest the cycle sent.
  A listing alone, with bytes from elsewhere, doesn't vouch for them, and
  a save without a stamp keeps the entry;
- a parent snapshot, by the fresh snapshot a resume or an upload takes of
  the version it builds on, by its removal with the resume state beside
  it, the record it is kept for, or, once no state to resume is left for
  it (the run it was saved for is over, or its state is gone), by its
  removal;
- the record of the versions found rewritten, by its removal once the
  store confirms the full version the cycle wrote;
- a last scan, by the count a fresh scan found, which is the anchor then,
  as for a writer with no record.

Each replacement is said once, in the cycle it happens in: in a cycle's
heartbeat (its source warning, which `fleet status` shows, a cycle that
fails included, and the agent's log at warn), the removal of a resume
state a cycle makes included, on stderr for a resume, an upload or a
`resume clean`,
or in the agent's log for a ghostship agent's retire of a failed cycle's
state and its sweep of the parent snapshots no state is left for. A cache record kept, a later release's or one
the file system won't read, is in the heartbeat too, with its file and the
way on: while it is there each cycle is a cache miss, and a writer that
can't read its manifests uploads a full version each cycle.

A removal of a resume state says two kinds of line, each under its own
label: the note of a parent snapshot it replaced, and a warning, in the
CLI's form (`⚠️  Warning: `), of a snapshot it couldn't remove once the
state was gone, or of a state it couldn't remove or mark completed. In a
cycle both are in the heartbeat's warning. The agent logs the notes as
the `manifest cache` record's `replaced`, and the warnings as the
`local resume state` record's `warning`; a retire logs each as a
`failed cycle state` record's `note` or `warning`.

`cargoship resume clean <id>` is the way on for a resume state: it removes
the state and the parent snapshot beside it as asked, whatever a read of
either finds, but keeps both when either is a later release's.

The guard `TestLocalStateWritesGoThroughKeep` (`internal/keep`) fails on a
write or a removal of any of these records made another way, on a sound
replacement made anywhere but the places it names, with their reasons, on
a record not listed with its kind, and on an error of a write or a removal
of one that is discarded.

### Optional blocks

Every non-core field is `omitempty` in the JSON — a manifest that uses none of
these serializes to just its core fields plus the `version` string, and
`track_deletes`, which every manifest records since v0.58.0. A manifest that
lacks a key every manifest this release writes records is refused (see
[Required keys](/reference/format/manifest#required-keys-since-v0-58-0)). The
additive blocks are:

- `format_features`, `chunks[].frames`, `files[].archive_offset` — the 2.1
  random-access frame index (see [Compression](/reference/format/compression))
- `required_features` — the [format features](#format-features) a reader must
  understand (2.3)
- `encryption` — [`EncryptionMetadata`](/reference/format/encryption)
- `deduplication` — `ManifestDeduplication`
- `version_info`, `git_metadata`, `dvc_pipeline` — dataset and pipeline provenance
- `previous_manifest_id`, `sync_type`, `deleted_paths` — incremental sync chaining
- `replaces_manifest_id` — the version a full version continues, when it is known (since v0.52.0; `dataset prune` reads it)
- `not_before` — the earliest time a read by date counts the version from, which `dataset prune` records when it removes the version a kept one continues, `delete` when it deletes the version a full version replaced, and a writer on a full version it stores (since v0.57.0; see [`not_before`](/reference/format/manifest#not-before-since-v0-57-0))
- `source_folds_case` — whether the source's filesystem ignores case (since v0.54.0; a merge of the chain reads it, see [Manifest schema](/reference/format/manifest))
- per file `rebalanced_from` — the chunk a balance moved a file out of (since v0.52.0; see [`rebalanced_from`](/reference/format/manifest#rebalanced-from-since-v0-52-0))
- `compaction` — that `dataset prune` stored the manifest as a compaction of its version (since v0.55.0; `balance` reads it, see [`compaction`](/reference/format/manifest#compaction-since-v0-55-0)); its `newest_created_at` is required since v0.58.0
- `dataset_id`, `version_ordinal` — dataset versioning (2.2; see [dataset versioning](/guides/inspecting))
- `writer_id` — writer isolation (the `writers` feature; see [Writer segment](/reference/format/archive-layout#writer-segment))
- `checksum_algorithm` — the hash used for chunk and per-file checksums (`sha256`; since v0.58.0 a manifest without it has no checksum CargoShip can verify)
- Per-file DVC/dedup fields. The split fields (`offset`, `length`, `part_index`, `total_parts`) are refused since v0.58.0: no upload stores a split file (see [Split files](/reference/format/split-files))

### Compatibility rules for readers

::: info Reader contract
A conformant reader **must** follow these rules to remain forward-compatible.
:::

1. **Ignore unknown fields.** New optional fields may be added within a major
   version. A `2.x` reader must not fail on fields it does not recognize. A
   reader other than CargoShip may still parse an older manifest (e.g. one
   without `format_features`); CargoShip refuses one below the
   [format floor](#format-floor-since-v0-58-0) since v0.58.0.
2. **Treat absent optional blocks as "feature not used."** `encryption`,
   `deduplication`, and the DVC/Git blocks are pointers that are omitted when
   unused. Their absence is normal, not an error.
3. **Branch on `version` only for major changes.** Within `2.x`, behavior is
   additive. A future `3.0` would signal a breaking change and warrant explicit
   handling. CargoShip itself refuses a manifest whose major version is newer
   than it reads (since v0.43.0), with "upgrade cargoship", instead of misreading
   it. A manifest that doesn't decode as `2.x` is judged by its `version` and
   `required_features` alone, so a newer format may change the type of any
   other field and still get that refusal, not a parse error (since v0.52.0,
   [#1849](https://github.com/scttfrdmn/cargoship/issues/1849)).
4. **Do not assume compression from the manifest alone.** A chunk may be a plain
   `.tar` even when the manifest's top-level `compression_type` is `zstd`. See
   [Compression](/reference/format/compression) for the authoritative per-chunk
   signal (the key extension and the object's stored size).
5. **Refuse an unknown required feature.** A manifest whose `required_features`
   names a feature the reader doesn't know must not be read; an unknown name in
   `format_features` is ignored. See [Format features](#format-features).
   CargoShip does this since v0.51.0.

## Stability guarantees

The format is Alpha until the
[format freeze](/project/maturity#format-freeze) (planned for v0.59.0, before
beta): until then a release may refuse data written by an older one. What
follows holds for the format as it stands today.

- The `tar` + `zstd` container and the `uploads/{upload-id}/shard-{n}/chunk-{m}`
  key scheme (with the optional `writers/{id}/` segment, and `files/` for direct
  uploads) are extractable with standard tooling (see
  [Recovering without CargoShip](#recovery-without-cargoship)). Readers must take
  each key from the manifest rather than rebuild it: layouts written by earlier
  releases differ in places (see
  [Keys written by earlier releases](/reference/format/archive-layout#keys-written-by-earlier-releases)).
- The `version` field governs format compatibility; new minor additions are
  backward compatible and clients ignore unknown fields.
- CargoShip **writes** the current version (`2.3`), with the
  [format floor](#format-floor-since-v0-58-0)'s marker `floor-v0.58`. Since
  v0.58.0 it **reads** only what carries the floor: manifests, resume state,
  restore jobs, manifest cache files, fleet heartbeats and config files that a
  release before v0.58.0 wrote are **refused** with the one message above. The
  releases that wrote them still read them with their signed binaries.

## Next

Start with the [Archive layout & shard keys](/reference/format/archive-layout) —
it defines the object names and container that every other page builds on.
