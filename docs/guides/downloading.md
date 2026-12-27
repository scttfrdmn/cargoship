# Downloading & extracting

`cargoship download` pulls files out of an upload and extracts them locally. It
first fetches the manifest (its size grows with the number of files), works out which chunks hold the
files you asked for, and downloads only those chunks — so retrieving a handful of
files from a large archive never requires downloading the whole thing. The full
flag list lives in the [command reference](/reference/commands/inspect).

```bash
cargoship download S3_URL [OUTPUT_DIR]   # OUTPUT_DIR is required unless --dry-run
```

`S3_URL` is the upload's URL as `upload` prints it:
`s3://BUCKET/PREFIX/uploads/UPLOAD_ID`, or `s3://BUCKET/uploads/UPLOAD_ID` at the
root of a bucket. A URL without `uploads/UPLOAD_ID` is a usage error (exit 2).

## Downloading a whole upload

```bash
cargoship download s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./restored
```

CargoShip reads the manifest, downloads every chunk, decompresses, and
reconstructs the original directory tree under `./restored`.

Since v0.51.0, `download` refuses a manifest it can't trust, with exit `1`, and
writes nothing from it:

- **A plaintext manifest that isn't stored under the KMS key of the data**, which
  may have replaced an encrypted one. Find out how it got there, then pass
  `--trust-plaintext-manifest` if it's genuine (see
  [Recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).
- **A manifest that records another upload ID**, because the upload was copied or
  moved from that one. `--allow-relocated` reads it from this upload's own objects.

## Selective extraction

Most retrievals only need part of an archive. Narrow the extraction three ways —
CargoShip maps your selection to the chunks that actually contain those files and
skips the rest.

```bash
# By glob pattern
cargoship download s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./logs \
  --pattern "*.log"

# By path (comma-separated)
cargoship download s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./reports \
  --files "data/report.csv,data/summary.csv"

# By shard ID
cargoship download s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./restored \
  --shard-ids 0,2,4
```

- `--pattern` — a single shell glob, matched against each file's **name**, its
  path relative to the uploaded directory, or its full recorded path. `"*.log"`
  matches by name, and `"data/*.csv"` matches the CSV files in `data/` (since
  v0.51.0; before, it matched nothing and needed the full path). `*` doesn't
  cross a `/`. A malformed pattern is a usage error (exit `2`).
