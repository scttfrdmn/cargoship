# How it works

CargoShip turns a directory on disk into a set of compressed archive objects in
S3, plus a **manifest** that records exactly where every file went. Understanding
the pipeline makes every other page — flags, costs, restores — easier to reason
about.

## The streaming pipeline

An upload flows through four stages, connected by in-memory pipes
(`io.Pipe`) rather than temporary files on disk:

```
  ┌──────────┐   ┌──────────┐   ┌───────────┐   ┌──────────┐
  │ Scanner  │──▶│ Chunker  │──▶│ Archiver  │──▶│ Uploader │──▶ S3
  └──────────┘   └──────────┘   └───────────┘   └──────────┘
   walk files     group into      tar + zstd      parallel,
   + detect       chunks &        per chunk       multi-prefix
   metadata       shards                          PutObject
```

1. **Scanner** walks the source directory, collecting each regular file's path,
   size and modification time, and (optionally) an AI-detected content type.
   Symbolic links and empty directories are skipped; see
   [What is and isn't backed up](/intro/data-safety).
2. **Chunker** groups files into *chunks* — the unit that becomes one S3 object —
   and assigns each chunk to a *shard* (an S3 key prefix).
3. **Archiver** streams each chunk into a `tar` container, compressing with
   Zstandard at a level chosen for the chunk's content, and takes each file's
   SHA-256 and MD5 as it goes.
4. **Uploader** sends chunks to S3 concurrently, spread across shard prefixes,
   and records the result in the manifest.

Because stages are connected by pipes, a chunk is being uploaded while the next
one is still being archived and the scanner is still walking — nothing waits for
the whole dataset, and **no staging copy of your data is written to local disk**.
Memory use is bounded by roughly `chunk_size × workers`, not by the dataset size.
CargoShip does keep small state files under `~/.cargoship/`: the resume state of
a running upload, the budget and cost ledger, and caches.

## Small uploads: direct mode

Packing pays off when there are many files. For a small tree, `upload`, `sync`
and `create upload` skip it automatically and use **direct upload**: each file is stored as its own
S3 object, uncompressed, with no chunks and no shards. `migrate` never does: it
re-packs an archive into chunks, whatever its size (since v0.52.0). Direct mode
is chosen when all three hold:

- at most 1,000 files,
- under 500 MB in total (`--direct-upload-threshold-mb` changes this),
- under 5 MB per file on average.

`upload --direct-upload=false` turns direct mode off and packs every file, as
does `--direct-upload-threshold-mb 0` for the automatic choice.
`--encrypt-manifest` never uses direct mode, because direct object keys name your
files.

A flag that only shapes chunks also packs every file, since direct mode makes
no chunk for it to shape. These flags are `upload`'s, `sync`'s and
`ghostship run`'s `--shard-count`, `--shard-strategy` and a
`--compression-level` other than `0` (with `upload`'s `--enable-dedup` and
`--frame-size`), and `create upload`'s `--shards` and `--chunk-size-mb`. The
command says so: `📦 --shard-count shapes chunks: packing every file into
chunks, not direct objects`. `upload` has done this since v0.51.0, as has
`create upload` for `--chunk-size-mb`, though silently. `sync`,
`ghostship run` and `create upload --shards` have done it since v0.52.0.
Before then they dropped those flags on a small tree, without a word.
`--compression-level 0` is the default, content-aware selection, so since
v0.52.0 it doesn't count; in `upload` it used to. `migrate` packs whatever
its flags (above).

Since v0.52.0, an incremental of `sync`, `ghostship run` or
`upload --incremental` keeps the mode of the dataset it builds on, whatever
the tree's size now, so a dataset's mode changes only at a full version:
`sync --force`, or a `ghostship run` cycle with no previous version to build
on. `sync --force` of the same directory to the same destination also writes a
full version of an `upload` dataset. A plain `upload` is no full version of
one: it starts a dataset of its own. On a dataset whose versions are direct, a
chunk-only flag applies from the next full version, and the command says so:
`📦 --shard-count shapes chunks, but this dataset's versions store each file as
its own object, and an incremental keeps its dataset's transfer mode:
--shard-count applies from the next full version (sync --force)`. A
`ghostship run` cycle logs it at INFO and names how to write that version: the
`cargoship sync --force` to run in the agent's container, which takes the
flags, or, for a writer that can't read its manifests, the manifest cache entry
to remove.

Two things still mix a dataset's modes at an incremental. A file over the 5 GiB
one PutObject stores packs an incremental of a direct dataset into chunks, and
`upload`'s `--direct-upload`, `--force-direct-upload`, `--direct-upload=false`
and `--direct-upload-threshold-mb 0` choose the mode outright, on an
incremental too; `upload` warns when one stores the version the other way
from the dataset's. `dataset prune` can't compact a mixed chain: prune with a
`--keep-last` that keeps the dataset's full version, or write a full version
and prune to it. `--encrypt-manifest`, which direct mode can't use, also packs
an incremental of a direct dataset into chunks, and the command warns of it, but
no full version helps there: `dataset prune` refuses a dataset that holds any
version with an encrypted manifest, whatever it would keep. Since v0.52.0 a
version that gives a dataset whose versions have plaintext manifests an
encrypted one in any other way warns of that too: an incremental of a chunked
dataset, a `sync` that records only deletions, and a `sync --force` full
version, which stays in the dataset
([#1888](https://github.com/scttfrdmn/cargoship/issues/1888)). These warnings
print on stderr, even under `--quiet`. A `ghostship run` cycle logs the
`encrypt_manifest` ones at WARN and puts them in its heartbeat. Before v0.52.0,
each version chose afresh from the whole tree, and a dataset whose tree crossed
a threshold mixed the two modes, which `dataset prune` refuses.

## What lands in S3

A completed upload has a predictable layout under a single **upload ID**, the
date plus 16 hex digits (8 for an upload made before v0.51.0). A chunked upload:

```
s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/
├── manifest.json.gz                     # the index of everything
├── shard-0/
│   ├── chunk-0.tar.zst
│   └── chunk-8.tar.zst
├── shard-1/
│   ├── chunk-1.tar.zst
│   └── chunk-9.tar.zst
└── … (shards 2..N)
```

A direct upload:

```
s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/
├── manifest.json.gz
└── files/
    ├── results/summary.csv              # one object per file, at its relative path
    └── notes.txt
```

- Each **chunk** is a standard `tar.zst` object (or plain `.tar` when most of its
  files are already-compressed formats).
- Chunks are spread across **shards** (`shard-0`, `shard-1`, …); see
  [Why sharding matters](#why-sharding-matters).
- The **manifest** is a gzipped JSON document mapping every original file to its
  chunk, shard, and S3 key, along with sizes, checksums, and compression details.
  With `--encrypt-manifest` it is stored as `manifest.encrypted.json.gz` instead.
- A fleet writer (`--writer-id`) puts the same layout under `writers/<id>/`, for
  example `s3://my-bucket/archives/writers/lab-nas-1/uploads/…`.

This layout is a documented, open format — see the
[Archive & Manifest Format Spec](/reference/format/). With an unencrypted
manifest, you can extract your data with standard tools even if CargoShip isn't
installed: `gunzip` the manifest, then unpack the chunks with `tar` and `zstd`.
An encrypted manifest also needs its KMS key and an AES-256-GCM decrypt; see
[Encryption](/reference/format/encryption).

## Why sharding matters

Each shard has its own upload workers: 2 per shard, each sending 4 parts at once.
So the shard count sets how many uploads are in flight, which is what fills a fast
link. The [shard count is chosen adaptively](/guides/features/sharding) (4–32)
from the workload's file count, size, and your machine's resources, or you can set
it with `--shard-count`.

Spreading keys across prefixes also lets S3 partition them independently. Don't
read the shard count as multiplying S3's request ceiling, though: S3 reaches its
per-prefix request rates only after it has partitioned a prefix under sustained
load, and a new prefix starts far lower. CargoShip makes few, large requests, so it
rarely gets near those limits.

## The manifest is the source of truth

Every later operation reads the manifest:

- [`cargoship list` / `info`](/guides/inspecting) — see what's in an upload without downloading.
- [`cargoship verify`](/guides/verifying) — check that the manifest is consistent;
  `verify --deep` downloads the stored data and re-hashes it against the manifest's
  checksums.
- [`cargoship restore` / `download`](/guides/restoring) — pull specific files back,
  resolving each to its chunk and shard, and check each one as it is written.
- [`cargoship shell` / `browse`](/guides/browsing) — navigate the archive interactively.

## Next

You have the mental model. Now get a working upload:

- [Quick Start](/start/quickstart) — zero to a verified upload in minutes.
- [Concepts & terminology](/intro/concepts) — precise definitions of upload ID,
  chunk, shard, manifest, and more.
- [What is and isn't backed up](/intro/data-safety) — symlinks, permissions,
  ownership, and what `verify` proves.
