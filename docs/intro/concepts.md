# Concepts & terminology

CargoShip uses a small, consistent vocabulary. These terms appear throughout the
docs and in command output — this page defines each once. See also the
[Glossary](/reference/glossary) for a quick alphabetical lookup.

## Upload

A single run of `cargoship upload` (or `sync`, or a `ghostship` cycle). One upload
produces one set of objects and one manifest, all grouped under a unique
**upload ID**.

## Upload ID

The date plus 16 hex digits (e.g. `20261203-9f3a6c2e1b0d4f57`; an upload made before
v0.51.0 has 8, like `20260721-a1b2c3d4`). It namespaces everything an
upload produces in S3, under `…/uploads/<upload-id>/`. Commands address an upload
by its URL, `s3://bucket/prefix/uploads/<upload-id>`, which `upload` prints when it
finishes, or by `--bucket`, `--prefix` and `--upload-id`.

## Dataset and version

A **dataset** is a chain of uploads of one source directory: `sync` (and
`upload --incremental`) adds a **version** to it, recording only what changed and
pointing at the version before. Each version has an ordinal (v1, v2, …). Restoring
any version gives back the whole dataset as it was at that version. A single
`upload` is a dataset of one version, whose dataset ID is its upload ID. See
[dataset versioning](/guides/inspecting#datasets-and-versions).

- A **full version** builds on no earlier one: it records every file its scan
  finds, and any other drops out of the dataset (`sync --force`, an `upload`
  without `--incremental`, a dataset's first version).
- A version's **source root** is the directory it records as its source. A
  chain whose versions record two is **mixed roots**, which `restore` refuses
  unless `--allow-mixed-roots`.
- An upload **held rooted** records a prefix starting with `/` (from
  `s3://b//p` before v0.44.0): it restores, and since v0.54.0 `delete`
  removes it, and the commands that build versions store a full version
  instead of building on it (a resume of one refuses), but `dataset prune`
  refuses it.
- **MISBALANCED** is what `verify --deep` reports for a file an older
  `balance --execute` stored with another version's bytes; `balance --repair`
  fixes it.

The [glossary](/reference/glossary) defines each, with the commands that
check them.

## File entry

One record in the manifest for one source file: its **absolute** source path (restore
recreates paths relative to the upload's source directory), size, modification
time, the chunk and shard it landed in, its S3 key, its SHA-256 and MD5, and optional
metadata (including AI-detected type and DVC provenance). Because the path is
absolute, a plaintext manifest shows user and directory names to anyone who can read
the bucket.

## Chunk

The unit that becomes **one S3 object**. The chunker groups source files into
chunks (targeting a size range), then the archiver writes each chunk as a
`tar.zst` (or `.tar`) object. A file larger than the chunk size gets a chunk of
its own: the upload commands don't split files. (The format can record a file
split across chunks, as [split-file records](/reference/format/split-files), and
readers handle them.) Chunk IDs are
unique within an upload but not necessarily contiguous.

## Frame

A compressed chunk is cut into independent zstd **frames**, every 16 MiB by default
(`--frame-size`), each with its own checksum. Restore reads only the frames that
hold the files it needs.

## Shard

An S3 key **prefix** (`shard-0`, `shard-1`, …) that chunks are distributed across.
Each shard has its own upload workers, so the number of shards — the **shard
count** — sets how many uploads run at once. It is chosen
[adaptively](/guides/features/sharding) (4–32) or set with `--shard-count`.
Distribution is controlled by `--shard-strategy` (round-robin, hash, size, type,
directory).

## Direct upload

The layout of a small upload (at most 1,000 files, under 500 MB, under 5 MB per file
on average): each file is stored as its own uncompressed object under
`uploads/<upload-id>/files/`, with no chunks or shards. See
[How it works](/intro/how-it-works#small-uploads-direct-mode).

## Manifest

The gzipped JSON index of an upload (`manifest.json.gz`, or
`manifest.encrypted.json.gz` with `--encrypt-manifest`). It maps every file entry to
its chunk, shard, and S3 key, and records totals, compression, encryption, and
optional Git/DVC metadata. The current format is **v2.3**. Since v0.58.0 a manifest must
carry the [format floor](/reference/format/#format-floor-since-v0-58-0): one a release before v0.58.0 wrote, of any format
version, is refused, and that release's signed binary still restores it. A manifest
from a future major version (3.x) is refused rather
than misread, and so is one that requires a
[format feature](/reference/format/#format-features) this version doesn't know. It is the source of truth for all later operations — see the
[Manifest schema](/reference/format/manifest).

While an upload runs, a **partial manifest** (`manifest.partial.json.gz`, or
`manifest.partial.encrypted.json.gz`) records progress so an interrupted upload can
be [resumed](/guides/resuming). It is replaced by the final manifest when the upload
completes. Until then, the **interrupted upload**'s chunks are billed; since v0.51.0
`cargoship delete` removes one that won't be resumed, and the **orphaned objects**
a failed upload couldn't delete.

Readers check the manifest before they trust it. Since v0.51.0 they refuse an
**untrusted plaintext manifest**, one beside data under a KMS key that isn't
stored under that key, since it may have replaced an encrypted one
([more](/project/security#plaintext-manifests-over-kms-encrypted-data)). They also
refuse a **relocated copy**, a manifest that records another upload's ID because
it was copied or moved from it
([more](/guides/inspecting#a-copied-or-moved-upload)).

## Archive

The format: the chunk (or direct) objects plus the manifest that describes them. The
[format spec](/reference/format/) defines it.

## Storage class & tier

The S3 storage class an object is written with (STANDARD, INTELLIGENT_TIERING,
GLACIER, DEEP_ARCHIVE, …). CargoShip can assign classes per chunk based on file
age with [tier-aware storage](/guides/features/tiering).

## Restore vs. download

- **Download** ([`cargoship download`](/guides/downloading)) pulls files that are
  in an immediately-readable storage class, selected by glob pattern, path or shard.
- **Restore** ([`cargoship restore`](/guides/restoring)) additionally handles
  Glacier/Deep Archive retrieval (which requires a thaw step and has retrieval
  cost), and selects files by path, content hash, Git commit, DVC stage, or all of
  them (`--all`).

## Project

A cost-tracking label. Assigning `--project <id>` on upload or sync counts the run
against that project's [budget](/guides/cost/budgets) and groups its estimated
spend in [cost reports](/guides/cost/management).

## Pricing and budget terms

- **List** — AWS's published price, read live from the AWS Price List, or from
  CargoShip's dated built-in table when it can't be.
- **Net** — the price after your **contract pricing** (`cost_control.pricing`:
  discounts such as an EDP, fixed price overrides, the GDEW egress waiver).
  Budgets are enforced on net; without contract pricing, net equals list. The
  **savings** are list less net.
- **Cost budget** — a project's cost limit (USD) over its **budget window**: a
  calendar month (UTC) by default, or a quarter, a year, a fixed span such as a
  grant's, or its lifetime (`budget set --period`). It counts what the
  **accrual ledger** accrued in the window, plus what the data stored now will
  cost to the window's end. An upload that would take that total, with the
  upload, over the limit is refused before it writes anything.
- **Volume quota** — a project's limit on recorded volume (GB, before
  compression), counted over every upload recorded; it never resets. An upload
  that would pass it is refused too.
- **Accrual ledger** — the budget store's record of what each upload's data
  costs for as long as it stays stored, its requests, and early deletions. Deleting
  data closes its entries; **reconcile** (`budget reconcile`) checks them against
  an S3 listing and, with `--apply`, corrects them.
- **Minimum storage duration / early deletion** — STANDARD_IA and ONEZONE_IA are
  billed for at least 30 days, GLACIER_IR and GLACIER 90, DEEP_ARCHIVE 180.
  Data deleted sooner is charged the rest, which the ledger books as an early
  deletion; a refusal calls the storage inside a minimum **committed**.
- **Global ceiling** — the org-wide budget and quota (`budget set --global`),
  checked for every upload.
- **Budget store** — where budgets, recorded spend and the accrual ledger live.
  Machines that share budgets must name the same store
  (`cost_control.budget_store_location`).

See [How CargoShip prices](/guides/cost/pricing) and
[Budgets & volume quotas](/guides/cost/budgets).

## Fleet mode terms

- **Writer** — an identity that owns a key prefix, `writers/<id>/`. Set with
  `--writer-id`; each writer's data is isolated from the others'.
- **Agent** — a running `cargoship ghostship run` process, backing up as one writer.
- **Fleet** — the writers that share one operator signing key and pull signed
  configs from one place.
- **Fleet base** — the `s3://BUCKET/BASE` location that holds each writer's signed
  config under `fleet/<id>/`.
- **Signed config** — a writer's config, signed with the fleet's key; an agent
  refuses one that doesn't verify.
- **Heartbeat** — the status an agent writes after each cycle (`status.json`),
  which `fleet status` reads.
- **Baseline** — the agent's saved copy of the last config it adopted. A pulled
  config that rolls back, reuses a version, or widens scope (**scope expansion**)
  without `allow_scope_expansion: true` is refused against it.
- **Pin** — with `follow_root_symlink: true`, the directory a symlinked watch path
  first resolved to; the agent refuses the path once the link points elsewhere.

"ghostship" is the command; "fleet mode" is the feature. See
[Fleet mode](/enterprise/).

## Next

- [How it works](/intro/how-it-works) — see these pieces in motion.
- [What is and isn't backed up](/intro/data-safety) — the limits of a backup.
- [Quick Start](/start/quickstart) — put them to use.