- `--files` — comma-separated paths, matched as
  [`restore --file`](/guides/restoring#selecting-what-to-restore) matches them:
  the path relative to the directory you uploaded (`data/report.csv`), the full
  absolute path the manifest records, or just a file name. A relative path matches
  the recorded path that ends with it, and a bare name matches by file name. If a
  path matches more than one file, the download is refused before anything is
  fetched and the candidates are listed. `cargoship list` shows the recorded
  paths.
- `--shard-ids` — comma-separated shard IDs, numbered from 0 to the upload's
  shard count minus 1 (the count varies by upload, so it isn't always 8);
  useful when you already know a shard's contents from
  [`cargoship info --verbose`](/guides/inspecting). An ID the upload doesn't
  have is refused (exit 2) before anything is downloaded. Before v0.52.0 it
  selected nothing, and the other shards were downloaded without a word.

Give at most one of the three; none downloads every file. Since v0.51.0 a
download with two is refused (exit 2). It used to apply only the first of
`--files`, `--pattern` and `--shard-ids`, in that order, and ignore the rest.
A selector given empty is refused too (exit 2) since v0.56.0: `--files ""`,
`--pattern ""`, and a `--files` list with an empty path in it (`--files
"a.csv,"`). Before, an empty `--files` or `--pattern` was read as no selector
and downloaded every file, exit 0, so a script whose `--files "$LIST"` came out
empty fetched the whole upload. An empty path was a path not found: the other
files were downloaded, then the download exited 1.
`--shard-ids ""` has always been refused as a bad flag value.

A selection that matches nothing is an error (exit 1), not an empty download.
A `--files` path that matches no file in the manifest gets a warning, and the
other files are downloaded. The download then counts it as a failed file and
exits 1 ("download incomplete: 1 of 2 file(s) failed"), as `restore --file`
does. Before v0.53.0 it said "Download complete!" and exited 0. A `--dry-run`
gives the warning and exits 0.

Ctrl-C (`SIGINT`) or `SIGTERM` stops a download since v0.55.0, as it stops a
restore ([Stopping a restore](/guides/restoring#stopping-a-restore)): the files
it finished are kept, the temporary files of those it was writing are removed,
and it exits `130` or `143`. Before, the signal killed it, and left the file it
was writing as a `.cargoship-restore-<hex>.tmp` file.

## Preview with --dry-run

Always safe to run first: `--dry-run` resolves your selection against the
manifest and reports what would download without transferring anything.

```bash
cargoship download s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./reports \
  --pattern "*.txt" --dry-run
```

For a small direct upload, that prints:

```
📥 Loading manifest: s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718
✅ Manifest loaded: 4 files, 0 chunks

📦 Selected 3 files (19 B uncompressed)

🔍 Dry run - would download (direct-upload objects):
    - /home/me/my-data/a.txt (6 B)
    - /home/me/my-data/hard.txt (6 B)
    - /home/me/my-data/sub/b.txt (7 B)

Total: 3 files, 19 B
```

A version whose manifests the download doesn't trust, such as a plaintext
manifest over KMS-encrypted data, is refused by the dry run too, since v0.55.0
([#2617](https://github.com/scttfrdmn/cargoship/issues/2617)). It prints the
plan, then exits `1` with the download's refusal, `dry run: download refused:
…`, and the flag that gets past it. It used to exit `0`. To judge the objects
the download would read, the dry run sends a `HEAD` of each, and judges it as
the download's read would, without reading data. That leaves out the files
`--skip-existing` keeps, and a file whose object is stored outside KMS, which
the download reads, isn't refused.

Files land under `OUTPUT_DIR` at their paths relative to the uploaded directory.
`--verbose` lists each selected file before downloading, and every recorded
failure after. `--workers` sets how many chunks (or direct-mode objects) download
and extract in parallel (default 16). `-r`/`--region` is rarely needed: without it
the region comes from `AWS_REGION` or your profile, else the bucket's own
([how the region is chosen](/start/aws-setup#region)).


## When to use restore instead

`download` works on files that are already in a **readable** storage class
(`STANDARD`, `STANDARD_IA`, `INTELLIGENT_TIERING` outside its archive tiers,
`GLACIER_IR`). If the chunks live in **Glacier Flexible Retrieval or Deep
Archive**, or in an `INTELLIGENT_TIERING` archive tier, they must be thawed
first — `download` cannot do that. It checks no chunk before it reads one, so
a file in a frozen chunk fails, and nothing is retrieved or billed. Its reason
names the chunk's storage class (or tier) and says to run `cargoship restore`
first. It also selects only by pattern, path, or shard. Reach for
[`cargoship restore`](/guides/restoring) when you need to:

- retrieve from Glacier / Deep Archive (see [Glacier & Deep Archive](/guides/restoring#glacier)), or
- select files by content hash, Git commit, or DVC pipeline stage, or
- see what the transfer will cost first. `download` and `verify --deep` print no
  data-transfer estimate; only `restore` and `browse` do. For one, run
  `cargoship restore S3_URL OUTPUT_DIR --all --dry-run` (or with `--file` for a
  selection). It prices the data transfer out without downloading anything.

See [restore vs. download](/intro/concepts#restore-vs-download) for the full
distinction.

## Best practices

::: tip
- **Filter, don't fetch everything** — `--pattern` or `--files` on a large
  archive saves both time and egress cost.
- **`--dry-run` before big pulls** to confirm the match count and size.
- **Match the region** with `-r` (or `AWS_REGION`) to avoid cross-region latency.
- **Download into a fresh directory.** `download` refuses to replace existing
  files unless you pass `--overwrite` (or `--skip-existing` to keep them).
:::

## See also

- [Restoring files (incl. Glacier)](/guides/restoring).
- [Browsing archives (TUI/shell)](/guides/browsing) — pick files interactively.
- [Listing & inspecting uploads](/guides/inspecting) — see what's inside first.
- [Concepts: restore vs. download](/intro/concepts#restore-vs-download).
- Reference: [Inspection & retrieval](/reference/commands/inspect).
