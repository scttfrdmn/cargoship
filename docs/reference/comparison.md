# CargoShip vs. other tools

CargoShip isn't a general-purpose S3 client. It's built specifically for
archiving **large directory trees of many files** to S3 cheaply, verifiably, and
reversibly. This page is an honest guide to when it's the right tool and when a
simpler one is.

## At a glance

| | `aws s3 cp/sync` | `s5cmd` | `rclone` | `tar` → `aws s3 cp` | DVC remote | **CargoShip** |
|---|---|---|---|---|---|---|
| One object per file | yes | yes | yes | no (one blob) | via cache | **no — packs into chunks** (small uploads: yes) |
| Upload MB/s, 5000 small files ([measured](/reference/benchmarks)) | not measured | 2.2 | 0.1 | 3.5 | not measured | **9.7** |
| Upload MB/s, 4 large files ([measured](/reference/benchmarks)) | not measured | **56.3** | 53.5 | 30.5 | not measured | 47.4 |
| Handles many small files well | request-heavy | request-heavy | request-heavy | yes (opaque) | ok | **yes — chunked** |
| Compression | no | no | no | manual | no | **yes (content-aware zstd)** |
| Selective single-file restore | yes | yes | yes | **no — full download** | yes | **yes (from a chunk)** |
| Integrity | checksums in transit | checksums in transit | `check` command | none after upload | content hashes | **manifest checksums; `verify --deep` re-hashes stored data** |
| Cost estimate before upload | no | no | no | no | no | **yes** |
| Storage-class / tier automation | flags | flags | flags | manual | no | **yes** |
| Resumable / incremental | sync | sync | yes | no | yes | **yes (`--resume`, `sync`)** |
| Open, tool-independent format | yes (raw) | yes (raw) | yes (raw) | yes (tar) | opaque cache | **yes (tar.zst + JSON manifest)** |
| Other clouds | no | S3-compatible | **many** | no | many | S3 and S3-compatible |

The speed rows come from one run of each tool, in September 2026 with
v0.24.5-dev, on a 9.9 MB 5000-file corpus and a 46 MB 4-file corpus from one
residential uplink. See [benchmarks](/reference/benchmarks) for what was and
wasn't measured.

## When to use each

**`aws s3 cp` / `aws s3 sync`** — the right choice for a handful of files, or when
you want each file to remain an individually-addressable S3 object. Simple,
ubiquitous, no packing. Downsides at scale: one PUT per file (request cost and
throughput), no compression, no cost preview. For a worked example of what "one
PUT per file" costs at millions of files, see
[Millions of small files](/tutorials/small-files).

**`s5cmd`** — a fast, parallel per-object mover. On a few large files it was the
fastest tool we measured. Like `aws s3`, it pays one request per file and keeps no
manifest.

**`rclone`** — excellent general-purpose sync across many cloud backends, with
filtering and bandwidth control. Reach for it for ongoing folder sync or
multi-cloud. It doesn't pack/compress into archives or produce a verifiable
manifest, so per-file request overhead and retrieval guarantees are on you.

**`tar` piped to `aws s3 cp`** — fine for "one dataset, one blob, restore the whole
thing." You lose selective restore (you must download the entire archive to get
one file), get no manifest/index, and manage compression and multipart yourself.

**DVC remotes** — the right tool for versioning ML datasets and wiring data into
pipelines. CargoShip complements rather than replaces it: the
[`dvc-cargoship` plugin](/guides/dvc/plugin) lets a CargoShip archive serve as a
DVC remote, and `cargoship upload --dvc-auto` records DVC stage provenance in the
manifest.

**CargoShip** — the right choice when you have **large trees of many files** to
land in S3 as compressed, indexed, integrity-checked archives, want to **estimate
cost first**, need **selective restore without downloading everything**, and care
that the result stays **readable with standard tools** (with an unencrypted
manifest and access to its objects and keys; see
[recovering without CargoShip](/reference/format/#recovery-without-cargoship)). Its sweet spot is research
and technical datasets (genomics, imaging, sensor, analytics output) and bulk
archival — cases where per-file copy tools create excessive requests, give weak
recovery guarantees, or make cost hard to predict.

## When not to use CargoShip

- **A few large files.** A parallel mover such as `s5cmd` is faster, and packing
  saves almost nothing in requests. Use CargoShip there only if you want its
  manifest, `verify --deep` and cost tracking.
- **Consumers that need each file as an S3 object.** Chunked uploads pack files
  into `tar.zst` objects, so Athena, a CDN, a website or another team can't read a
  file at its own key. (Small uploads are stored one object per file, but that is
  a size threshold, not a guarantee.)
- **Multi-cloud or non-S3 targets.** CargoShip writes to S3 and S3-compatible
  endpoints only. Use `rclone`.
- **Live two-way sync.** `sync` is a one-way backup into versions, not a mirror.

## Migrating

Already using rclone or the AWS CLI? See
[Migrating from rclone / aws cli](/tutorials/migrating).
