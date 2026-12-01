# Restoring files

`cargoship restore` gets targeted files back out of an archive without
downloading the whole dataset, and — unlike [`download`](/guides/downloading) —
it handles Glacier / Deep Archive retrieval. You select what to restore by
content hash, exact path, Git commit, or DVC pipeline stage, and CargoShip
downloads only the chunks that contain those files. The full flag list lives in
the [command reference](/reference/commands/inspect).

```bash
cargoship restore S3_URL OUTPUT_DIR [selection flags]
```

```bash
cargoship restore s3://my-bucket/archives/uploads/20260721-a1b2c3 ./out \
  --file data/train.csv --file models/model.pkl
```

## Selecting what to restore

Pick one selection mode, or combine `--file` with the others:

- `--hash` — restore a single file by its MD5 content hash.
- `--file` — one or more exact file paths (repeatable).
- `--git-commit` — all files associated with a specific Git commit SHA.
- `--dvc-stage` — all files produced by a named DVC pipeline stage.

```bash
# By MD5 content hash
cargoship restore s3://my-bucket/.../20260721-a1b2c3 ./out \
  --hash d8e8fca2dc0f896fd7cb4cb0031ba249

# Everything a DVC stage produced
cargoship restore s3://my-bucket/.../20260721-a1b2c3 ./out \
  --dvc-stage preprocess

# Everything tied to a Git commit
cargoship restore s3://my-bucket/.../20260721-a1b2c3 ./out \
  --git-commit 4fa59ee
```

`--hash` looks the hash up among the MD5s CargoShip records as it uploads each
file, in the same pass that takes the file's SHA-256. They are recorded whenever
per-file checksums are on, which is the default. An upload made with
`--no-file-checksums`, or before v0.46.0, has none, so `--hash` finds nothing in
it; restore by `--file` instead. When several files have the same content,
`--hash` restores one of them.

The `--git-commit` and `--dvc-stage` modes read the provenance metadata CargoShip
records at upload time, so you can reconstruct exactly the inputs or outputs of a
pipeline run. See [DVC integration](/reference/commands/dvc) for how stages are
tracked.

## Integrity: verified as it restores

Restore verifies content **as it writes**. Each file's SHA-256 is recomputed
from the bytes coming out of the archive and compared against the checksum
recorded at upload time; on a mismatch CargoShip fails that file rather than
writing corrupt data to disk. This is on by default and covers both direct and
chunked storage.

A file with no checksum of its own (an upload made with `--no-file-checksums`) is
checked through its chunk instead. It is written aside and kept only once the
whole chunk has matched what the manifest records for it: the chunk's SHA-256,
or, for a chunk stored in frames, every frame's checksum. If the chunk doesn't
match, none of those files is written.

- `--no-verify` skips restore-time verification (faster, but a corrupted stored
  object would be written out silently). Leave it on unless you have a specific
  reason not to.

For the guarantee this backs and how to audit it yourself, see the
[Integrity model](/project/integrity).

## Output layout

By default, restored files are written under `OUTPUT_DIR` with their paths
reconstructed **relative to the upload root** — so a file uploaded from
`project/data/train.csv` lands at `OUTPUT_DIR/data/train.csv`. Paths are always
sanitized and confined to `OUTPUT_DIR` (absolute paths and `..` components can't
escape it).

- `--flatten` writes each restored file by **basename** directly into
  `OUTPUT_DIR`, ignoring its directory structure — convenient for pulling a
  handful of specific files without recreating deep trees. If two selected files
  share a basename, the restore is refused rather than one replacing the other.

### Files that already exist

Restore never replaces a local file silently. If any file it would write already
exists in `OUTPUT_DIR`, the restore is **refused before anything is written**, and
the conflicting files are listed. Choose what you want:

- `--overwrite` replaces the existing files. Each one is replaced atomically, so
  a failed restore leaves the existing file as it was.
- `--skip-existing` keeps the existing files and restores everything else.

The same flags apply to `download`, `browse` and `restore jobs download`. In
`cargoship shell`, use `get -f` to replace an existing file.

### File permissions

A restored file gets the permission bits it was archived with, so a `0600` key
comes back `0600` and a `0755` script stays executable. Setuid, setgid and
sticky bits are never restored. A file stored as its own object (the
direct-upload layout) has no recorded mode: it keeps the mode of the file it
replaces under `--overwrite`, and is otherwise created `0644`. While a file is
being written it is a `0600` temporary file in the same directory, so it is
never readable by others before its final mode is set.

```bash
# Recreate the directory structure (default)
cargoship restore s3://my-bucket/.../20260721-a1b2c3 ./out --file data/train.csv

# Drop the file straight into ./out as train.csv
cargoship restore s3://my-bucket/.../20260721-a1b2c3 ./out --file data/train.csv --flatten
```

## Glacier & Deep Archive {#glacier}

When the chunks you want live in Glacier Flexible Retrieval or Deep Archive, they
must be **thawed** before download. `cargoship restore` requests that retrieval
for you and reports the estimated cost:

