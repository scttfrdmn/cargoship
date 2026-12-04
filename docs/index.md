---
layout: home

hero:
  name: CargoShip
  text: High-performance S3 data archiving
  tagline: Stream large datasets straight to S3 — sharded, compressed, verifiable, and cost-aware. Your data lands in an open, portable archive format you can read with or without CargoShip.
  image:
    src: /hero.png
    alt: CargoShip — a container ship sailing on a cloud
  actions:
    - theme: brand
      text: Quick Start
      link: /start/quickstart
    - theme: alt
      text: How it works
      link: /intro/how-it-works
    - theme: alt
      text: View on GitHub
      link: https://github.com/scttfrdmn/cargoship

features:
  - icon: 🚢
    title: Streaming pipeline
    details: Scanner → Chunker → Archiver → Uploader, connected over io.Pipe. No staging copy of your data is written to local disk, and memory stays bounded regardless of dataset size.
    link: /intro/how-it-works
    linkText: How it works
  - icon: ⚡
    title: Multi-prefix sharding
    details: Chunks are spread across several S3 prefixes, each with its own upload workers, so the adaptive shard count (4–32) sets how many uploads run at once.
    link: /guides/features/sharding
    linkText: Learn more
  - icon: 🗜️
    title: Content-aware compression
    details: Streaming tar + Zstandard with per-content-type levels, plus optional Magika AI file-type detection to compress smarter.
    link: /guides/features/compression
    linkText: Learn more
  - icon: 💰
    title: Cost & budget controls
    details: Estimate before you upload, set cost and volume budgets that upload, sync and fleet agents enforce, and track estimated spend by project, at list prices or net of your contract pricing (EDP, PPA, GDEW).
    link: /guides/cost/pricing
    linkText: Learn more
  - icon: 🔒
    title: Encryption & integrity
    details: SSE-KMS for data and manifests, optional envelope-encrypted manifests, and per-file SHA-256 checksums that verify --deep and restore check against the stored bytes.
    link: /guides/features/encryption
    linkText: Learn more
  - icon: 📖
    title: Open, portable format
    details: Plain tar.zst objects (or one object per file for small uploads) plus a documented, gzipped JSON manifest (v2.2). Extract your data with gunzip, tar and zstd even without CargoShip installed; files split across chunks must be joined, and KMS-encrypted data needs the key.
    link: /reference/format/
    linkText: Read the spec
---

## Get where you're going

CargoShip archives large research and backup datasets to Amazon S3 and gets them
back. It is built for trees of many files, where packing them into chunks saves
time and S3 requests. Pick the path that fits you:

- **New here?** Start with [How it works](/intro/how-it-works) for the mental model,
  then run the [Quick Start](/start/quickstart) to upload, verify and restore in a
  few minutes.
- **Know what you want?** Jump to a [use-case tutorial](/tutorials/) (genomics, imaging,
  ML/DVC, lab data) or the [command reference](/reference/).
- **Building tooling on top?** Read the [canonical archive & manifest format spec](/reference/format/).

### Install

::: code-group

```bash [Homebrew]
brew tap scttfrdmn/tap && brew trust scttfrdmn/tap
brew install scttfrdmn/tap/cargoship
```

```bash [Go]
go install github.com/scttfrdmn/cargoship/cmd/cargoship@latest
```

```bash [Binary]
# Download the latest release for your platform from:
# https://github.com/scttfrdmn/cargoship/releases/latest
```

:::

Then send your first dataset to S3:

```bash
cargoship upload ./my-data s3://my-bucket/archives/
```

See [Install](/start/install) for all methods and [Your first upload](/start/first-upload)
for a line-by-line walkthrough.
