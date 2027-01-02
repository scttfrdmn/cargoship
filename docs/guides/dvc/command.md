# Go `dvc` command

The CargoShip binary includes a `dvc` command group for working with DVC
(Data Version Control) metadata embedded in an upload's manifest. It does not
replace DVC — it lets CargoShip record and read which pipeline stage produced each
file, so you can inspect provenance and drive selective restores by stage.

## Recording stage metadata on upload

Upload with `--dvc-auto` to auto-discover stages from `dvc.yaml` and annotate every
file entry with its stage name:

```bash
cargoship upload ./data s3://my-bucket/dataset --dvc-auto
```

CargoShip reads the `dvc.yaml` at the top of the uploaded directory, matches each
file against the stages' `outs` by its path relative to that directory, and
stores the stage name on the file's entry in the manifest. An out with no file
extension is treated as a directory, so every file under it takes the stage. A
`dvc.yaml` anywhere else in the tree is not read. Once recorded, the `dvc`
subcommands below can read it back.

The stage names are written by storing the manifest again once the upload has
stored it. Since v0.52.0 that rewrite is stored only if the manifest is still the
one the upload stored. When another command changed it first, such as a
`balance` of the upload, the upload warns `DVC annotation manifest re-upload
failed`, and the manifest is left as that command stored it, without the stage
names. Before, the rewrite replaced it, and named the chunks the balance had
deleted. A store that gives no ETag for the manifest leaves nothing to check
against, so since v0.58.0 the rewrite is refused, and the upload exits `1` with
`DVC annotation manifest re-upload failed: … the store gave no ETag for it when
it was read …`, the manifest left as the upload stored it, without the stage
names ([#3150](https://github.com/scttfrdmn/cargoship/issues/3150)). Before,
the rewrite was a plain one, with a warning. Have the store, or the endpoint in
front of it, pass the `ETag` header on.

`--dvc-stage <name>` records one stage's command, deps, outs and params from
`dvc.yaml` and `dvc.lock` in the manifest. `--git-metadata` records the commit,
branch, tag and remote of the git repository the source is in. If either can't
record what it was asked for, the upload is refused before anything is
stored ([#2317](https://github.com/scttfrdmn/cargoship/issues/2317)):

- Exit `2` when the flag can't apply to the source. That is a `--dvc-stage`
  that `dvc.yaml` doesn't have, or no `dvc.yaml` at all (since v0.51.0), or a
  `--git-metadata` source that isn't in a git repository, or whose repository
  has no commit yet (since v0.54.0).
- Exit `1` when the metadata can't be read: a `dvc.yaml` or `dvc.lock` that
  can't be read or parsed, git not installed, or any other git failure. The
  error repeats git's message, such as its "detected dubious ownership" refusal
  of a repository another user owns (common when running as root on a NAS
  share; `git config --global --add safe.directory <path>` allows it), or says
  git ran past 15 seconds.

Before v0.54.0 these cases only warned, and the upload exited `0` with no
DVC or git metadata in its manifest, and `"error": null` under `--json`. Fix
the cause, or run without the flag to upload without that metadata. A
`dvc.lock` that's missing, or that has no entry for the stage yet, isn't an
error: the stage is recorded from `dvc.yaml` alone.

## Inspecting stages

### `dvc stages` — list pipeline stages

```bash
cargoship dvc stages s3://my-bucket/dataset/uploads/20260721-a1b2c3d4e5f60718
```

Lists each DVC stage found in the manifest with its file count. Add `--json` for
machine-readable output. `--region` is rarely needed: without it the region comes
from `AWS_REGION` or your profile, else the bucket's own ([how the region is chosen](/start/aws-setup#region)).

### `dvc status` — compare local files against the archive

```bash
cargoship dvc status ./data s3://my-bucket/dataset/uploads/20260721-a1b2c3d4e5f60718 --stage train
```

Reports which local files are unchanged, modified, or missing relative to the
archived manifest. The local path stands for the directory that was uploaded:
each file is looked up at its path relative to the upload's source, the same
layout `dvc export` writes. A file is compared by its MD5. When the manifest
records none for it (an upload made with `--no-file-checksums`), a file that is
present reports `cannot compare (no checksum)` rather than `unchanged`.

Since v0.52.0 each file is opened as an upload opens a source file
([#1821](https://github.com/scttfrdmn/cargoship/issues/1821)). A link isn't
followed, and a FIFO, socket or device isn't opened, so one can't hang the
command. Such a file, or a directory, reports
`cannot compare (not a regular file)`, and one line on stderr, after the
results, sums them up
([#1829](https://github.com/scttfrdmn/cargoship/issues/1829)). A Windows
reparse point that is neither a link nor a directory, such as a OneDrive
placeholder file, also gets a warning of its own, which gives its reparse tag.
A file that can't be read, or one below a linked directory (on Windows, a
junction or mount point too), reports `cannot compare (unreadable)`, and the
reason goes to stderr. Before, these were reported `missing`, or a link's
target was compared. A checkout made with DVC's `symlink` cache type holds
links, so check one made with the `copy`, `reflink` or `hardlink` type. Since
v0.52.0, too, a local path that doesn't exist, or isn't a directory, is a
usage error (exit 2). Before, every file was reported `missing`.
`--stage` filters the comparison to files from one DVC stage; `--json` and
`--region` behave as above.

`dvc status` covers only the files the manifest records: a file added locally
since the upload isn't listed. Each line names the file by its path under the
local directory you passed (since v0.47.0; it used to print the path recorded at
upload). With `--json`, `local_path` is that path and `path` the recorded one.
Reading a file to
hash it costs local disk I/O for the whole tree, but no S3 transfer beyond the
manifest.

### `dvc export` — regenerate `.dvc` sidecar files

```bash
cargoship dvc export s3://my-bucket/dataset/uploads/20260721-a1b2c3d4e5f60718 ./dvc-files
```

Downloads the manifest and writes one `.dvc` sidecar per file, at the file's
path relative to the upload's source. Each records the file's MD5 (the hash DVC
compares), its size, and the CargoShip object that holds it. The output
directory can be given as the second argument or with `--output-dir` (default
`dvc-files`). An existing `.dvc` file is kept, and counted as kept, unless you
pass `--force`, which replaces it. Only a regular file there counts. A
symlink, a directory or another non-regular file at a sidecar's path stops
the export with an error (exit 1), with `--force` too, and is left as it was.
The error says how far the export got, such as `wrote 2 of the 5 .dvc files
before it, and kept 1 existing one`. Before v0.54.0, without `--force`, a directory or a FIFO there was counted as
a kept sidecar, so the file had none, and `--force` replaced a FIFO
([#2366](https://github.com/scttfrdmn/cargoship/issues/2366)).
`cargoship upload --generate-dvc-files` writes the same sidecars
straight after an upload, into `--dvc-output-dir` (default: the source
directory). Since v0.53.0, `--dvc-output-dir` without `--generate-dvc-files`
is a usage error (exit 2), and a `--generate-dvc-files` or `--dvc-auto` step
that fails makes the upload exit 1. The upload is kept, and the error names it
("upload ID is stored ..., but --generate-dvc-files failed: ..."). Before, the
step only warned, and the upload exited 0. The `--cache-dir` and
`--dvc-cache-dir` flags those two commands used to list never had an effect, and
are gone since v0.58.0: passing one is an unknown flag (exit 2).

Since v0.52.0, a Windows writer's version is laid out as `restore` lays it out,
on any OS. Each `\` in its paths is read as a separator, and an absolute path's
drive is dropped. So under the root `C:\data`, `C:\data\sub\y.txt` gets
`sub/y.txt.dvc`. In a version with no root, `D:\data\x.txt` gets
`data/x.txt.dvc`. A relative root (`.\data`, `data`, `.`) is laid out the same
way. Before, on macOS and Linux each such path was one file name, holding the
whole Windows path. `dvc status` looks each local file up at the same path.

CargoShip takes each file's MD5 as it uploads it, in the same pass that takes
its SHA-256, whenever per-file checksums are on (the default). A file with no
MD5, from an upload made with `--no-file-checksums` or before v0.46.0, gets no
sidecar. The MD5 is of the file's raw bytes, and each sidecar says so with
`hash: md5`, the DVC 3 format. DVC 3 reads a sidecar without that line as a
DVC 2 one, hashing a text file after converting its CRLF line endings to LF, so
a CRLF text file in a sidecar written before v0.47.0 can look modified. Run
`cargoship dvc export --force` to rewrite those sidecars. The sidecars target
DVC 3, which dvc-cargoship requires.

A version whose files aren't all under the source root it records (a chain
uploaded from different directories, or one a prune compacted) is refused, as
`download` refuses it: a file a newer version replaced would get a sidecar
too, at its whole path. `--allow-mixed-roots` writes them anyway. `dvc stages`
and `dvc status` read such a version and warn on stderr, so their `--json`
output is unchanged ([#1713](https://github.com/scttfrdmn/cargoship/issues/1713),
[restoring](/guides/restoring)).

Since v0.54.0, an export is also refused, before it writes anything, if two
files' sidecars would be one file in the output directory
([#2413](https://github.com/scttfrdmn/cargoship/issues/2413)). On a directory
that ignores case, such as macOS's default APFS volume, `Data.csv.dvc` and
`data.csv.dvc` are one file. The same holds for two names that differ only in
Unicode normalization (NFC or NFD), on a volume that ignores it. The names are
compared as `restore` compares the paths it writes. The error names both
files of each pair and the sidecar paths that are one file. It spells out two
names that print alike (`"caf\u00e9.txt"` and `"cafe\u0301.txt"`), and marks a
pair from two versions of a chain `(older)` and `(newer)`. Before, the export wrote
`Data.csv.dvc`, then found it at `data.csv.dvc` and counted it as an existing
sidecar it kept, so `data.csv` had none and the export exited 0. With `--force`,
`data.csv`'s sidecar replaced `Data.csv`'s. `upload --generate-dvc-files` then
writes no sidecar either: its step fails, and the upload, which is kept, exits 1.
To get the sidecars, do either of these:

- Export to a directory on a volume that tells the names apart, as most Linux
  file systems do. A case-sensitive APFS volume tells case apart, but no APFS
  volume tells NFC from NFD.
- Export a version without such a pair. Rename one file of each pair at the
  source if both are still there. Then upload a full version: a plain `upload`
  (a new dataset), or `sync --force`. A pair from two versions of a chain
  persists in every later incremental version, since a sync without
  `--track-deletes` keeps the older version's name. So renaming at the source
  and running a plain `sync` is not enough.

## Restoring by stage

Once stages are recorded, you can restore everything a stage produced with
[`cargoship restore --dvc-stage`](/guides/restoring).

## See also

- [DVC integration overview](/guides/dvc/).
- [Python dvc-cargoship plugin](/guides/dvc/plugin).
- [Restoring files](/guides/restoring) — restore by `--dvc-stage`.
- Reference: [DVC commands](/reference/commands/dvc).
