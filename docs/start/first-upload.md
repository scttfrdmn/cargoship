---
prev:
  text: AWS setup & credentials
  link: /start/aws-setup
next:
  text: Verify & restore it
  link: /start/verify-and-restore
---

# Your first upload

The [Quick Start](/start/quickstart) got you a working upload. This page explains
what actually happened, so you can adjust it for real datasets.

## The command

```bash
cargoship upload ./my-data s3://my-bucket/archives/
```

Two positional arguments:

- **`./my-data`** — the source directory to archive (walked recursively).
- **`s3://my-bucket/archives/`** — the destination bucket and key prefix.
  `s3://my-bucket/archives/` and `s3://my-bucket/archives` are the same location,
  and `s3://my-bucket` uploads to the bucket root. Inside the prefix every
  character counts, as it does to S3: `s3://my-bucket/a//b` is the prefix `a//b`,
  not `a/b`, and every object of an upload there is under `a//b/uploads/<id>/`.
  A prefix that names the bucket root by a detour, such as
  `s3://my-bucket/.` or `s3://my-bucket/a/..`, exits `2`. For the bucket root,
  give no prefix
  ([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)). So does one
  that climbs above the bucket root, such as `s3://my-bucket/..` or
  `s3://my-bucket/a/../..`: AWS
  [documents](https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-keys.html)
  a key whose `..` segments outnumber the segments before them as invalid.

## What CargoShip does

1. **Scans** `./my-data`, recording each regular file's path, size and modification
   time. Symbolic links inside it (which aren't followed), FIFOs, sockets, devices
   and empty directories are not scanned, and each such link or special file is
   named in a warning on stderr. If `./my-data` is itself a link to a directory,
   CargoShip follows it and backs up that directory (see
   [what is and isn't backed up](/intro/data-safety)). A source that holds nothing else fails with "nothing to
   upload", and a file whose name isn't valid UTF-8 fails the run.
2. **Chunks** the files into archive-sized groups and **shards** them across S3
   prefixes for parallel upload.
3. **Compresses** each chunk with Zstandard, choosing a level suited to the
   content (a chunk of mostly already-compressed files is stored as plain `.tar`).
4. **Uploads** chunks concurrently, then writes a **manifest** describing where
   everything went. By default the manifest records a SHA-256 and an MD5 for every
   file. A file that vanishes, is replaced or changes while CargoShip reads it is
   **left out** (since v0.53.0): the upload stores every other file, writes its
   manifest without that one, names it on stderr and in `--json`'s
   `skipped_files`, and exits `1`. That exit `1` means "stored without these
   files", not "nothing stored". Run the upload again once they hold still, or
   back up files that are always being written, such as a live database, from
   a snapshot (see
   [Backing up live data](/guides/backing-up-live-data) and
   [Files that change during the upload](/intro/data-safety#files-that-change-during-the-upload)).
5. Prints a summary with the upload's `s3://…/uploads/<upload-id>` URL and the
   commands to verify, inspect and list it. The upload ID is the date plus 16 hex
   digits, like `20261203-9f3a6c2e1b0d4f57` (an upload made before v0.51.0 has 8,
   like `20260721-a1b2c3d4`). Save the URL: that's how you refer to this
   upload from now on.

No staging copy of your data is written to local disk; it streams straight to S3.
CargoShip does keep small state files under `~/.cargoship/`: resume state while
the upload runs, a cost ledger, and caches.

::: info Small uploads skip packing
When a tree has at most 1,000 files, under 500 MB in total and under 5 MB per file
on average, `upload` and `sync` use **direct upload**: each file becomes its own
S3 object under `uploads/<upload-id>/files/`, uncompressed, with no chunks or
shards. Most first test uploads take this path; the output says
`Using direct upload mode`. Everything else on these pages works the same either
way. `--encrypt-manifest` always packs, so object keys never reveal file names.
:::

The full layout of both forms is under
[What lands in S3](/intro/how-it-works#what-lands-in-s3).

## Useful flags for a first real run

| Flag | Why you'd use it |
|------|------------------|
| `--region us-east-1` | Rarely needed: without it CargoShip uses `AWS_REGION` or your profile's region, else the bucket's own ([how the region is chosen](/start/aws-setup#region)). |
| `--storage-class INTELLIGENT_TIERING` | Let S3 tier cold data automatically. |
| `--compression-level 9` | Pin every compressed chunk to one level, replacing [content-aware selection](/guides/features/compression). |
| `--shard-count 16` | Override the [adaptive shard count](/guides/features/sharding). |
| `--project my-study` | Count the upload against a [budget](/guides/cost/budgets) and in cost reports. |
| `--kms-key-id alias/my-key` | Store data and manifests with SSE-KMS under your key ([Encryption](/guides/features/encryption)). |
| `--quiet` | Suppress the progress display and the summary (good for scripts and logs). |

The full flag list is in the [upload command reference](/reference/commands/upload).

## Find your upload later

The upload ID is printed once, at the end. To find it again, list the uploads
under the prefix:

```bash
cargoship dataset list s3://my-bucket/archives
aws s3 ls s3://my-bucket/archives/uploads/
```

`dataset list` shows each upload as a dataset whose ID is its upload ID. A series
of `sync` runs appears as one dataset with several versions; see
[Keep it current](/start/keep-it-current).

## If it's interrupted

If the upload is killed part-way (Ctrl-C, a crash, a closed SSH session), run the
same command again. In a terminal you're asked whether to resume; in a script, add
`--resume`, or a new upload starts and the partial one stays in S3, billed. Since
v0.51.0, `cargoship delete s3://BUCKET/PREFIX/uploads/<upload-id>` removes a
partial upload you won't resume (`--dry-run` previews it). See
[Resuming interrupted uploads](/guides/resuming).

## Preview cost first (optional)

```bash
cargoship estimate ./my-data --show-comparison
```

This shows projected storage and request cost, and how CargoShip's chunking
compares with a naive per-file upload, without touching S3. It prices the
uncompressed size, so the real bill is usually lower. It reads prices from the
AWS Price List, so without credentials it warns on stderr and uses CargoShip's
built-in table; pass `--offline-pricing` to use the table on purpose (see
[How CargoShip prices](/guides/cost/pricing)).

## Which upload command?

There are two upload paths. Use `cargoship upload` (this one) — it's the canonical
command with the richest feature set (tiering, dedup, encryption, incremental,
DVC). The streaming-pipeline variant `cargoship create upload` exists for specific
tuning needs; see [upload vs. create upload](/guides/upload-vs-create-upload) for
when to pick which.

## Next

- [Verify & restore it](/start/verify-and-restore) — prove the round trip.
- [Uploading data](/guides/uploading) — the full guide, including sharding,
  tiering, dedup, and incremental sync.