- `--tier` — retrieval speed: `expedited` (1–5 min), `standard` (3–5 h,
  default), `bulk` (5–12 h), in any case. Faster tiers cost more. S3 has no
  expedited retrieval from DEEP_ARCHIVE, so `--tier expedited` is refused before
  anything is requested when a chunk to restore is in DEEP_ARCHIVE.
- `--wait` — block until the thaw finishes, then download automatically.
- `--restore-days` — how many days to keep the restored copy available (default 7).
- `--max-restore-cost` — abort if the estimated retrieval cost exceeds this USD limit.
  The check runs before any retrieval is requested, so an aborted restore costs nothing.
- `--dry-run` — show the size and estimated cost without requesting a retrieval or
  restoring anything.

```bash
cargoship restore s3://my-bucket/archives/uploads/20260721-a1b2c3 ./out \
  --dvc-stage train --tier standard --wait --max-restore-cost 5.00
```

```
Resolving --dvc-stage train against manifest...
  matched 12 files in 4 chunks (312 MB, Deep Archive)
Estimated retrieval cost: $0.62  (tier: standard, under --max-restore-cost 5.00)
Requesting Glacier restore for 4 chunks...
Waiting for restore to complete (tier: standard, ~3-5h)...
```

Always check the price first with `--dry-run` on Deep Archive data — bulk is the
cheapest tier, expedited the most expensive:

```bash
cargoship restore s3://my-bucket/.../20260721-a1b2c3 ./out \
  --dvc-stage train --dry-run
```

::: warning Retrieval costs real money
Glacier and Deep Archive charge per-GB retrieval fees on top of storage, and
`expedited` is billed at a premium. Use `--dry-run` to see the estimate and
`--max-restore-cost` as a hard ceiling so a large accidental restore can't run up
the bill.
:::

## Deferred restore jobs

Without `--wait`, a Glacier restore doesn't block for hours. Instead it requests
the thaw, saves a **job** under `$XDG_DATA_HOME/cargoship/restore-jobs/` (falling
back to `~/.cargoship/restore-jobs/`), and prints a job ID. You come back later
to finish the download:

```bash
# Kick off the thaw and walk away
cargoship restore s3://my-bucket/.../20260721-a1b2c3 ./out --dvc-stage train

# List saved jobs and their status
cargoship restore jobs list

# Poll S3; mark jobs 'ready' once all chunks are accessible
cargoship restore jobs check

# Download a job once it's ready
cargoship restore jobs download JOB_ID

# Tidy up completed/failed jobs (default: older than 24h)
cargoship restore jobs clean --older-than 72h
```

`restore jobs check` accepts an optional job ID to poll just one job;
`restore jobs download` takes `--cache-gb` to size the LRU chunk cache. See the
[command reference](/reference/commands/inspect) for the complete `restore jobs`
flags.

A restore that has to wait like this exits **`75`**, not `0`: the retrieval is
requested but nothing is restored yet, so a script can tell "restored" from
"come back later". `browse` does the same without `--wait`, and so does
`restore jobs download` on a job that is still pending. With `--json`, the
restore prints a status object instead of the restore statistics:

```json
{"status":"pending","job_id":"20260721-a1b2c3-...","chunks_pending":4,"chunks_requested":4,"tier":"standard","retrieval_cost_usd":0.62}
```

If the job can't be saved, the restore exits `1` (the object carries an `error`
field): the retrieval was requested, but nothing records the restore, so run it
again once the chunks are accessible. See [Exit codes](/reference/exit-codes).

::: warning Changed in v0.44.0
Earlier versions exited `0` here, so `cargoship restore ... && rm -rf ./local`
deleted the local copy with nothing restored
([#979](https://github.com/scttfrdmn/cargoship/issues/979)).
:::

## Best practices

::: tip
- **`--dry-run` any Glacier/Deep Archive restore** before committing — confirm
  size and cost first.
- **Cap spend with `--max-restore-cost`** in scripts so a bad selector can't
  trigger a huge bill.
- **Prefer `bulk` for large, non-urgent restores** and reserve `expedited` for
  genuine emergencies.
- **Use deferred jobs** (omit `--wait`) for long `standard`/`bulk` thaws instead
  of holding a terminal open for hours.
- **Restore by `--dvc-stage` or `--git-commit`** to rebuild an exact experiment
  input set rather than hunting for individual paths.
:::

## Interactive alternatives

- [`cargoship browse`](/guides/browsing) — a terminal UI to pick files and restore them.
- [`cargoship shell`](/guides/browsing) — navigate the archive (`ls`/`cd`/`cat`/`get`) and extract individual files.

## See also

- [Integrity model](/project/integrity) — verify-on-restore and the byte-identity claim.
- [Downloading & extracting](/guides/downloading) — for readable storage classes.
- [Concepts: restore vs. download](/intro/concepts#restore-vs-download).
- [Tier-aware storage](/guides/features/tiering) — how files end up in Glacier.
- Reference: [Inspection & retrieval](/reference/commands/inspect).
