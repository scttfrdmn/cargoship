<div align="center">
  <img src="assets/images/logo.png" alt="CargoShip Logo" width="200" height="200">
  <h1>CargoShip</h1>
  <p><strong>Verifiable data archiving at scale.</strong></p>
  <p>Open archive format · SHA-256 verification · Selective recovery · Cost-aware transfer</p>
</div>

[![Release](https://img.shields.io/github/v/release/scttfrdmn/cargoship?include_prereleases)](https://github.com/scttfrdmn/cargoship/releases)
[![Tests](https://github.com/scttfrdmn/cargoship/actions/workflows/test.yml/badge.svg)](https://github.com/scttfrdmn/cargoship/actions/workflows/test.yml)
[![Real-S3 verification](https://github.com/scttfrdmn/cargoship/actions/workflows/real-aws-integration.yml/badge.svg)](https://cargoship.app/project/verification-reports)
[![License](https://img.shields.io/github/license/scttfrdmn/cargoship)](LICENSE)

Your data will come back. You can prove it. With an unencrypted manifest and
access to its objects and keys, you don't need CargoShip to
[recover it](https://cargoship.app/reference/format/#recovery-without-cargoship).

CargoShip archives large directory trees to Amazon S3 in an open format: `tar.zst`
objects and a documented JSON manifest that, by default, records a SHA-256 for
every file and chunk. `cargoship verify --deep` re-reads the stored bytes and
checks them against those hashes, and `cargoship restore` checks each file as it
writes it, whether that's one file or the whole tree. Without CargoShip, `gunzip`,
`jq`, `tar` and `zstd` get the data back, with an unencrypted manifest and access
to its objects and keys (see [Safety and portability](#safety-and-portability)).
It is built for research and
technical datasets with many files, where one-to-one copy tools make an S3 request
per file, give weak recovery guarantees, or make storage costs hard to predict.

- **Open archive format.** Archives are `tar.zst` (or plain `.tar`) objects with a
  gzipped JSON manifest, documented in the [format spec](https://cargoship.app/reference/format/).
  No file is split across objects.
- **SHA-256 verification.** By default the manifest records a SHA-256 for every
  chunk and file. `verify --deep` proves the stored bytes are intact, and `restore`
  checks every file it writes.
- **Selective recovery.** Restore one file, several, the files of a Git commit or
  a DVC stage, or everything (`--all`). CargoShip downloads only the chunks that
  hold them.
- **Cost-aware transfer.** Packing many files into a few chunks cuts S3
  requests. `estimate` prices an upload before you make it, and budgets cap
  per-project spend and volume.

**Verification evidence:** every release tag runs a verification lane against
real S3: a hostile corpus round-tripped byte-identical, and the integration
suites. Each release's dated report is published on the
**[verification reports](https://cargoship.app/project/verification-reports)**
page, failures included.

## The round trip

Upload a directory, inspect it, prove it is intact, and restore a single file.

```bash
# 1. Upload a directory to S3
cargoship upload /data/project-2024 s3://my-bucket/project-2024 \
  --storage-class INTELLIGENT_TIERING

# ✅ Upload complete!
# ...
# 💡 Next steps:
#    • Verify upload:     cargoship verify s3://my-bucket/project-2024/uploads/20261203-9f3a6c2e1b0d4f57 --deep

# Steps 2–4 address the upload by the URL that upload prints:
#   s3://<bucket>/<prefix>/uploads/<upload-id>

# 2. Inspect what was uploaded, straight from the manifest (no download)
cargoship info s3://my-bucket/project-2024/uploads/20261203-9f3a6c2e1b0d4f57

# 3. Prove the data is intact: download it and re-hash it against the manifest
cargoship verify --deep s3://my-bucket/project-2024/uploads/20261203-9f3a6c2e1b0d4f57

# 4. Restore a single file (OUTPUT_DIR is positional) without pulling the whole archive
cargoship restore s3://my-bucket/project-2024/uploads/20261203-9f3a6c2e1b0d4f57 ./restored/ \
  --file results/summary.csv
```

Plain `cargoship verify`, without `--deep`, checks only that the manifest is
consistent; it reads none of the stored data. Upload IDs have the form
`YYYYMMDD-` plus 16 hex digits (8 for an upload made before v0.51.0). The region comes from `--region`, then
`AWS_REGION` or your profile, then the bucket itself, so you rarely need to pass
it.

Before you upload, `estimate` prices the storage (from the uncompressed size):

```bash
cargoship estimate /data/project-2024 --storage-class DEEP_ARCHIVE
```

See the [quick start](https://cargoship.app/start/quickstart) for a guided
walkthrough and the [command reference](https://cargoship.app/reference/) for
every command and flag.

Sharding is chosen automatically from the workload, but you can override it:

```bash
cargoship upload /data/project-2024 s3://my-bucket/project-2024 --shard-count 16
```

## Performance, measured and scoped

Speed and request counts come second to the promise above, and every claim about
them is scoped to what was measured. Where CargoShip has been measured against
`s5cmd` and `rclone` is recorded in the [capability matrix](https://cargoship.app/project/verification)
and the [benchmarks](https://cargoship.app/reference/benchmarks), a dated record
(2026-09-11) that a larger benchmark series will replace. On a many-small-file
corpus (5,000 files, 9.9 MB, one run) CargoShip was the fastest tool tested and
made about 700× fewer S3 requests than `s5cmd`. **On a few large files, `s5cmd`
is faster.** If your data is a handful of big files, CargoShip's value is the
manifest, verification and cost tracking, not speed.

## Why not plain `aws s3 cp` or `rclone`?

Those tools copy files one-to-one, which turns a million-file dataset into a
million S3 requests with no packaging, manifest, or cost model. CargoShip packs
files into compressed archives, spreads the upload across S3 prefixes for
concurrency, records a manifest you can verify against, and can estimate cost
before you commit. See the [feature comparison](https://cargoship.app/reference/comparison)
for a side-by-side breakdown.

## Installation

```bash
# Homebrew (macOS/Linux)
brew tap scttfrdmn/tap && brew trust scttfrdmn/tap
brew install scttfrdmn/tap/cargoship

# Scoop (Windows)
scoop bucket add scttfrdmn https://github.com/scttfrdmn/scoop-bucket
scoop install cargoship

# Go install
go install github.com/scttfrdmn/cargoship/cmd/cargoship@latest
```

Pre-built binaries for macOS, Linux, and Windows are on the
[releases page](https://github.com/scttfrdmn/cargoship/releases). CargoShip
reads AWS credentials from the standard SDK chain (environment, shared config,
or IAM role); see [AWS setup](https://cargoship.app/start/aws-setup) for the
minimal IAM policy and the [installation guide](https://cargoship.app/start/install)
for more options.

## Common commands

| Command | Purpose |
|---------|---------|
| `cargoship estimate` | Model storage cost before uploading |
| `cargoship upload` | Pack, compress, and stream a directory to S3 |
| `cargoship sync` | Upload only new and changed files, for scheduled backups |
| `cargoship info` | Inspect an archive from its manifest, no download |
| `cargoship verify` | Check the manifest; `--deep` downloads and re-hashes the data |
| `cargoship restore` | Restore all (`--all`) or selected files from an upload |
| `cargoship budget` | Set and monitor per-project cost and volume budgets |
| `cargoship lifecycle` | Manage S3 lifecycle policies for stored archives |

## Key differentiators

- **Streaming pipeline** — files stream from disk through compression to S3. No
  staging copy of your data is written to local disk (CargoShip keeps only small
  state files, such as resume state and the cost ledger, under `~/.cargoship/`),
  and memory stays bounded to about `chunk_size × workers`. A small upload (up to
  1,000 files, under 500 MB, averaging under 5 MB a file) skips packing and stores
  each file as its own object instead.
- **Multi-prefix sharding** — chunks are distributed across S3 prefixes, each
  with its own upload workers, so the shard count sets upload concurrency. CargoShip automatically
  selects between 4 and 32 shards when `--shard-count` is 0 (the default); if
  automatic selection fails, it falls back to 8. See
  [sharding](https://cargoship.app/guides/features/sharding).
- **Content-aware compression** — zstd compresses text and code well and skips
  already-compressed data. See [compression](https://cargoship.app/guides/features/compression).
- **Cost and budget controls** — estimate spend before uploading and enforce
  per-project cost and volume budgets on `upload`, `sync` and fleet agents. See
  [budgets](https://cargoship.app/guides/cost/budgets). Figures are AWS list
  prices unless you set your contract pricing (EDP, PPA, the GDEW egress waiver)
  under `cost_control.pricing`; budgets are then enforced net of it. See
  [how CargoShip prices](https://cargoship.app/guides/cost/pricing).
- **Open, portable format** — archives are `tar.zst` (or plain `.tar`) objects
  with a gzipped JSON manifest. See the [format spec](https://cargoship.app/reference/format/).

CargoShip suits research data, analytics output, long-term backup and
compliance retention, and cold-tier data-lake migration — anywhere a large file
count and predictable cost matter more than one-to-one file copies.

## Safety and portability

CargoShip only reads your source files. The one exception is
`upload --generate-dvc-files`, which writes `.dvc` files into the source
directory unless you pass `--dvc-output-dir`.

Archives use the open `tar.zst` format alongside a JSON manifest, so with an
unencrypted manifest and access to its objects and keys, an upload stays
recoverable with standard tools even without CargoShip installed: `gunzip` the
manifest, read it with `jq`, then unpack the chunks with `tar` and `zstd`. The
[format spec](https://cargoship.app/reference/format/#recovery-without-cargoship)
says what that takes: read access, KMS keys, a restore of archived objects,
and the decrypt for an encrypted manifest. A small upload's files are stored as
plain objects. No file is split: one larger than the chunk size gets a chunk
of its own, so each file comes out of one object whole. By default
the manifest records a SHA-256 for every chunk and file, so
`cargoship verify --deep` can prove the stored bytes are intact and
`cargoship restore` checks each file as it writes it. The
[format spec](https://cargoship.app/reference/format/) documents the layout in
full.

## Documentation

Full documentation lives at **[cargoship.app](https://cargoship.app)**.

### Getting started
- [Quick Start](https://cargoship.app/start/quickstart) — zero to a verified upload in minutes
- [Installation](https://cargoship.app/start/install) — get CargoShip running in your environment
- [AWS Setup & Credentials](https://cargoship.app/start/aws-setup) — credentials and minimal IAM policy
- [How It Works](https://cargoship.app/intro/how-it-works) — the streaming pipeline, explained
- [What Is and Isn't Backed Up](https://cargoship.app/intro/data-safety) — symlinks, permissions, ownership, and what `verify` proves
- [Command Reference](https://cargoship.app/reference/) — every command and flag
- [Upgrading and Behaviour Changes](https://cargoship.app/start/upgrading) — what each release changed, and what to do
- [Troubleshooting](https://cargoship.app/reference/troubleshooting) — an error message, its cause and the fix
- [Limits and Sizing](https://cargoship.app/reference/limits) — sizes, counts and names CargoShip accepts

### Guides & tutorials
- [Use-case Tutorials](https://cargoship.app/tutorials/) — genomics, imaging, ML/DVC, lab data
- [Performance Tuning](https://cargoship.app/guides/features/optimization) — throughput knobs and benchmarks
- [Benchmarks & Methodology](https://cargoship.app/reference/benchmarks) — reproduce the numbers on your own hardware
- [Migration from rclone / aws cli](https://cargoship.app/tutorials/migrating) — switching to CargoShip
- [upload vs. create upload](https://cargoship.app/guides/upload-vs-create-upload) — the advanced tuning variant
- [Fleet Mode](https://cargoship.app/enterprise/) — unattended write-only backup agents, for example on a NAS, with signed config and heartbeats

### Cost & format
- [Estimating Costs](https://cargoship.app/guides/cost/estimate) — model spend before uploading
- [How CargoShip Prices](https://cargoship.app/guides/cost/pricing) — live and built-in prices, contract pricing, and which command uses which
- [Budgets & Quotas](https://cargoship.app/guides/cost/budgets) — project-based cost and volume tracking
- [Lifecycle & Storage Tiers](https://cargoship.app/guides/cost/lifecycle) — tier selection and retrieval costs
- [Archive & Manifest Format Spec](https://cargoship.app/reference/format/) — the open, portable format

### Project
- [Architecture](https://cargoship.app/project/architecture) — system design
- [Project Maturity & Compatibility](https://cargoship.app/project/maturity) — which components are stable, alpha, beta or experimental
- [Tester Brief](https://cargoship.app/project/beta-testing) — what to try, what's known-rough, how to report
- [Capability Verification](https://cargoship.app/project/verification) — every capability mapped to the evidence that proves it (CI-checked)
- [Roadmap — removed & deferred capabilities](https://cargoship.app/project/roadmap) — candidate future work, not shipping features
- [Comparison](https://cargoship.app/reference/comparison) — CargoShip vs. other tools
- [Contributing](CONTRIBUTING.md) — how to get involved
- [Security Policy](SECURITY.md) — reporting vulnerabilities

## Project status and license

CargoShip is at **v0.57.0** and is alpha. Until the
[format freeze](https://cargoship.app/project/maturity#format-freeze)
(planned for v0.59.0, before beta), a release may refuse data written by an
older one: v0.58.0, the alpha reset, reads only what v0.58.0 or a later release
wrote (the [format floor](https://cargoship.app/reference/format/#format-floor-since-v0-58-0)). Read
[Upgrading](docs/start/upgrading.md) before you upgrade. CLI behaviour can also
change between minor releases. The
[maturity page](https://cargoship.app/project/maturity) says what is stable and
what is still evolving. To report a security issue, see [SECURITY.md](SECURITY.md).

Licensed under the Apache License 2.0; see [LICENSE](LICENSE). Originally
inspired by Duke University's [SuitcaseCTL](https://gitlab.oit.duke.edu/devil-ops/suitcasectl)
research project, now an independent project.

## Support

- Documentation: [cargoship.app](https://cargoship.app)
- Issues: [GitHub Issues](https://github.com/scttfrdmn/cargoship/issues)
- Community: [GitHub Discussions](https://github.com/scttfrdmn/cargoship/discussions)
