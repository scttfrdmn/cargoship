---
prev:
  text: Your first upload
  link: /start/first-upload
next:
  text: Keep it current
  link: /start/keep-it-current
---

# Verify & restore it

An archive you can't get back isn't a backup. This step proves the round trip:
inspect the upload, prove the stored data is intact, and get files back.

Throughout, replace the URL with the `s3://…/uploads/<upload-id>` URL that
`cargoship upload` printed.

## Inspect the manifest

See what's in the upload without downloading any data:

```bash
cargoship info s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

This reads the manifest and prints totals (files, bytes, chunks, shards),
compression ratio, and encryption status. Add `--verbose` for per-shard detail or
`--json` for scripting. To list individual files:

```bash
cargoship list s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 --pattern '*.fastq'
```

`list` prints each file with the absolute path it had when it was uploaded.
`--pattern` is a shell glob matched against the path relative to the uploaded
directory, the full path, or the file's name. So `'*.fastq'` matches by name, and
`'run1/*.fastq'` matches the files in `run1/` (since v0.51.0; before, a directory
needed the full path). A malformed pattern is a usage error. Add `--json` for one
JSON document with the same files.

## Prove the data is intact

```bash
cargoship verify --deep s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

`--deep` downloads every stored object, recomputes its SHA-256 and compares it,
and each file in it, with the checksums recorded at upload. It exits non-zero if
anything is missing, corrupted, or still in Glacier, so it's safe to use in
scripts. It costs GET requests and the transfer of the whole upload.

| Command | What it proves | Reads your data? |
|---|---|---|
| `verify --quick` | The manifest's version, metadata and shard counts are present | No |
| `verify` | The manifest is internally consistent: counts, references and totals agree | No |
| `verify --deep` | The bytes in S3 are the bytes that were uploaded | Yes, all of it |

A plain `verify` pass means the manifest is consistent, not that the data is
there: it can't see a chunk that is missing or damaged in S3. Its output ends with
a reminder:

```
✅ Manifest is consistent and describes 4 files
   💡 Run with --deep to download the stored data and check it against the manifest's checksums
```

See [Verifying integrity](/guides/verifying) for the details.

## Restore a file

Get a single file back into a local directory:

```bash
cargoship restore s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./restored \
  --file path/inside/dataset.txt
```

`--file` takes the path relative to the directory you uploaded (or the full
recorded path, or just the file name when only one file has it). Restore checks
each file's SHA-256 as it writes it. If the file returns byte-for-byte, the full
pipeline (compress → shard → upload → manifest → restore) is proven working.

## Restore everything

For a disaster-recovery drill, restore the whole upload into an **empty**
directory:

```bash
cargoship restore s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./full-restore --all
```

Files come back at their paths relative to the uploaded directory, with their
modification times.

::: warning Restore refuses to replace files
If any file it would write already exists in the output directory, the restore is
refused before anything is written, and the conflicting files are listed:

```
refusing to restore: 1 file(s) already exist at the destination and would be
replaced (path/inside/dataset.txt); re-run with --overwrite to replace them or
--skip-existing to keep them
```

So restoring `--all` into `./restored` after the single-file restore above is
refused. Pick a new directory, or add `--skip-existing` (keep what's there and
restore the rest) or `--overwrite` (replace the existing files, each one
atomically).
:::

There are other ways to choose files (`--hash`, `--git-commit`, `--dvc-stage`),
and a `sync` dataset can be restored as of an earlier version; see
[Restoring files](/guides/restoring).

::: tip Glacier & Deep Archive
If you uploaded to a cold storage class, the chunks must be **thawed** before they
can be read. `restore` requests that, can price it first (`--dry-run`,
`--max-restore-cost`, `--tier`), and either waits (`--wait`) or exits with code
`75` and a saved job you finish later. See
[Restoring files](/guides/restoring#glacier).
:::

## Browse interactively (optional)

To explore an archive like a filesystem without extracting it:

```bash
cargoship shell s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

Then `ls`, `cd`, `cat`, `stat`, `find`, and `get` inside the archive. See
[Browsing archives](/guides/browsing).

## Next

- [Keep it current](/start/keep-it-current) — sync only what changed, then schedule it.
- [Verifying integrity](/guides/verifying) and [Restoring files](/guides/restoring)
  for the full commands.
