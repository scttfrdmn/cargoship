---
layout: home

hero:
  name: CargoShip
  text: Verifiable data archiving at scale
  tagline: Data worth preserving.
  image:
    src: /hero.png
    alt: CargoShip — a container ship sailing on a cloud
  actions:
    - theme: brand
      text: Quick Start
      link: /start/quickstart
    - theme: alt
      text: Verification reports
      link: /project/verification-reports
    - theme: alt
      text: View on GitHub
      link: https://github.com/scttfrdmn/cargoship

# Icons: Lucide (ISC License), as SVG files in docs/public/icons/ with the
# license beside them. No icon package: the six files are the whole set.
features:
  - icon:
      src: /icons/archive.svg
      wrap: true
    title: Open archive format
    details: Plain tar.zst objects (or one object per file for small uploads) plus a documented, gzipped JSON manifest (v2.3). Without CargoShip installed, gunzip, tar and zstd extract your data. SSE-KMS data needs its key, and an encrypted manifest also needs an AES-256-GCM decrypt. Each file is stored whole in one object.
    link: /reference/format/
    linkText: Read the spec
  - icon:
      src: /icons/shield-check.svg
      wrap: true
    title: SHA-256 verification
    details: By default the manifest records a SHA-256 for every file and chunk. verify --deep re-reads the stored bytes against them, restore checks each file it writes, and every release tag runs a verification lane against real S3.
    link: /project/verification-reports
    linkText: See the reports
  - icon:
      src: /icons/file-search.svg
      wrap: true
    title: Selective recovery
    details: Restore one file, several, the files of a Git commit or a DVC stage, or everything. CargoShip downloads only the chunks that hold them, and handles Glacier and Deep Archive retrieval.
    link: /guides/restoring
    linkText: Restoring files
  - icon:
      src: /icons/coins.svg
      wrap: true
    title: Cost-aware transfer
    details: Packing many files into a few compressed chunks cuts S3 requests. Estimate before you upload, and set cost and volume budgets that upload, sync and fleet agents enforce, at list prices or net of your contract pricing (EDP, PPA, GDEW).
    link: /guides/cost/pricing
    linkText: Learn more
  - icon:
      src: /icons/workflow.svg
      wrap: true
    title: Streaming pipeline
    details: Scanner → Chunker → Archiver → Uploader, connected over io.Pipe and spread across 4–32 S3 prefixes. No staging copy of your data is written to local disk, and memory stays bounded regardless of dataset size.
    link: /intro/how-it-works
    linkText: How it works
  - icon:
      src: /icons/lock-keyhole.svg
      wrap: true
    title: Encryption
    details: SSE-KMS for data and manifests, and optional envelope-encrypted manifests (upload --encrypt-manifest).
    link: /guides/features/encryption
    linkText: Learn more
---

Your data will come back. You can prove it. With an unencrypted manifest, you don't need CargoShip to recover it.

CargoShip archives large directory trees to Amazon S3 in an open format: `tar.zst`
objects and a documented JSON manifest that, by default, records a SHA-256 for
every file and chunk. `cargoship verify --deep` re-reads the stored bytes and
checks them against those hashes, and `cargoship restore` checks each file as it
writes it, whether that's one file or the whole tree. Without CargoShip, `gunzip`,
`jq`, `tar` and `zstd` get the data back from an upload with an unencrypted
manifest ([manual extraction](/reference/format/archive-layout#manual-extraction-with-standard-tools)).
An encrypted manifest (`upload --encrypt-manifest`) also needs its KMS key and an
AES-256-GCM decrypt ([encryption](/reference/format/encryption)). Every release tag runs a verification
lane against real S3, and each release's dated report is on the
[verification reports](/project/verification-reports) page.

Speed comes second to that, and its claims are scoped to what was measured. On a
many-small-file corpus (5,000 files, 9.9 MB, one run, 2026-09-11) CargoShip was the
fastest tool tested and made about 700× fewer S3 requests than `s5cmd`. **On a few
large files, `s5cmd` is faster.** The [benchmarks](/reference/benchmarks) give the
numbers and how to reproduce them.

## Get where you're going

It is built for research and backup datasets with many files, where packing them
into chunks saves time and S3 requests. Pick the path that fits you:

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
