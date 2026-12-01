# Glossary

Quick alphabetical lookup of CargoShip terms. For the same terms explained in
context, see [Concepts & terminology](/intro/concepts).

**Agent** — A running `cargoship ghostship run` process: the unattended backup
loop of one [writer](#writer) in [fleet mode](/enterprise/ghost-ship).

**Archive** — The storage format: chunk objects (or direct-upload objects) plus a
manifest, as specified in the [format spec](/reference/format/). Not a synonym
for upload or dataset.

**Chunk** — The unit that becomes one S3 object in a chunked upload. The chunker
groups source files into chunks (targeting a size range) and the archiver writes
each as a `tar.zst` object, or a plain `.tar` when most of its files are already
compressed. A file larger than a chunk is split across several (see
[split-file records](/reference/format/split-files)). Chunk IDs are unique within
an upload but not necessarily contiguous.

<a id="dataset"></a>**Dataset** — A chain of [versions](#version) of one source directory, made by
repeated `cargoship sync` runs (or `upload --incremental`). Each version records
its predecessor, and restore merges the chain newest-wins. `cargoship dataset …`
lists, diffs and prunes datasets.

**Deep verify** — `cargoship verify --deep`: downloads the stored objects and
re-hashes them against the manifest. Plain `verify` checks only that the manifest
is internally consistent; it reads no data.

**Delta / incremental** — A version that stores only the files that are new or
changed since the previous version, judged by size and modification time.
`sync` is incremental after its first run.

**Direct upload** — The small-upload path: each file is stored as its own,
uncompressed S3 object under `uploads/<id>/files/`, with no chunks or shards.
CargoShip chooses it for up to 1000 files, under 500 MB in total and an average
under 5 MB; `--direct-upload=false` turns it off.

**Download** — Pulling files that are already in an immediately-readable storage
class ([`cargoship download`](/guides/downloading)). Contrast with *restore*.

**Execution context** — The mode CargoShip runs in (`local` or `repl`), saved by
`cargoship context switch`, or set for one command with `--context`. See [Execution contexts](/guides/config/contexts).

**File entry** — One record in the manifest for one source file: its path (the
absolute source path, from which restore recreates the tree relative to the
upload's source directory), size, modification time, where it is stored (chunk,
shard and S3 key), and optional hashes and metadata (AI-detected type, DVC
provenance). Manifests are plaintext unless `--encrypt-manifest` is used, so
anyone who can read one sees these paths, including user names in them.

**Fleet** — The writers that share one config-signing key and back up into one
bucket. See [Fleet mode (ghostship)](/enterprise/ghost-ship).

**Fleet base** — The `s3://BUCKET/BASE` a fleet is set up against. It holds each
writer's signed config under `BASE/fleet/<id>/`. An agent started with
`--config-url` writes its data to `writers/<id>/` at the bucket root, not under
the base ([#958](https://github.com/scttfrdmn/cargoship/issues/958)).

**Frame** — An independently decodable zstd frame inside a chunk. Chunks are cut
into frames every 16 MiB by default (`--frame-size`), and the manifest's frame
index lets restore fetch one file with a ranged GET.

**Manifest** — The JSON index of an upload (`manifest.json.gz`, gzip-compressed;
`manifest.encrypted.json.gz` with `--encrypt-manifest`). It maps every file entry
to where it is stored and records totals, compression, encryption, and optional
Git/DVC metadata. The current format is 2.2; 2.0 and 2.1 remain readable, and a
3.x manifest is refused. It is the source of truth for all later operations — see
the [manifest schema](/reference/format/manifest).

**Partial manifest** — The manifest an upload saves while it runs
(`manifest.partial.json.gz`, or `manifest.partial.encrypted.json.gz`), recording
the chunks stored so far so an interrupted upload can be resumed. It is removed
when the upload completes.

**Project** — A cost-tracking label. Assigning `--project ID` on upload or sync
groups spend so you can set [budgets and quotas](/guides/cost/budgets) and
generate per-project [cost reports](/guides/cost/management).

**Restore** — Getting files back out, additionally handling Glacier / Deep Archive
retrieval (a thaw step with retrieval cost) and selection by path (`--file`),
hash, Git commit, DVC stage, or everything (`--all`)
([`cargoship restore`](/guides/restoring)). Contrast with *download*.

**Shard** — An S3 key prefix (`shard-0`, `shard-1`, …) that chunks are spread
across. Each shard gets its own upload workers, so the **shard count** mainly sets
upload concurrency (shards × 2 workers × 4 parts in flight). S3's per-prefix
request limits apply only after S3 has scaled a prefix. The count is chosen
[adaptively](/guides/features/sharding) (4–32) or set with `--shard-count`;
`--shard-strategy` (round-robin, hash, size, type, directory) decides which shard
a chunk lands in. Older docs and help call this "CargoHold".

**Storage class / tier** — The S3 storage class an object is written with
(STANDARD, INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE, …). CargoShip can assign
classes per chunk based on file age with
[tier-aware storage](/guides/features/tiering).

**Transporter** — The component that sends chunks to S3 (`--transporter basic`,
the default, `optimized`, or `none`).

**Upload** — A single run of `cargoship upload` (or one `sync` run). One upload
produces one set of objects and one manifest, grouped under a unique upload ID.

**Upload ID** — The identifier that namespaces everything an upload produces in
S3, under `…/uploads/<upload-id>/`: the UTC date and 8 random hex digits, e.g.
`20260721-a1b2c3d4`. You pass it, usually inside the `s3://…/uploads/<id>` URL
that `upload` prints, to inspection and restore commands.

<a id="version"></a>**Version** — One upload within a [dataset](#dataset), with a 1-based ordinal.
`restore --dataset-id ID` with `--version N` or `--as-of YYYY-MM-DD` selects one.

<a id="writer"></a>**Writer** — An identity that writes into a shared bucket under its own
`writers/<id>/` key segment, set with `--writer-id` (or a fleet config's
`writer_id`). In fleet mode each writer has its own write-only IAM identity.

## See also

- [Concepts & terminology](/intro/concepts) — the same terms in context.
- [How it works](/intro/how-it-works).
- [Cheat sheet](/reference/cheatsheet).
