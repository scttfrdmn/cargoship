# Incremental sync

`cargoship sync` keeps an S3 archive in step with a local directory by uploading
only the files that are new or have changed since the last run. The first sync
uploads everything (like [`cargoship upload`](/guides/uploading)); every sync
after that reads the previous manifest, compares it against the current
filesystem, and transfers just the differences — then writes a new manifest that
references the prior one. The exhaustive flag list lives in the
[command reference](/reference/commands/upload).

```bash
cargoship sync SOURCE_DIR s3://BUCKET/PREFIX/
```

`s3://BUCKET/PREFIX/` and `s3://BUCKET/PREFIX` name the same location, and
`s3://BUCKET` syncs to the bucket root. A prefix that names the bucket root by
a detour (`s3://BUCKET/.`, `s3://BUCKET/a/..`) exits `2`
([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)): sync to
`s3://BUCKET`, or to the prefix you meant. So does one that climbs above the
bucket root (`s3://BUCKET/..`, `s3://BUCKET/a/../..`), whose keys AWS
[documents](https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-keys.html)
as invalid. Before v0.44.0 the trailing slash and the
bucket root put the manifest at `PREFIX//uploads/…` and `/uploads/…`, where the
next sync never looked, so every run was a full upload. Sync still reads those
older manifests. One exception: a chunked sync written under a trailing-slash
prefix stored its chunks at `PREFIX//uploads/…` keys that restore doesn't read.
The next sync uploads a full version rather than build on that one, and prints
a warning when it does.

## How sync finds the previous version

Each sync lists the manifests under the prefix whose recorded source is the same
**absolute** path as this run's source (a relative path is resolved first). That
includes a plain `cargoship upload` of the same directory to the same prefix, so
a first sync after an upload is incremental. Of those, it builds on the head of
the dataset written most recently: the version no other version builds on, or,
if the dataset forked, the highest-numbered one (the HEAD that `restore` picks).

Since v0.51.0 the head is found by following the versions' links, not by their
timestamps. Before, sync built on the version with the newest creation time,
which comes from the writer's clock. After the clock stepped back (an NTP
correction, a NAS booting with a stale clock), the next sync built on the
parent instead. The dataset forked, a version number repeated, and every change
since the parent was uploaded again.

It matches by path, not by machine or dataset name, which has consequences:

- **Moving or remounting the source** (a new mount point, a renamed parent
  directory) means nothing matches, so the next sync uploads everything as a new
  dataset. Keep the absolute path stable in scheduled runs. A filesystem
  snapshot reached at a new path each time does the same, so mount or name it
  at a fixed one ([Backing up live data](/guides/backing-up-live-data)).
- **Spelling the path in other case** (`/Users/me/data` for `/Users/me/Data`)
  is another path, even on a volume that compares names without case, as
  macOS's default does, where the two are one directory. A macOS or Linux path
  is matched with its case, so the sync uploads every file again as a new
  dataset, and later syncs of that spelling continue the new one. Since v0.52.0
  ([#1973](https://github.com/scttfrdmn/cargoship/issues/1973)) that sync warns
  on stderr that the two are one directory, and names the spelling to give to
  continue the dataset; before, it said nothing. A
  [`ghostship`](/enterprise/ghost-ship) cycle gives the same warning in its
  heartbeat, from its manifest cache when it can't read its manifests. A
  link to the directory under another spelling isn't taken for such a
  volume, and gets no warning.
- **Two machines syncing the same path** (say `/data`) to one prefix build on each
  other's versions. The machine that wrote a version isn't compared, only the
  path. A version then holds both machines' files, and a file both machines have
  is uploaded again each time the two copies differ in size or modification time.
  With `--track-deletes`, each sync also records as deleted every file that only
  the other machine has, so the latest version holds one machine's files (a sync
  that would record more than `--max-delete-percent` of the previous version's
  files as deleted is refused). Give
  each machine its own prefix, or its own `--writer-id`, which puts its uploads
  under `writers/<id>/`. With a writer id, the prefix is a fleet base, so a prefix
  with a `writers` segment (`s3://BUCKET/a/writers`), or with a `.` or `..` segment
  (`s3://BUCKET/a/..`, which named the bucket root's `writers/<id>/`), is refused,
  exit 2, as [Ghost Ship](/enterprise/ghost-ship) refuses it
  ([#1611](https://github.com/scttfrdmn/cargoship/issues/1611)).
- **Two syncs of one source at the same time** both build on the same version, which
  forks the dataset. Each version restores, but neither has the other's changes.
  Both branches then number their versions the same way, so `--version N` can name
  two versions. Since v0.51.0, `restore`, `browse` and `dataset diff` take the one
  HEAD descends from; when neither is (HEAD's was pruned), they refuse and list
  both upload IDs. Name one by its upload (`s3://BUCKET/PREFIX/uploads/UPLOAD_ID`
  for `restore` and `browse`, the upload ID for `dataset diff --from/--to`).
  Before, the first one listed was used, with no warning. Since v0.57.0, HEAD
  descends from a version through a full version (`sync --force`) that records
  it replaced that version, too
  ([#3007](https://github.com/scttfrdmn/cargoship/issues/3007)).

If a matching manifest exists but can't be read, sync fails rather than starting
over; see [Forcing a full re-sync](#forcing-a-full-re-sync).

### A source that is a symbolic link

Since v0.48.0, a `SOURCE_DIR` that is a symbolic link to a directory is
followed, as `find -H` follows a command-line argument: sync backs up the
directory it points to. Only the source path itself is followed; links inside
the tree are still skipped and named on stderr. A link that doesn't resolve, or
points at a file, fails with exit `1` and names its target
("source path /data/latest is a symbolic link to /data/run-43, which is not a
directory"). Before v0.48.0 such a source failed with "nothing to upload" (from
v0.47.0) or reported no changes and stored nothing.

On Windows, a `SOURCE_DIR` that is a junction or a volume mount point
(`mklink /J`) is followed the same way since v0.53.0
([#2235](https://github.com/scttfrdmn/cargoship/issues/2235)). Before, sync
failed with "source path … is not a directory", and `upload` skipped the path
as a non-regular file and failed with "nothing to upload". An error about one says "is a junction, mount point or other reparse
point to" where a symbolic link's says "is a symbolic link to".

**A dataset belongs to the directory, not to the link.** The link is resolved
(every link in its path, with `filepath.EvalSymlinks`, and on Windows each
junction or mount point on it), and versions are matched
on the resolved directory. The manifest records that directory as `source_path`
and the link as `source_link` (see the
[manifest schema](/reference/format/manifest#manifest-top-level)). So:

```bash
ln -s run-42 /data/latest
cargoship sync /data/latest s3://my-bucket/runs   # backs up /data/run-42
ln -sfn run-43 /data/latest
cargoship sync /data/latest s3://my-bucket/runs   # backs up /data/run-43, as its own dataset
```

The second sync doesn't write run-43's files as a new version of run-42. It
warns on stderr, names both directories, and says which dataset it attached to:

```text
⚠️  /data/latest now points at /data/run-43, but the previous sync of it (upload 20261201-a3f9c2d1e8b74a05) followed it to /data/run-42. A dataset belongs to the directory, not to the link, so this sync starts a new dataset for /data/run-43 and uploads it in full; the dataset of /data/run-42 is left as it is
```

Pointing the link back at `run-42` continues run-42's dataset, with the same
kind of warning. A directory synced by its own path before v0.48.0 (whose
manifests have no `source_link`) is continued by a sync through a link to it,
as long as the link resolves to the same path the directory was synced as. A
path with a link in it resolves differently: on macOS `/tmp` is a link to
`/private/tmp`, so a link to `/tmp/run-42` resolves to `/private/tmp/run-42`,
which is not the `/tmp/run-42` an earlier sync recorded, and starts a new
dataset.

`upload` and `create upload` follow a symlinked source the same way. A
[`ghostship`](/enterprise/ghost-ship) watch path has rules of its own: see that
page.

### A chain of two source roots gets a full version

Before v0.52.0, `upload --incremental --prev-manifest` of a version uploaded
from another directory recorded a version of one root on a version of another
([#1713](https://github.com/scttfrdmn/cargoship/issues/1713)); since then it
needs `--allow-mixed-roots`. `restore` and a `prune` that compacts such a chain
refuse it without `--allow-mixed-roots`, and so they refuse any version built
on it.

Before v0.52.0 a sync of the newer root built its next version on that chain,
exited 0 and said nothing, and that version didn't restore either
([#1870](https://github.com/scttfrdmn/cargoship/issues/1870)). Now a sync with
changes uploads a full version of the dataset instead, which restores. It
warns on stderr, even under `--quiet`, naming each root and the versions that
record it, the files of its own root it leaves out, and apart from them the
files of the other root:

```text
⚠️  upload 20261207-…, the version this sync would build on, is of a version chain that records 2 source roots (/data/b in 20261207-…; /data/a in 20261207-…). A restore refuses that without --allow-mixed-roots, and so it would refuse a version built on it (#1713). This sync uploads every file again as a full version of the dataset instead of chaining to it. It leaves out none of the dataset's files under /data/b. It also leaves out the 2 files of the dataset outside /data/b, which uploads of another directory recorded: /data/a/x.txt, /data/a/y.txt. The deletion guard doesn't count them, since this sync's source doesn't hold them. They stay only in the versions before it, until those are pruned.
```

The sync decides this before it computes the delta, and diffs against the
files of its own root only, so `--track-deletes` doesn't record the other
root's files deleted. The full version stays in the dataset, numbered after
every version of it stored, and is checked as a `--force` one is (see
[An empty or shrinking source is refused](#an-empty-or-shrinking-source-is-refused)),
against the files of its own root: a scan of it never holds the other root's.
The warning prints once that check passes. A refused sync prints no warning,
and its refusal says why the version was a full one. The sync's delta against
the version it would build on is labelled `Delta against upload …`, apart
from the full version's.
A `sync --force` is checked the same way. A sync with no changes writes
nothing, and warns that the newest version restores only with
`--allow-mixed-roots`; the next sync with a change, or a `sync --force`,
uploads a full version that restores without it.
`--allow-empty-source --track-deletes` of an empty source is refused, because
a full version of no files records nothing, and so is `--force
--allow-empty-source` of one. Neither refusal advises the other. A full version keeps no copy of
the version it doesn't build on, so a file or directory of the root that is
now a symbolic link has no copies that stand: its files are among those the
warning says it leaves out. A `ghostship` cycle uploads the same full version,
and says so in its heartbeat.

### A dataset copied or moved to another prefix

A dataset copied or moved from `x` to `y`, its manifests with it, is a
dataset a sync to `y` builds on, as `upload --incremental` builds on a
version there. Each manifest still records the prefix it was written under,
and its direct files' keys name it (`x/uploads/<id>/files/…`); read from
`y`, they are read at the copy (`y/uploads/<id>/files/…`). Since v0.52.0 a
version written at `y` reads each of its parents' files as that parent read
on its own does. Before, restore and verify of such a version read the
files it didn't change under `y` with `x` kept, at
`y/x/uploads/<id>/files/…`, where nothing was written: they failed, and the
sync or upload that wrote it said nothing. A version written that way
records only its own files, so it restores now too. A chunked dataset's keys are relative to its
prefix, so a move to another prefix never affected it. An uploader before
v0.16.0 recorded each chunk's key with the bucket, though
(`a/y/uploads/<id>/…`, or a URL naming the bucket), and such a dataset
copied to another bucket was misread the same way: a version written on the
copy read its parents' chunks under `y` with the old bucket kept, at
`y/a/y/uploads/<id>/…`. Since v0.52.0 it reads them at the copy too
([#2151](https://github.com/scttfrdmn/cargoship/issues/2151)). A sync or an
incremental upload, resumed or not, also checks, before it writes the
version, that the version's readers read each of its parents' objects where
that parent does, and refuses otherwise, saying which. A `ghostship` cycle
doesn't run that check. A version it writes on such a dataset still reads
its parents' files at the copy, since restore and verify read every version
by its parents' own prefixes and buckets.

## How change detection works

A file is re-uploaded when either

- its **size** differs from the manifest, or
- its **modification time** differs from the manifest. A time that is the recorded
  one rounded down to a coarser filesystem's precision (NTFS's 100 ns, 1 µs,
  1 ms, exFAT's 10 ms, 1 s, or FAT's 2 s), or rounded up to FAT's 2 s, counts as
  the same, so a tree restored onto such a filesystem is not re-uploaded. exFAT,
  common on external drives, was added in v0.51.0; before, a tree restored onto it
  was uploaded again in full. 1 ms (a copy through Java's `File.setLastModified`,
  some FUSE mounts) and FAT rounded up, as Windows may round it, were added in
  v0.52.0 ([#1643](https://github.com/scttfrdmn/cargoship/issues/1643)). Only a
  time recorded finer than a second rounds up: on a whole-second filesystem (HFS+,
  ext4 with 128-byte inodes, sshfs) the next second is what a same-size rewrite
  reads, so it counts as changed. A whole odd second copied to FAT therefore reads
  as changed once.

This is quick because it never re-reads file contents. Paths are compared in slash
form on every OS. Before v0.44.0, a Windows sync saw every file below the top level
as new, re-uploaded it each run, and with `--track-deletes` also dropped it from
every other version.

```bash
cargoship sync ./my-data s3://my-bucket/backups/
```

::: warning Content is not hashed, so one case is not detected
An edit that preserves **both** size and modification time is **not** detected. That
happens in practice with files restored from backup with their mtime preserved, some
`rsync` modes, and in-place edits that happen to keep the same length.

There is no content-comparison mode today. `--checksum` was supposed to be it, but was
never implemented and **now fails with an error** rather than silently doing nothing
([#678](https://github.com/scttfrdmn/cargoship/issues/678)).

When you need certainty for a tree whose timestamps you do not trust, use `--force` to
re-upload everything and let the manifest chain record a fresh baseline.
:::

## Previewing a sync

Run with `--dry-run` to see exactly what would transfer without uploading
anything. This is the safe way to sanity-check a large sync before committing to
the bandwidth and cost:

```bash
cargoship sync ./my-data s3://my-bucket/backups/ --dry-run
```

```
🔄 CargoShip Sync: /home/me/my-data → s3://my-bucket/backups

✅ Found previous manifest: 20260721-a1b2c3d4e5f60718 (4 files, 37 B)

🔍 Scanning local filesystem...
✅ Scanned 5 files

📊 Computing delta...
✅ Delta: New: 1, Modified: 0, Deleted: 0, Same: 4

📦 Ready to sync 1 files (4 B)
   ├─ New: 1 files

🔍 Dry run - no files uploaded
```

## Excluding paths

Since v0.52.0, `--exclude PATTERN` keeps the paths a pattern matches out of the
scan and the upload, so an excluded file is never uploaded and never counts as
a change ([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). Repeat it for more patterns. The rules
are those of a `ghostship` watch path's
[`exclude_patterns`](/enterprise/ghost-ship#exclude-patterns). Each path relative to
`SOURCE_DIR` is matched with `filepath.Match` syntax (`*`, `?` and `[...]`, none of
which cross a `/`). A pattern matches a path when it matches:

1. the whole relative path; or
2. for a pattern with a `/` inside it, such as `build/cache`, that path or anything
   under it; or
3. otherwise, any single path segment, so `#recycle` excludes a directory of
   that name, and all under it, at any depth.

A trailing `/` is ignored: `scratch/` is the same as `scratch`, so it matches a
segment anywhere in the tree, not only `scratch` at the top. A pattern that isn't
valid is a usage error (exit `2`).

```bash
cargoship sync ./my-data s3://my-bucket/backups/ --exclude '#recycle' --exclude '*.tmp'
```

Pass the same patterns on every sync of a source. A sync without one of them
uploads the files it excluded as new. A sync that adds a pattern stops uploading
those files, and with `--track-deletes` records them deleted.

## Tracking deletions

By default, sync is additive: files removed locally stay in the archive so old
manifests remain fully restorable. Add `--track-deletes` to record local
deletions in the new manifest, keeping it a faithful mirror of the source tree:

```bash
cargoship sync ./my-data s3://my-bucket/backups/ --track-deletes
```

::: info Deletions are recorded, not purged
`--track-deletes` marks files as deleted in the *new* manifest so restores from
it won't include them. It does not delete chunk data from S3 — earlier versions
in the chain still reference those chunks. A run whose only change is deletions
still records a version, one that uploads nothing. Before v0.44.0 such a run
recorded nothing, so the latest version still restored the deleted files.
:::

A path that changes between a file and a directory is replaced, with or without
`--track-deletes` ([#2195](https://github.com/scttfrdmn/cargoship/issues/2195)).
A file at `d` where a directory was hides the files the dataset held under
`d/`. Files under `data/` where a file was hide the file `data`. When the newer
version was made, those entries weren't in the source. Before, a sync without
`--track-deletes`, which is also the `ghostship run` default, left the old
entries in the dataset beside the new ones. A restore of the latest version then
failed with `file exists` and brought the stale files back, while `verify
--deep` passed. A restore of the older version with `--version` restores it as
it was. `verify` now also fails a version that holds a file and other files
under it, as one a `dataset prune` compacted from such a chain may. Run `sync
--force` to upload the source as a full version.

On a source that ignores case, as macOS's APFS and NTFS do by default, the
directory `Dir/` that became the file `dir` is one path, and since v0.54.0 it is
replaced too ([#2297](https://github.com/scttfrdmn/cargoship/issues/2297)),
unless the version records that its source keeps case (below). Each
version records whether its source ignores case (`source_folds_case` in the
[manifest](/reference/format/manifest)). Before, the dataset kept `Dir/x.dat`
beside `dir`: a restore of the latest version refused with an output path
collision, `verify --deep` passed, and the next sync found no changes. On a
source that keeps case, as Linux's filesystems do, `Dir/x.dat` and `dir` are two
paths, and the dataset keeps both. Only the newer version's value decides, and
the whole path is compared, root included. So in a dataset of more than one
root (`--allow-mixed-roots`), a newer version uploaded from macOS at `/data`
that holds the file `/data/dir` hides `/Data/dir/x` of an older version uploaded
from Linux at `/Data`. The latest version omits that file without a word, and
`restore --version` of the older version still finds it
([#2796](https://github.com/scttfrdmn/cargoship/issues/2796)). Only ASCII letters are compared without case.
A name that differs only in the case of another letter, such as `Ä/` and `ä`, is
compared as recorded, so a restore to a destination that ignores case refuses
the pair as before, and names both.

A file renamed only in case, such as `a.txt` to `A.txt`, is one file on a
source that ignores case. Since v0.55.0, when the version that stores the new
name records that its source ignores case, the new name replaces the old one
in the dataset
([#2703](https://github.com/scttfrdmn/cargoship/issues/2703)), as for a
directory that became a file. Before, a sync without `--track-deletes` kept
both names, and a restore of the latest version to a destination that ignores
case refused unless given `--newest-name-wins`.

The newer version's record alone decides, whatever the older version
records. On a source that ignores case, the old and the new name are one
place. The scan records that the source keeps case when a directory it reads
holds two names equal but for case, so the version that stored `A.txt` saw no
`a.txt` beside it. A file deleted and then created again under another case
is one name too, the newer one. When the newer version records that its
source keeps case, or records nothing, as each version before v0.54.0 does,
the two names can be two files, and the dataset keeps both, as before. Here
too only ASCII letters are compared without case.

The new name replaces the old one only when that is provably a rename: the
versions before the newer one held one file at the place, and the newer one
records files there under one name only. Every entry counts, including one
recorded without stored data, such as a failed upload's. The newer version's
own deletions don't count, since a scan that ignores case may not see a
deleted name as gone. Anywhere else the dataset keeps both names, as before,
so no file is lost. For example, a version from a source that keeps case may
hold both `a.txt` and `A.txt`, in one version or across two, or a version from
another spelling of the root may hold the place too (`--allow-mixed-roots`).
The place is compared without case along its whole path, root included
([#2728](https://github.com/scttfrdmn/cargoship/pull/2728)). The two names are
compared as the newer version's source compares them: both under its root, as
it records the root, and differing only below it. So the root an older version
records doesn't matter, and a version that records no root replaces no name.
A UNC root (`//server/share`) counts as one. The old name is not replaced
when it was deleted before the rename. A rename ends the old name, as a
deletion does: an older entry of the name is the renamed file too, and a later
version that records a file under it again without stored data, such as a
failed upload, brings no older copy back. Its next sync uploads the file.

This applies to a dataset whose older versions were written before v0.54.0
too: when a v0.55.0 sync stores a file renamed only in case, the new name
replaces the old one, where v0.54.0 kept both. The old name's data stays in the
versions that hold it: `restore --version <N>` of such a version restores it
under the old name. A `dataset prune` that removes the versions holding the
old name doesn't count it as a dropped file when a kept version builds on the
version that holds it, through the newer version that renamed it, and still
holds the renamed file, changed or renamed again since or not. That kept
version holds the file under its new name. A kept
version that holds the new name without building on the pruned one holds another
file: one on another fork of the dataset, one kept beside the pruned versions,
a compaction that a later version builds on, or a full version. So the prune
names the old name as dropped, as it names any other file whose last copy it
removes.

A source can ignore case at its root and keep it in a directory below: a Samba
share of a Linux filesystem, a directory WSL made case sensitive, or a
case-sensitive volume mounted inside it. Such a directory can hold both `dir`
and `Dir/`. When the scan finds a directory that holds two names equal but for
case, the version records that its source keeps case, so the dataset keeps
both, and no file is hidden. The scan compares names as `verify` does, by
Unicode case and normalization, so the same goes for `straße` beside `strasse`
and for a name in NFD beside its NFC form, which NTFS keeps apart.

One such pair, in any directory, makes the whole version record that its source
keeps case, and so does each version after it while the pair stays. Those
versions compare every name with its case, as before v0.54.0: a directory
`Dir/` that becomes the file `dir` anywhere in the source isn't replaced, the
dataset keeps `Dir/x.dat` beside `dir`, and a restore to a destination that
ignores case refuses the pair and names both. Run `sync --force` to upload the
source as a full version, which holds only the files the source does.

The scan compares each name a directory holds with the names beside it,
including the name of an excluded directory and of one it can't read. It reads
no name inside such a directory, so a pair there isn't found. When `verify`
checks a dataset, it compares the names without case only when the latest
version records that its source ignores case and no version the dataset holds
files of records that its source keeps case. So when a later sync excludes a
directory in which an earlier version found a pair, the earlier version's files
are still compared exactly, and `verify` passes them. This is only how `verify`
compares the dataset's names: when a sync merges the versions, each newer
version's files still hide the older entries by how its own source compares
names.

A version written before v0.54.0 records nothing about its source, so it leaves
the comparison to the latest version. Such a release's sync of `Dir/` becoming
`dir` kept `Dir/x.dat` beside `dir`, and `verify` of the upgraded dataset fails
that pair and names `sync --force`, as a restore to a destination that ignores
case refuses it. The cost is one rarer false failure. A version written before
v0.54.0 can also hold such a pair legitimately, in a directory that keeps case.
If a later sync excludes that directory, `verify` fails the pair too. Run
`sync --force` to upload the source as a full version.

A `dataset prune` that compacts a version writes the dataset's merged view as
the new base. It keeps each entry recorded without stored data, as a version
written before v0.42.0 may record a failed upload's, that the rule for a file
renamed only in case still counts, so a later version reads the same over the
base as over the versions it replaces
([#2747](https://github.com/scttfrdmn/cargoship/issues/2747)). It keeps them
apart from its files (`unstored_files`), so `verify`, `restore` and every other
reader read the compacted dataset as they read the versions it replaces: none
of them lists such an entry. A `ghostship run` writer's manifest cache keeps
them the same way. When that view holds files of a
version that records that its source keeps case, the base records that too.
Later versions are then compared exactly while the dataset holds any of the
base's files, even after the pair is gone from the source, until `sync --force`
uploads a full version.

A file the previous version holds that is now a symbolic link or a special file
(a FIFO, a socket, a device) isn't recorded deleted. Sync stores regular files
only and never follows a link, so the new version records nothing at that path,
and the previous version's copy stands, as it does for an incremental upload
(see [Uploading](/guides/uploading#incremental-sync)). The same goes for the
files under a directory that is now a symbolic link, or on Windows a junction:
sync doesn't walk into it, and the previous version's copies of the files under
it stand. Sync names each such path once on stderr, with or without
`--track-deletes`:

```text
⚠️  "/data/project/b.txt" is now a symbolic link: not stored; the previous version's copy stands
⚠️  "/data/project/runs" is now a symbolic link: nothing under it is stored; the previous version's copies of the 412 files under it stand
```

A file the previous version records but never stored, as a failed run's
manifest could before v0.42.0
([#902](https://github.com/scttfrdmn/cargoship/issues/902)), has no copy that
stands, and the line says so instead. With nothing else changed, the run is "No
changes". A `ghostship run`
cycle puts the paths in its heartbeat warning, with the number of files under
a directory. To drop the files from the dataset, remove the link as well: with
`--track-deletes`, a path that holds nothing is recorded deleted. Before v0.52.0
([#1864](https://github.com/scttfrdmn/cargoship/issues/1864)), `--track-deletes`
recorded such a file deleted, and every file under such a directory, so the
latest version no longer restored them and a later `dataset prune` could delete
their data, while an additive sync kept them and said only `Skipping "…":
symbolic link (not followed)`.

Since v0.52.0 each version records whether its sync tracks deletes
([#1757](https://github.com/scttfrdmn/cargoship/issues/1757)), and `dataset
prune` names each file a pruned version holds that no kept version does, since
the prune removes it from the backup. A file is matched by the path a restore
writes it at, under its version's root, so a version that records the root
another way, as a `ghostship run` agent before v0.52.0 recorded a relative one,
holds the same files as one of the absolute path
([#1782](https://github.com/scttfrdmn/cargoship/issues/1782)). Without `--track-deletes` the dataset
promises to keep a deleted file, but a full version (`sync --force`, or one a
[ghostship cycle](/enterprise/ghost-ship#an-expired-cache-entry-is-re-validated)
uploads) leaves it out. So when every version a prune keeps records that its
sync doesn't track deletes, a prune that would drop a file no version recorded
deleted is refused, in a dry run too. Restore the files from an older version
first if they matter, keep more versions, or pass `--allow-dropping-files`. A
file a version recorded deleted, while the syncs still tracked deletes, isn't
one: the prune names it and goes ahead. A version written before v0.52.0
records nothing, so for it the prune only warns. Each copy of a file the prune
drops is judged along the versions that build on the one holding it, branch by
branch: where the dataset forks, as when two agents shared one writer id, a
delete one branch recorded says nothing of a copy the other still reads
([#1842](https://github.com/scttfrdmn/cargoship/issues/1842)). A full version
builds on nothing, so since v0.52.0 it records the version it continues when
that is known ([#1890](https://github.com/scttfrdmn/cargoship/issues/1890)):
the HEAD it replaced, when that is the dataset's only head, or, for a
ghostship cycle that builds on its manifest cache, the writer's own last
version. A delete recorded after it excuses only a copy on that line, so it
says nothing of another agent's fork. A full version that records none, as in
a forked dataset, continues nothing, and nor does a version whose parent was
deleted with `delete --allow-dependents`. A full version written before
v0.52.0 records none, and continues the versions below it only when they form
one line, with no fork. In each case a copy whose branch isn't known is taken
for unrecorded, and the prune is refused.

A path that changed between a file and a directory, as above, drops files
the same way: a kept version holds the file `d`, so the older
version's `d/x` is in no kept version, and a prune of that version removes its
last copy. Since v0.54.0 the refusal names that cause and the kept file in the
way, both by their paths under the source root, as `d/x (under d, a file in a
kept version)`, and names the full-version and fork causes only for the other
files ([#2299](https://github.com/scttfrdmn/cargoship/issues/2299)). Under a
chain of two source roots, a file of the older root isn't named so: the root
changed, which is one of the other causes.

`cargoship delete` of one version judges it the same way
([#1891](https://github.com/scttfrdmn/cargoship/issues/1891)): the version is
the one removed, and every other version of its dataset is kept. No version
builds on the one before a full version, so deleting it used to remove the
files the full version left out from the backup with no word, and exit `0`. Since
v0.52.0 the delete names each file only that version holds and no version
recorded deleted, in a dry run too, and when every other version records that
its sync doesn't track deletes, it is refused unless `--allow-dropping-files`.
When the version is the dataset's oldest, the refusal also names the `dataset
prune --keep-last` that removes it alone.

### An empty or shrinking source is refused

An unmounted share's mount point is an empty directory, and so is the directory
Docker creates when a bind mount's source is missing. To delta detection that
looks like every file deleted, and once `--track-deletes` records it, a later
`dataset prune` deletes the data. Since v0.51.0 sync checks the scan before it
records anything, `--dry-run` included, and exits `1` when:

- **The source holds no files.** A first sync of an empty directory fails
  ("holds no files, so there is nothing to back up"); it used to report
  everything up to date and store nothing. A later sync fails when the previous
  version holds files, with or without `--track-deletes`. Without it, the sync
  used to report no changes every run while backing up nothing. Pass
  `--allow-empty-source` when an empty directory is expected; the sync then
  records every file deleted (with `--track-deletes`) or reports no changes.
- **The version would record more than half of the previous version's files
  deleted** (`--max-delete-percent`, default `50`), as rsync's `--max-delete`
  refuses. A share with one of its sub-mounts missing, or a tree that is still
  being restored, loses many files at once. Half the files in one version is
  rare for a backup source, and rarely deliberate without the operator knowing.
  Pass `--max-delete-percent 100` to turn the cap off for a run whose deletions
  are real, or a lower value for a tighter one. The cap counts only recorded
  deletions, so for an incremental version it applies only with
  `--track-deletes`.
- **A full version would leave out more than half of the files**
  (since v0.52.0, [#1639](https://github.com/scttfrdmn/cargoship/issues/1639)).
  A `--force` sync, a sync of a [chain of two source roots](#a-chain-of-two-source-roots-gets-a-full-version),
  and a `ghostship` cycle whose expired manifest cache entry can't be
  re-validated or whose cached version was deleted, upload a full version that
  builds on no earlier one. It records only the files the scan
  finds, so the files it leaves out drop out of the dataset from it on, with or
  without `--track-deletes`, and a later prune deletes their data. Before
  v0.52.0 these full versions weren't checked, so a partly mounted source
  became the dataset's newest version.
  - `sync --force`, and a sync of a chain of two roots, count the files of the
    dataset they leave out, the dataset as of the version they replace, merged
    through that version's chain, under the source root it records: the files
    of another root, which a [chain of two roots](#a-chain-of-two-source-roots-gets-a-full-version)
    holds, aren't counted, and the sync names them on stderr. When the
    chain can't be resolved, as when a version of it was deleted with
    `--allow-dependents` (a plain sync then refuses and names `--force`), it
    counts against the versions of the dataset still stored, merged newest-wins
    back to the newest full one, and says so on stderr. When even the dataset
    can't be told, as for a chain of manifests from before dataset versioning
    with a link missing, it refuses unless `--max-delete-percent 100`. Besides a
    missing mount, files are left out by a rename that changes only case, new
    excludes, files deleted by syncs without `--track-deletes` (the dataset still
    holds them), and a chain whose versions were synced from different source
    roots ([#1713](https://github.com/scttfrdmn/cargoship/issues/1713)). The
    refusal names these.
  - A `ghostship` writer counts against how many files its own cycles found,
    which it records in its state volume, not against the dataset: a writer
    that doesn't track deletes, the default, keeps every path it ever saw in its
    dataset, so a drop folder would be refused at every expiry. The count is
    anchored at the writer's last full version, or the most a cycle found
    since, less the deletions versions recorded since. A drop counts from that
    anchor, not from the cycle before, so a share that's half mounted, or loses
    its files in small steps, can't lower it. Each cycle of a writer that diffs
    against its manifest cache more than the cap below it warns in the
    heartbeat. An empty scan
    that `allow_empty_source` lets go ahead never moves it. See
    [A full version is checked against the writer's last count](/enterprise/ghost-ship#a-full-version-is-checked-against-the-writer-s-last-count)
    for the record and how to reset it. The count doesn't depend on the cache
    entry, so it also covers the full version after a cache format change, whose
    older entry names only the dataset and not its files. With a record that
    can't be read, the full version is checked against the dataset instead,
    as `sync --force` checks one, and a refusal names the record to delete
    ([#1923](https://github.com/scttfrdmn/cargoship/issues/1923)). So is one
    with no count ever recorded, as on the first cycle of any kind after an
    upgrade from a release before v0.52.0, and its refusal says to raise the
    cap for one cycle, since there is no record to delete. Until a count is
    recorded, a cycle whose scan the dataset would refuse as a full version,
    such as a partly mounted source's with no changes, records none, and its
    heartbeat warns. Only a record you deleted leaves the full version checked
    for an empty source alone
    ([No count recorded](/enterprise/ghost-ship#no-count-recorded)).

```text
Error: refusing to record 3 of the 4 files in the previous version of /mnt/share deleted (75%, over the 50% cap). A source that is partly missing, such as a share with a sub-mount gone, looks like a mass deletion, and a later dataset prune turns recorded deletions into deleted data. Check the source; if the deletions are real, raise the cap with --max-delete-percent (100 turns it off)
```

```text
Error: refusing to upload a full version of /mnt/share without 3 of the 4 files of the version it replaces (upload 20261206-…; 75%, over the 50% cap). A full version builds on no earlier version, so the files it leaves out drop out of the dataset from it on, with or without delete tracking, and a later dataset prune deletes their data. A source that is partly missing, such as a share with a sub-mount gone, looks like this. So do a file renamed only in case, new excludes, files deleted by a sync without --track-deletes (the dataset still holds them), and a chain whose versions were synced from different source roots (#1713). Check the source; if those files are really gone, raise the cap with --max-delete-percent (100 turns it off)
```

A [`ghostship`](/enterprise/ghost-ship#watch-paths-reference) cycle makes the same
checks. Its opt-ins are the watch path's `allow_empty_source: true` and
`max_delete_percent` keys, or for a single-source `ghostship run SOURCE_DIR S3_URL`
the `--allow-empty-source` and `--max-delete-percent` flags. A refused cycle fails
every interval until the source is back.

::: warning Reclaim storage with `dataset prune`, not age-based expiration
To free space, use reference-aware garbage collection:

```bash
cargoship dataset prune s3://my-bucket/backups/ --dataset-id <id> --keep-last 5
```

`dataset prune` deletes only objects that no retained version still references
(see [dataset versioning](/guides/inspecting#datasets-and-versions)).

It doesn't yet handle two kinds of dataset, and refuses them rather than risk
them:

- **Mixed chains.** A full version decides between [direct upload](/intro/how-it-works#small-uploads-direct-mode)
  and chunks from the size of the whole source tree, and since v0.52.0 packs
  into chunks when `--shard-count`, `--shard-strategy` or a
  `--compression-level` other than `0` is set. Since v0.52.0 an incremental
  (`sync`, `ghostship run` or `upload --incremental`) keeps its dataset's
  mode, so a dataset's mode changes only at a full version, but for two
  exceptions that pack an incremental of a direct dataset into chunks: a file
  over 5 GiB, which no single object holds, and `--encrypt-manifest`, which
  direct mode can't use. The sync that packs a direct dataset's incremental
  into chunks for `--encrypt-manifest` warns, on stderr even under `--quiet`,
  that the dataset mixes the two from that version, and that `dataset prune`
  refuses it from then on ([#1854](https://github.com/scttfrdmn/cargoship/issues/1854)).
  Before, each sync decided afresh, so a dataset that
  started small (direct versions) and later grew past the thresholds (chunked
  versions), or the reverse, mixed the two. `prune` compacts the oldest
  version it keeps with the versions it builds on, back to its full version,
  and refuses when those mix the two. Since v0.52.0 that chain is all it checks
  ([#1817](https://github.com/scttfrdmn/cargoship/issues/1817)): a kept range
  that starts at a full version compacts nothing, so `prune` deletes the older
  versions whatever their mode. The refusal names the `--keep-last` that keeps
  the chain's full version, and the largest smaller one, each only when it
  prunes anything and compacts no chain that mixes: keeping one branch's full
  version can still compact another branch's mixed chain
  ([#1831](https://github.com/scttfrdmn/cargoship/issues/1831)). Before, it
  refused a dataset that had ever mixed, for good. The data stays fully restorable. A version that only records
  deletions stores neither, so it doesn't make a chain mixed. Before v0.51.0 it
  counted as direct, and `prune` refused every chunked dataset that had one.
- **Encrypted manifests** (`--encrypt-manifest`).

**Do not** apply an age-based S3
lifecycle *expiration* rule to an active dataset's `uploads/` prefix: because an
incremental version reuses unchanged objects from older versions, expiring
objects by age can make a currently-retained version unrestorable. S3 lifecycle
is still appropriate for *storage-class transitions* (e.g. Standard → Glacier) of
still-live data — just not for deletion.
:::

## Forcing a full re-sync

If a manifest is missing or you want a clean baseline, `--force` ignores the
previous manifest and uploads everything, just like a first run:

```bash
cargoship sync ./my-data s3://my-bucket/backups/ --force
```

The full version reuses nothing stored before, but it stays in the source's
dataset. It is numbered after the dataset's highest version, and it has no
previous version of its own. Since v0.52.0 it records the version it replaced
as HEAD when that is the dataset's only head (`replaces_manifest_id`,
[#1890](https://github.com/scttfrdmn/cargoship/issues/1890)), so `dataset
prune` knows which line of the dataset it continues. In a forked dataset, as
when two agents shared one writer id, HEAD may be the other agent's version,
so the full version records none and continues no line: a delete recorded
after it excuses no copy in the versions before it (see
[Tracking deletions](#tracking-deletions)). `restore --dataset-id` reaches it as HEAD, the
next sync builds on it, and the earlier versions are kept until you
[prune](#tracking-deletions) them (`--keep-last 1` keeps only the full
version). Before v0.51.0, `--force`
started a new dataset, so the source's history was split between two dataset
IDs and `restore --dataset-id` with the old one returned the data from before
the forced sync. If the earlier versions can't be read, a forced sync still
uploads everything, as a new dataset, and says so on stderr.

A [`ghostship`](/enterprise/ghost-ship) writer whose local manifest cache
entry was written by an earlier CargoShip in an older cache format uploads a
full version the same way, and since v0.51.0 that version also stays in the
dataset. So does one whose entry expired (it is trusted for 30 days) when the
entry can't be re-validated. Since v0.52.0 the cycle lists what an expired
entry names, and refreshes it when all of it, and the chain a restore of it
reads, is still stored
([#1757](https://github.com/scttfrdmn/cargoship/issues/1757),
[An expired cache entry is re-validated](/enterprise/ghost-ship#an-expired-cache-entry-is-re-validated)).
The full version's heartbeat warning names each file it leaves out.

A `--force` sync of an empty source with `--allow-empty-source` is refused
when the dataset holds files (since v0.52.0,
[#1642](https://github.com/scttfrdmn/cargoship/issues/1642)): a full version
of no files records nothing, so the dataset kept every file while the sync
said it was unchanged. To record the files deleted, sync without `--force`,
with `--allow-empty-source --track-deletes`. So is a sync of an empty source
whose dataset's chain has chunks at the `//` keys cargoship wrote before
v0.44.0, which gets a full version too, and can't record the deletes.

Such a writer can't read S3, so its cache entry is its only record of the
dataset. If a newer CargoShip wrote that entry, so that it has a newer schema
or needs a manifest format feature this version doesn't know (after a
downgrade, say), the sync fails and names the feature or schema. Run the
CargoShip that wrote the entry. A `sync --force`, which the error named before
v0.52.0, leaves the writer's cycles on the entry, refused again
([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)), so remove the entry with the `docker compose exec ghostship rm …` command the error names to start a new dataset
on purpose. Before v0.51.0 the sync uploaded a full version as a new dataset
beside the existing one. A corrupt entry, or an expired one that can't be
re-validated, still costs one full upload. So does an entry whose view state,
what the cache keeps of the merged view that its manifest's JSON doesn't, was
saved by another version of CargoShip, an earlier one or a later one. That
full upload continues the dataset the entry names. The state is the cache's
own, not a manifest format, so a later version's state doesn't fail the sync
([#2848](https://github.com/scttfrdmn/cargoship/issues/2848)).

::: warning An unreadable previous manifest fails the sync
Only a prefix that holds no manifest for the source is a first sync. If a
previous manifest exists but can't be read (access denied, a KMS denial,
throttling, an archived or corrupt manifest, or a version chain with a missing
ancestor), `sync` exits non-zero and uploads nothing. It no longer re-uploads
everything as a new chain. Fix the cause, or pass `--force` to upload a new full
version on purpose.
:::

## Sharding, compression & storage class

Sync takes a subset of `upload`'s tuning flags:

```bash
cargoship sync ./my-data s3://my-bucket/backups/ \
  --shard-count 16 --shard-strategy size \
  --compression-level 9 \
  --storage-class GLACIER_IR
```

- `--shard-count` — number of parallel shards, 1–100 (default 10). Unlike
  `upload`, `sync` does not auto-select the count.
- `--shard-strategy` — `round-robin` (default), `hash`, `size`, `type`,
  `directory`. See [Sharding](/guides/features/sharding).
- `--compression-level` — Zstandard 1–22. Passing it **overrides** content-aware
  per-chunk selection and pins every chunk to that level; omit it (or pass `0`,
  the default) to keep automatic selection. See [Compression](/guides/features/compression).
- `--storage-class` — `STANDARD` (default), `GLACIER_IR`, `DEEP_ARCHIVE`, etc.
  See [Lifecycle & storage classes](/guides/cost/lifecycle).
- `--tag-chunks` — tag data objects so [lifecycle templates](/guides/cost/lifecycle)
  can tier them (needs `s3:PutObjectTagging`).
- `--no-file-checksums` — skip the per-file SHA-256 and MD5. Faster, but
  `verify --deep` can't confirm each file of that version, and `restore --hash`
  and the DVC commands can't use it. Chunk checksums are still recorded. See
  [Integrity checksums](/guides/uploading#integrity-checksums).
- `--json` — print one JSON result object on stdout when the run ends; see
  [JSON output](#json-output).
- `-q`/`--quiet` — minimal output for cron and scripts.
- `-r`/`--region` — AWS region (default: `AWS_REGION` or the profile, else the
  config file's `aws.region`, else the bucket's region).

`sync` has no `--auto-tier`, `--enable-dedup`, `--tag`, `--resume`, `--git-metadata`
or DVC flags, and doesn't auto-select the shard count.

## Budgets

`--project ID` counts the sync against that project's [budget](/guides/cost/budgets).
The size checked is the new and changed files, and a run that would exceed a limit is
refused before anything is uploaded. The global ceiling (`budget set --global`)
applies with or without `--project`. `--ignore-budget` skips the check.
The sync's resume state records `--project`, so a `cargoship resume` of an
interrupted sync is checked against, and recorded under, the same project.
Before v0.52.0 it was checked against the global ceiling alone, and recorded
under no project
([#1897](https://github.com/scttfrdmn/cargoship/issues/1897)).

## When a file changes during the sync

Since v0.53.0 ([#1766](https://github.com/scttfrdmn/cargoship/issues/1766)) a
file that is deleted after the sync found it, that another file is renamed
over, or that changes during each of its reads or uploads doesn't fail the
sync. The sync records its version without the file, names it on stderr and
in `--json`'s `skipped_files`, and exits 1. The version doesn't record the file
deleted, so the version before it still restores its copy, and the next sync
stores the file as it is then. A [`ghostship`](/enterprise/ghost-ship#monitoring)
cycle shows it as a heartbeat warning, with its source healthy. A sync that
leaves out more than `--max-delete-percent` (50% by default) of the source's
files writes no version, as a source unmounted during the sync looks like
that. See
[What is and isn't backed up](/intro/data-safety#files-that-change-during-the-upload).
Before v0.53.0 such a sync failed.

## When a sync fails

A sync that fails exits non-zero and writes no new version: the latest version is
still the last good one. There is nothing to resume. Run `sync` again and it
compares against the last good version, so it uploads whatever is still missing.
Since v0.51.0 a failed sync also deletes the objects it stored, as a failed
`upload` does. Before then they stayed under `uploads/<id>/`, billed, with no
manifest to find them by. A sync that was interrupted or crashed can't clean up
after itself, and a [`ghostship`](/enterprise/ghost-ship) writer's role can't
delete, so their objects stay. `cargoship delete` removes them by the upload's
URL (see
[Deleting an interrupted upload](/guides/resuming#deleting-an-interrupted-upload)).

Since v0.54.0, Ctrl-C or `SIGTERM` (a cron timeout, a systemd stop, a
shutdown) stops a sync as it stops an upload
([#2314](https://github.com/scttfrdmn/cargoship/issues/2314)): it keeps what
it stored, saves its partial manifest and its local resume state, aborts its
open multipart uploads, and exits `130` or `143` naming
`cargoship resume <upload-id>`, with the `--trust-manifest-key` and
`--trust-plaintext-manifest` the sync was run with when it builds on a version
([#2620](https://github.com/scttfrdmn/cargoship/issues/2620)). A signal before its first write stores and
saves nothing, and says to run the sync again. Before, the signal killed it: nothing was
saved, a chunk's open multipart upload kept billing its parts, and the resume
uploaded everything again. A sync now saves its partial manifest beside its
chunks while it runs, as an upload does, and deletes it once the version is
recorded, which needs `s3:DeleteObject`, as a failed sync's cleanup does. A
sync with `--writer-id` saves none, since a fleet writer's role can't delete
it, so the resume of one uploads its changes again.

A signal once the sync started, but before it stored anything in S3, leaves only
its local resume state, and the error says so: `cargoship resume <upload-id>`,
with the sync's trust flags, starts the upload over, as running the sync again does, and
`cargoship resume clean <upload-id>` removes the state. Before v0.55.0 it said
the sync kept what it stored and its partial manifest, which `cargoship delete`
removes, though S3 held nothing of it
([#2627](https://github.com/scttfrdmn/cargoship/issues/2627)).

An interrupted sync can also be resumed, with `cargoship resume <upload-id>`
([Resuming](/guides/resuming)). The resume judges the version the sync builds
on again, and its local state records no trust, so a sync that needed
`--trust-manifest-key OLD_KEY_ARN` (after a change of KMS key) or
`--trust-plaintext-manifest` needs it on the resume too:
`cargoship resume <upload-id> --trust-manifest-key OLD_KEY_ARN`. Since v0.55.0
`cargoship resume` takes both flags, and the sync's interruption message names
them ([#2620](https://github.com/scttfrdmn/cargoship/issues/2620)). Before, it
took neither, so such a sync couldn't be resumed: run it again instead, which
uploads its changes as a new upload. A file it stored that is deleted from the
source before the resume is left out of the version. With `--track-deletes`
the version records the file deleted, as a sync would, so the dataset no
longer has it. Without, the previous version's copy stands, as it does for any
file a sync without `--track-deletes` finds deleted. Before v0.52.0 the version
listed the deleted file, so the dataset restored the copy the interrupted run
stored ([#1959](https://github.com/scttfrdmn/cargoship/issues/1959)). The
resume compares the source with the previous version again when it starts, so
a file changed, added or renamed since the interruption is stored too, and,
with `--track-deletes`, one deleted since is recorded deleted. A source that
holds none of the files the interrupted sync stored is refused: see
[Resuming](/guides/resuming).

A sync whose manifest write fails reads the manifest back before it deletes
anything, since S3 may have stored it and only the responses were lost
([#1622](https://github.com/scttfrdmn/cargoship/issues/1622)). If the manifest
stored is this sync's, the version is recorded and the sync succeeds. If it
can't be read back either, the sync deletes nothing and fails with "may or may
not be stored"; run `sync` again (see
[Recovery](/reference/recovery#may-or-may-not-be-stored-the-final-manifest-s-write-failed)).
Since v0.58.0 so does a sync that finds nothing at the key after S3 got an
attempt of the write it didn't refuse, one whose answer was lost or was a
`5xx`, `412` or `409`: S3 can still store that attempt, and the error says the
manifest "may yet appear"
([#3136](https://github.com/scttfrdmn/cargoship/issues/3136)).
Before, such a sync deleted what it stored, and a write S3 stored later
published a version that named deleted objects.
In v0.51.0 and v0.51.1 such a sync deleted the changed files' objects, which the
stored version names, and the next sync found that version and uploaded nothing.
`cargoship verify --deep` on a version reports any object it names that is gone.

Since v0.51.0 a sync also fails when the version it builds on changes while it
runs, as a `cargoship delete` of that version or a `dataset prune` that compacts
it does. Nothing reserves that version, and before v0.51.0 the sync then recorded
a version chained to a manifest that was gone, which didn't restore. Sync lists
the previous version's objects when it reads it, and again just before it writes
its own manifest. If one of them is gone or was rewritten, the sync records
nothing, deletes the objects it stored, and fails, naming that version. Since
v0.52.0, if that delete fails, the budget counts the objects it leaves, which
no manifest names, so the record errs high, not low, and the failure gives their
count and bytes; before, nothing counted them
([#2039](https://github.com/scttfrdmn/cargoship/issues/2039)). The count and
bytes appear only when the objects were recorded: with `--project` or an
existing budget store, once the sync lists them again. If that listing or the
record fails, the failure says the budget doesn't count them. A `cargoship
resume` of the sync whose version is refused while it runs does the same, as
does an `upload --incremental`. A
[`ghostship`](/enterprise/ghost-ship#lifecycle-hygiene-the-agent-never-cleans-up)
cycle deletes nothing, since the writer's role can't: it names what it stored,
and the budget counts it. So does a `cargoship resume` of a cycle. Since
v0.52.0 a manifest of that version stored since at a key a read tries first
counts as a rewrite too, as one at the current location beside the legacy one
read, or under an encrypted name beside the plaintext one read: readers now
resolve the version by it
([#1967](https://github.com/scttfrdmn/cargoship/issues/1967)). Since v0.52.0
so does a rewrite of its manifest between the sync's read of it and the first
listing, which came after the read: that listing holds the ETag of the
manifest object the sync read, not the one it lists. A read that S3, or an
endpoint in front of it, answers without an ETag leaves such a rewrite unseen,
so it is refused before anything is stored
([#1978](https://github.com/scttfrdmn/cargoship/issues/1978)). A store whose
listings give no ETags, as some S3-compatible stores' don't while their reads
do, costs two HEADs of that manifest per sync, which give the ETag to compare:
one after the first listing, and one at the write, since the listing there
can't show a rewrite of the manifest since the read either, as a `dataset
prune` compaction makes in place
([#2026](https://github.com/scttfrdmn/cargoship/issues/2026)). Before, the
check at the write on such a store didn't see that rewrite. A store that gives
no ETag to a HEAD either is refused as one that reports no ETags, since a
rewrite can't be told there. An `upload --incremental` on such a store makes
the same two HEADs: one after its read of the manifest, since its first
listing comes before that read, and one at the write. Before it stores
anything, it refuses a read of the manifest that gives no ETag, and a HEAD
that gives none. So does a resume of one that lists the version afresh,
because the upload saved no snapshot of it. A resume that compares the
version with the snapshot its upload saved HEADs the manifest again, against
the ETag the snapshot holds, so it sees a rewrite of the manifest since the
upload started. Where the role may not read the manifest, it compares the
manifest's size and the time the listing gives as its last modified, so it
sees one of the same size written over it too, or an older one made current
again in a versioned bucket. Only on a store whose listings
give no times either does it warn that such a manifest can't be told from it
([#2081](https://github.com/scttfrdmn/cargoship/issues/2081)).
An `upload --incremental` whose role may not read the manifest checks the
version's data objects against the `--prev-manifest` file instead, and on such
a store it now holds the manifest the same way: by the ETag a HEAD gives, or,
where the role may not HEAD it either, by its size and the time the listing
gives as its last modified, which the check at the write compares. A HEAD
that shows the manifest rewritten since the upload listed it refuses the
upload before it stores anything. Before, nothing of the manifest was held,
and one written over it while the upload ran wasn't seen
([#2111](https://github.com/scttfrdmn/cargoship/issues/2111)). Where the
listing gives no time, the check at the write of an upload, a resume or a
`ghostship` cycle warns that a manifest of the size the version's had,
written over it, can't be told from it, as a resume warns; a cycle's
heartbeat carries the warning. A store that stops listing ETags after the
version was listed, as when a proxy that drops them is put in front of S3,
isn't taken for a rewrite of every object: the check HEADs the manifest and
compares its ETag with the one listed then, and refuses a HEAD that gives
none as a store that reports no ETags now. Before, the version was refused as
one a `dataset prune` compacted, though nothing was rewritten.
The next run builds on the dataset as it is then. A [`ghostship`](/enterprise/ghost-ship)
writer that diffs against its local manifest cache can't read its manifests, but
since v0.51.0 it lists the version it builds on the same way, and uploads a full
version in the same dataset when that version was deleted. Since v0.52.0 it also
does so when a version whose files the dataset still reads was deleted under it,
as `cargoship delete --allow-dependents` deletes one
([#1643](https://github.com/scttfrdmn/cargoship/issues/1643)). Each cycle it
lists which uploads under its prefix still hold objects. That takes two requests,
one for `uploads/` and one for the `//uploads/` a sync before v0.44.0 used, plus one
more for each further 1000 uploads. If S3 denies that listing, the cycle builds
on the version as before and its heartbeat warns that a deleted version under it
isn't seen. The listing shows a version with nothing left under its
`uploads/<id>/`, not one that lost some of its objects: the writer sees that when
its cache entry expires and
[is checked against what is stored](/enterprise/ghost-ship#an-expired-cache-entry-is-re-validated),
and, for a version a balance rewrote, through the record described below.

The same listing covers a version the dataset's chain runs through but reads no
file from, such as one whose files a later version all replaced
([#2012](https://github.com/scttfrdmn/cargoship/issues/2012)). A restore still
reads that version's manifest, so deleting it with `delete --allow-dependents`
breaks the dataset. Before v0.52.0, the writer went on reporting no changes and
chaining new versions to it, and none of them restored. The cache entry records
the chain, so the cycle now uploads a full version in the same dataset when a
version of the chain has nothing left under its `uploads/<id>/`.

A cache entry written before v0.52.0 records no chain, and a version built on it
records none either. On the first cycle that finds such an entry, a writer that
can read its manifests reads the chain once, as a restore reads it, following
each version's manifest back to the full version or to one a prune compacted.
It records the chain in the entry, along with what it listed of each version's
manifest (two requests a version, once). A version whose manifest it doesn't
find makes the cycle upload a full version, as above. A writer that can't read
its manifests, such as one with the write-only role or one that can't decrypt
encrypted manifests, can't find the chain. Each of its cycles builds on the
entry as before, and its heartbeat carries a
[note](/enterprise/ghost-ship#monitoring), not a warning, that a deleted version
the chain runs through isn't seen. Every write-only writer has one after the
upgrade, and a note doesn't make the writer unhealthy or `fleet monitor` alert.
The note gives the date the entry expires. The entry's expiry gives such a
writer a full version in the same dataset, which records a chain, since an entry
with no chain can't be
[re-validated](/enterprise/ghost-ship#an-expired-cache-entry-is-re-validated)
from a listing. Until then, a `cargoship delete --allow-dependents` of a version
the chain runs through but the dataset reads no file from isn't seen, and the
versions built after it don't restore. That delete says so. Nothing needs doing
unless such a version is deleted before the entry expires. If one is, remove the
entry with the `docker compose exec ghostship rm …` command the note names. The
next cycle uploads every file as a full version of a new dataset, with the watch
path's excludes and encryption. A `cargoship sync --force` uploads a full
version, but this writer's cycles don't build on it: they stay on its cache
entry. The writer asks S3 for the chain once
for each version it caches: the entry records the refusal, so the cycles after
don't ask again.

A `dataset prune` also removes such versions, along with the manifests of the
versions before the one it compacts. That isn't a delete: the compacted version
builds on nothing. The writer tells the two apart by the backup the prune keeps
beside the manifest it rewrites, as it does when it re-validates an expired
entry. When the compacted version is one a `cargoship balance --execute`
rewrote, and this writer recorded the rewrite, the backup is the balance's
manifest. The writer matches it against its record of that manifest, so it
sees the compaction there too
([#2051](https://github.com/scttfrdmn/cargoship/issues/2051)). When a version
of the chain is gone, the cycle lists what each newer version holds directly,
two requests each, from the gone version up to the first newer one that still
has a manifest. A cycle whose chain is whole makes no extra requests. Once a
cycle finds the compaction, it records the chain as the prune left it, with the
compaction's manifest as it listed it, so the cycles after it list nothing of
the versions the prune removed. Each of them checks that the compacted version
still holds that manifest
([#2078](https://github.com/scttfrdmn/cargoship/issues/2078)). When the
compacted version is the one the cycle builds on, the listing of it every cycle
makes shows that. For a version below it, that's one more request a cycle: a
listing of the `uploads/<id>/` its manifest is under. A version the writer
recorded as rewritten by a `cargoship balance --execute`, which the dataset
still reads files from, is listed every cycle anyway, and that listing is used,
so it costs nothing more. A later prune that compacts a newer version removes
the compacted one's manifest, keeping its backup. With no manifest of the
version left, the check leaves it to the checks the cycle already makes of the
versions the dataset reads and the chain runs through, and the dataset restores
from the newer compaction. The entry still expires
when it would have: the record doesn't count as a re-validation. A version gone with no
compaction the listing shows gets a full version, and the heartbeat says that
no compaction this writer can tell from a listing explains it. A
`delete --allow-dependents` leaves that listing, but so does a `dataset prune`
after a `cargoship balance --execute` the writer didn't record, after which the
dataset may still restore. The full version is the safe choice in both cases.

A copy of the backup stored over the compaction, with the backup kept, isn't
taken for the compaction, even when S3 gives the copy a new ETag, as under
SSE-KMS or for a multipart write
([#2057](https://github.com/scttfrdmn/cargoship/issues/2057)). Storing the
backup again, as prune's error says to when a version was rewritten meanwhile,
leaves that. So does prune's own undo of a compaction when a version it merges
was rewritten meanwhile: the undo stores the backup's bytes, not the manifest
re-encoded, which can be another size, as for a manifest a later release stored
([#2062](https://github.com/scttfrdmn/cargoship/issues/2062)). So it does for a
dataset copied or replicated from another bucket, whose manifests and backups
record that bucket: the undo stores the backup's bytes in the bucket prune runs
against ([#2090](https://github.com/scttfrdmn/cargoship/issues/2090)). The copy builds
on the versions the prune removed, so once one of them is gone the cycle gets
this warning and a full version. Once the chain is
recorded as the prune left it, a copy stored over the compaction, any other
manifest written over it, or one stored beside it where a restore reads it
first, as at an encrypted name, gets a full version on the next cycle, and the
heartbeat says the version no longer holds the manifest this writer recorded of
the compaction ([#2078](https://github.com/scttfrdmn/cargoship/issues/2078)).
Before, the cycles built on a dataset that didn't restore, with no warning. The
next expiry refreshed the entry when the copy was of the manifest the writer
had stored, so it never healed.

A manifest of another size stored over a compaction this writer hasn't recorded
yet, not a copy of the backup, still passes for the compaction: a listing can't
tell the two apart. Once a cycle has recorded the compaction, the manifest there
is held to that record.

On a store whose listings give no ETags, the writer records the ETag a HEAD
gives of the compaction, where its role may HEAD its manifests, when a cycle
records the chain and when an expired cache entry is refreshed. A HEAD that
shows the manifest rewritten since the cycle listed it, by its size or the time
it was last modified, fails the cycle, as for the version the cycle builds on,
and the next cycle judges the dataset as it is then. When the
compacted version is the one the cycle builds on, each cycle compares it with
the HEAD of that version's manifest the cycle already makes. For a version
below it, a cycle compares the manifest's size, and the next expiry compares a
HEAD. Where the role may not HEAD them, a manifest of the compaction's size
written over it isn't seen, and the first expiry after the chain is recorded
uploads a full version, whose heartbeat says the store's listing gives no ETag
of the manifest.

If S3 denies the listing of a version's `uploads/<id>/` that this check needs,
the cycle builds on the version as before, and its heartbeat warns that a
delete of a version the chain runs through isn't seen. A deleted version the
dataset reads files from, found by the first listing, still gets a full
version. A version deleted while a cycle runs, after the cycle checked the
chain and before it writes its manifest, isn't seen by that cycle. That applies
to a version the chain runs through or the dataset reads files from, other than
the one the cycle builds on, which it lists again just before that write. The
version that cycle writes doesn't restore. The next cycle finds the version
gone and uploads a full version, so the newest version restores again.

A `cargoship balance --execute` can leave a version with nothing under its
`uploads/<id>/` too ([#1861](https://github.com/scttfrdmn/cargoship/issues/1861)).
Once a `dataset prune` has removed a version's manifest, keeping the chunks the
versions it kept still read, a balance of one of those by a release from v0.31.0
to v0.54.x could move every one of them into chunks under its own root, and the
dataset still restores. Since v0.55.0 a balance moves only its version's own
files ([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)), but an older release's balance may still run, and may
have run already. So the writer takes
an empty root for a balance since the entry, not for a delete, only when all of these
hold ([#1976](https://github.com/scttfrdmn/cargoship/pull/1976)):

- A cycle recorded the version as one a prune left: objects under its roots, and
  no final manifest ([#1984](https://github.com/scttfrdmn/cargoship/issues/1984),
  below).
- A root of the dataset holds a balance chunk that the cache entry doesn't name.
  That is a root the dataset reads files from, or one of the versions the entry's
  chain records, as a compacted version whose own files the dataset no longer reads
  can hold what a balance of it moved.
- S3 lists that chunk as stored at or after the time it lists the entry's version's
  manifest at.
- S3 lists the chunk's version's manifest as written at the chunk's time or after.
  A balance writes its manifest after its chunks, so a chunk that an interrupted
  balance left, or that one still running stored, has no manifest after it.
- When the version's roots hold the `.pre-compact.bak` a prune keeps of a manifest
  it compacts, S3 lists the chunk in a later second than the newest such backup in
  the version's roots. A compaction writes the version's manifest too, after any
  chunk stored before it. It stores the backup before that write, and once it has
  checked the compaction, it records that on the backup, which S3 then lists as
  written after the compaction. A prune that finds a backup beside a version
  doesn't compact the version. So a chunk an interrupted balance left before a
  compaction isn't taken for a balance's, and neither is one in the backup's
  second: a balance in the same second as a prune's check costs a full version.
- A root of the dataset holds such a backup: a final manifest's name with
  `.pre-compact.bak` after it, directly under the version's `uploads/<id>/` or
  under its `PREFIX//uploads/<id>/`, where a release before v0.44.0 stored the
  manifest, not a file of a direct upload under its `files/`. Only a delete or a
  prune removes a version's manifest, so without one, no prune removed it, and the
  empty root is a delete's.

The cycle then builds on the dataset as before. Its heartbeat names the version and
the chunk it took for the proof, and says what to run if the version was deleted,
until a cycle with a change records that judgment in the entry, so the version
isn't judged again once that balance is older than the entry. Recording the time
costs one more listing request in each cycle that writes a version on another. The
judgment costs one listing of each root of the dataset, in a cycle that finds a
version gone.

Each cycle that checks the version it builds on records, in the cache entry, which
of the versions the dataset reads files from hold objects under their
`uploads/<id>/` but no final manifest, as a `dataset prune` leaves a version whose
manifest it removed ([#1984](https://github.com/scttfrdmn/cargoship/issues/1984)).
It records that in place, so the entry's age doesn't change, and the entry a cycle
with a change saves keeps it. A balance never removes a manifest, so a version
whose manifest a cycle since the entry still listed was deleted, whatever balance
ran since. So a `delete --allow-dependents` of a version after a balance, before
the next cycle, is seen. So is one after a chunk an interrupted balance left beside
a compaction whose check isn't recorded on its backup, because the prune failed the
check and said so, couldn't record the check it passed and warned `couldn't record
on s3://…, the backup of a compaction, that prune is done checking the compaction`,
or was stopped between its write of the manifest and the check. When a version a
balance may have emptied is gone beside one that was deleted, the heartbeat names
the deleted one.

The record costs a writer that can't read its manifests a listing of the
`uploads/` tree each cycle, for the versions the dataset reads files from that
aren't recorded yet, other than the version the entry names. The listing starts
at the first such version's manifests, so it passes over that version's files.
When a page ends inside a version whose manifest it found, inside one past the
manifests' names, as at its chunks, or before a version it hasn't found a
manifest of, the next page starts at the manifests of the next version it
hasn't ([#2378](https://github.com/scttfrdmn/cargoship/issues/2378)). So a chain
whose versions' objects fit in a page of 1,000 costs one LIST, however many
versions it has. A chain of large versions, or of versions a prune left without
a manifest, costs at most a LIST a version, as a listing of each version's root
does. Before, each version got its own listing: 37 LISTs a cycle that
changes nothing on a chain of 30 versions, against 9 on one of 2. A version
with no manifest there, as one a prune removed or one a release before v0.44.0
stored, is looked for in the `PREFIX//uploads/` tree such a release used. A
version neither listing finds a manifest or any object of, as a direct upload
whose manifest a prune removed, gets the listings of its own two roots, with a
`/` delimiter. So does every version, when S3 denies the listing of a tree.
That is every cycle, in any dataset, as nothing a cycle already lists shows
that a prune with `--keep-last 2` or more removed a manifest under a version it
didn't compact. A version recorded isn't listed again. A prune and then a balance with no cycle
between them still read as a delete, and the cycle after uploads a full version, a
cost, not a loss. So does an entry a build before v0.52.0 saved, when a balance
empties a root before a cycle of this build records it.

What a cycle still can't see: a version recorded so whose remaining objects are
removed after a balance since the entry, outside CargoShip or by a `cargoship
delete --allow-unreadable`. `cargoship delete` keeps the objects another upload's
manifest names. With `--allow-unreadable` it keeps only those a manifest it could
read names, so it removes objects that only unreadable manifests name. A prune
keeps what the versions it keeps read, so no other CargoShip command empties such
a root. The judgment
stands until a full version, or until the entry expires, 30 days after the last
cycle with a change saved it. Then re-validation finds the version's files gone,
and the cycle uploads a full version. The heartbeat note is how to catch it sooner.

The other way round costs a full version, not a loss. After a balance of a
version, a prune that compacts it before the next cycle lists its backup after the
balance's chunks, so the next cycle takes a root the balance emptied for a delete.

A balance of a version other than the one the entry builds on, while a cycle runs,
stores its chunks before the time that cycle's entry records. When it then deletes
the chunks it vacated, the next cycle takes the root it emptied for a delete, and
uploads a full version: a cost, not a loss. An entry written before the time was
kept, as by v0.51.1, keeps #1643's rule until a cycle with a change saves it
again.

Since v0.52.0 a sync also refuses to build on a version whose manifest is stored
but whose own data objects aren't all
([#1638](https://github.com/scttfrdmn/cargoship/issues/1638)). `cargoship delete`
removes an upload's data objects before its manifest, so a delete interrupted
between them leaves a manifest whose files are gone. So does removing an upload's
objects outside CargoShip. Before v0.52.0 the next sync built on it, recorded the
unchanged files as stored, and never uploaded them again, so they didn't restore.
Now the sync names the version and the objects it is missing, records nothing,
and exits `1`, and so does every sync after, until you either:

- finish an interrupted delete with the `cargoship delete s3://…/uploads/<id>` it
  prints; the next sync builds on the version before it, or
- run `sync --force`, which uploads every file as a full version of the dataset.

A `ghostship run` cycle that reads its manifests fails the same way, and the next
cycle after the delete is finished builds on the version before it. Since v0.52.0
its error names the full version to run instead as a `docker compose exec ghostship
cargoship sync --force …` command, with the watch path's `exclude_patterns` as
`--exclude`, its encryption and storage class, and the chunk-shaping flags the
agent runs with. Run it once, from the directory that holds `compose.yaml`
([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). Before, the error
named a bare `sync --force`, which, without `--exclude`, backed up the excluded
paths too.

A sync also refuses to build on a version whose own data objects are all stored
but whose dataset reads files from a version before it whose data objects are
gone ([#2196](https://github.com/scttfrdmn/cargoship/issues/2196)). A
`cargoship delete --allow-dependents` interrupted before it removed the manifest
leaves an older version so, as does a lifecycle rule or a person removing its
objects. Before, a sync reported no changes and exited `0`, and a sync with a
change recorded those files as unchanged, so they were never uploaded again and a
restore of HEAD failed. Now the sync lists the upload roots the dataset reads
from, as `upload --incremental` does, before any "No changes" exit. It lists them
on every run, so an object removed since the last run is caught by the next. Since
v0.54.0 the sync lists them in one listing of the `uploads/` tree, from the first
root to the last, plus one of the legacy `//uploads/` tree, which no release since
v0.44.0 writes ([#2298](https://github.com/scttfrdmn/cargoship/issues/2298)). So a
run that changes nothing costs a LIST per 1,000 objects there, however many
versions the dataset has. Before, it cost 2 LISTs for each version, the root and
its legacy twin: 60 on a chain of 30 versions. When other uploads under the
prefix hold many objects between those roots, the tree's listing stops after as
many LISTs as there are roots, and the rest are listed root by root. It names the
version it builds on, a missing object and the files that don't restore, records
nothing, and exits `1`. Run `sync --force` to upload every file as a full version
of the dataset. A file the source no longer holds can't be uploaded again. A
`ghostship run` cycle that reads its manifests fails the same way, and names the
`docker compose exec ghostship cargoship sync --force …` command to run once.

A writer that diffs against its manifest cache can't read the version before the
broken one, so its cycle uploads a full version in the same dataset, as for a
version that was deleted, and its heartbeat warning names the version. That holds
for a version before the one it builds on whose data objects are gone too
([#2233](https://github.com/scttfrdmn/cargoship/issues/2233)): its cycle lists
the upload roots the cached dataset reads from, and its warning names a missing
object and the files that don't restore. Before, it checked only the data of the
version it builds on, so it reported no changes, and a cycle with a change
recorded those files as unchanged. A `cargoship sync --force` doesn't help such a
writer, since its cycles stay on the cache entry.

`cargoship balance --execute` doesn't leave a version so: it stores the manifest
that names the new chunks before it deletes the ones it vacated. A writer that
diffs against its manifest cache still holds the manifest from before the
balance, which names the vacated chunks, but it finds the balance's chunks
stored in their place. Its cycle builds on the balanced version as a restore
reads it, and its heartbeat warning says the version was rewritten and that the
writer, which can't read the new manifest, couldn't check its data
([#1751](https://github.com/scttfrdmn/cargoship/issues/1751)). Only what a
balance leaves counts as a rewrite:

- every object the cache names that is gone is a chunk;
- everything else stored under the version's `uploads/<id>/` is a chunk under a
  balance's name, `shard-N/chunk-rebalance-M.tar.zst` (or `.tar` uncompressed),
  where N is one of the version's shards and M is above the ID of every chunk
  the cache names under it, as a balance numbers them;
- and there is at least one such chunk.

A direct upload's lost file, or lost data beside anything else, such as a stray
`.DS_Store`, a folder marker or a chunk numbered as no balance numbers it, is
lost data, and the cycle uploads a full version.

The cycle that builds on a rewritten version records what it listed under the
version's `uploads/<id>/`, beside the cache entry
(`~/.cargoship/manifest-cache/<hash>.rewrites`). From then until the writer's
next full version, every cycle checks that each of those objects is still
stored, for that version and for any other rewritten version the dataset
chains through. When one is gone, as a later interrupted delete or a removal
outside CargoShip leaves it, the cycle uploads a full version and its heartbeat
warning names the version and the object. So does a second balance of the same
version, which vacates the first one's chunks, and a record that can't be read.
The record is read as the scan record is: a link there isn't followed, and
anything but a regular file of up to 16 MiB is a record that can't be read.

A version stays in the record only while the dataset reads files from under its
`uploads/<id>/`. Once newer versions replace, or record deleted, every file it
held, with or without a `cargoship dataset prune` since, the dataset reads
nothing from there, and the cycle drops it from the record without a warning,
and without checking its objects, which are no longer the dataset's and which
a prune that drops it removes.

When the dataset still reads files from under a version whose manifest is gone,
as after a prune that compacts the version after it, the record also keeps how
many files it read from under the version when the cycle that built on it
recorded it. That cycle's dataset read every file the version stores, so each
object listed held one of them. While the dataset still reads as many, every
cycle checks each object as before, since a prune keeps every object holding a
file the dataset reads
([#1801](https://github.com/scttfrdmn/cargoship/issues/1801)).

A `cargoship balance --execute` of a version the dataset reads, by a release
from v0.31.0 to v0.54.x, can still take such an object, as one of the version
the prune compacted does: it moves the files it chooses, the pruned version's
among them, into chunks under its own `uploads/<id>/`, and deletes the chunks
it vacated. A balance since v0.55.0 moves only its version's own files
([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)). The writer can't read the new
manifest, but it can list the balance's chunks. So when an object is gone, the
cycle looks under each `uploads/<id>/` the dataset reads for a
`shard-N/chunk-rebalance-M` chunk that the cache doesn't name, that no version
in the record lists, and that S3 lists as written since the version was
recorded. A chunk the record lists for any version, this one or another, was
stored when that version was recorded, so it doesn't count: a balance of another
version before the prune stores one after this version's time
([#1801](https://github.com/scttfrdmn/cargoship/issues/1801)). The record keeps
the newest time S3 listed under the version's `uploads/<id>/` then, so the time
is S3's, not the fleet box's clock. S3 lists times to the second, so a chunk
written in that same second counts as written since.

- If there is such a chunk, a balance ran since the record and may have moved
  the object. The version is dropped from the record, with no warning, and
  judged as described below.
- If there isn't, the object is lost data: a removal outside CargoShip, or a
  lifecycle rule, took it. Since v0.52.0 the cycle uploads a full version, and
  its heartbeat warning says the manifest is gone. Before, the cycle reported no
  changes, with no warning, on a dataset that didn't restore.

A record written before it kept that time counts every such chunk. Either way,
a balance since the record hides a later loss of the version's objects only
while no record lists that balance's new chunks: when no cycle since recorded
the balanced version again, or when no cycle ran between the balance and the
loss. Once a cycle has recorded them, they no longer count, and a later loss is
seen ([#1901](https://github.com/scttfrdmn/cargoship/issues/1901)). A cycle that
runs while a balance is underway, after it stored its
new chunks and before it deleted the ones it vacated, records the new ones, so
when the balance then deletes one of the version's objects, the next cycle takes
it for a loss and uploads a full version. That costs a full upload, but loses
nothing.

Once the dataset reads fewer, as after a later version replaced one of those
files, an object holding only replaced files is the prune's to remove. So the
version is dropped from the record and judged as any version whose manifest is
gone is, only by whether any object at all is still stored under its
`uploads/<id>/` ([#1643](https://github.com/scttfrdmn/cargoship/issues/1643)), or
a balance since the cache entry emptied it
([#1861](https://github.com/scttfrdmn/cargoship/issues/1861)).
The same goes for a version first recorded when an expired cache entry was
re-validated, rather than as the version a cycle built on: some of its files may
have been replaced already, so it records no count. A full version clears the
record. When it can't, the heartbeat warning names the file; remove it.

The writer can't see a loss between the balance and the first cycle that lists
the version after it. That cycle takes what it finds for what the balance left,
as long as it has the shape above. So when, in that window, an interrupted
`cargoship delete` of the version, or a removal outside CargoShip, takes chunks
the balance stored or kept but leaves at least one balance chunk and no other
data object the cache names, the cycle records the lost files as stored. The
same goes for a cached chunk lost after a balance that failed once it had
stored some of its chunks. Since v0.52.0, `balance` deletes those, unless it
couldn't delete them, or kept them because its manifest's write may still be
stored, and then it names them. Until they are deleted, they look like a
finished balance's. To close the window, run a cycle soon after a balance, and
check a version a delete or a failed balance may have touched with
`cargoship verify --deep` from a role that can read it.

## JSON output

`--json` prints one JSON object on stdout when the sync ends, and sends
everything else (progress, notices, log lines) to stderr. It has `upload`'s
fields plus the dataset's `dataset_id` and `version`:

```bash
cargoship sync ./my-data s3://my-bucket/backups/ --json
```

```json
{
  "upload_id": "20261201-50eeb87a61c4f903",
  "bucket": "my-bucket",
  "prefix": "backups",
  "manifest_key": "backups/uploads/20261201-50eeb87a61c4f903/manifest.json.gz",
  "files": 1,
  "bytes": 4,
  "chunks": 0,
  "direct": true,
  "storage_class": "STANDARD",
  "skipped": {
    "symlinks": 0,
    "special": 0,
    "restore_temp_files": 0
  },
  "dataset_id": "20261201-e0cd34f07a9b2c15",
  "version": 2,
  "previous_upload_id": "20261201-e0cd34f07a9b2c15",
  "sync_type": "incremental"
}
```

- `files` and `bytes` are this version's new and changed files, not the whole
  dataset.
- With nothing to upload, `upload_id` is empty, `"unchanged": true` is set,
  `dataset_id` and `version` name the current version, and `direct` is how the
  dataset stores its files.
- `--dry-run` sets `"dry_run": true`, with changes or without, with `files` and
  `bytes` the changes it would upload, and `direct` whether it would store them
  one object a file. Before v0.54.0 a dry run with no changes omitted
  `dry_run`, and every dry run said `"direct": false`.
- `--track-deletes` adds `deleted`, the deletions this version records.
- Since v0.54.0, `sync_type` says whether the version is `incremental` or
  `full`, and `full_version_reason` says why a sync stored a full version
  though a version of its source was stored: `--force`, or the warning it
  printed, as for a chain with a version held rooted (#2141).
- A failure prints `{"error": …, "exit_code": …}` instead, with the same exit code
  as without `--json`, and since v0.54.0 so does an error raised before the sync
  starts, such as a wrong number of arguments. A command line that can't be
  parsed, as one with an unknown flag, prints its error on stderr only.
- A sync that left out files that vanished, were replaced or changed while it
  read them (since v0.53.0) recorded its version without them: it prints the
  result with `skipped_files`, `error` and `"exit_code": 1`, and exits 1
  ([When a file changes during the sync](#when-a-file-changes-during-the-sync)).

The [`--json` result](/reference/commands/upload#the-json-result-upload-sync)
reference lists every field.

## Encryption

`sync` takes upload's [KMS options](/guides/features/encryption):

```bash
cargoship sync ./my-data s3://my-bucket/backups/ \
  --kms-key-id alias/my-key --encrypt-manifest
```

- `--kms-key-id` stores every data object and manifest with SSE-KMS under the key.
  It defaults to the config file's `storage.kms_key_id`. With neither, objects get the
  bucket's default encryption, and a config file with `security.require_encryption:
  true` refuses the sync. After a sync that changes the key, or moves the data into or
  out of KMS, the next `dataset prune` is refused until you vouch for the change,
  since v0.55.0. After `sync --force --kms-key-id NEW`, a prune that removes the
  older versions needs `--trust-manifest-key NEW`
  ([#2657](https://github.com/scttfrdmn/cargoship/issues/2657)). After `sync
  --kms-key-id NEW` without `--force`, a prune that compacts needs `--kms-key-id NEW`
  once, unless `storage.kms_key_id` or the bucket's default encryption names the new
  key ([#2752](https://github.com/scttfrdmn/cargoship/issues/2752)). Vouch only once `dataset versions`,
  or your sync's log, shows that the upload ID the refusal names is one your own sync
  wrote. See [After a change of key, then prune](/guides/features/encryption#prune-after-a-change-of-key)
  for every case.
- `--encrypt-manifest` (needs `--kms-key-id`) also envelope-encrypts each manifest and
  packs every file into chunks. The next sync decrypts the previous manifest to compute
  its delta, so the caller needs `kms:Decrypt` on the key. `dataset prune` refuses a
  dataset that holds a version with an encrypted manifest, whatever it would keep.
  Since v0.52.0 the sync that gives a dataset whose versions have plaintext manifests
  an encrypted one warns of it on stderr, even under `--quiet`, a sync that records
  only deletions and a `--force` full version too
  ([#1888](https://github.com/scttfrdmn/cargoship/issues/1888)).
- Since v0.54.0 a sync builds only on encrypted versions sealed under its own
  `--kms-key-id`, or a key `--trust-manifest-key` names, and judges a version it
  seals over a plaintext one by the key of the data below
  ([#2363](https://github.com/scttfrdmn/cargoship/issues/2363),
  [#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). So after a move
  to a new key, including an alias re-pointed at one, pass
  `--trust-manifest-key OLD_KEY_ARN` on each run, and on the
  `cargoship resume <upload-id>` of an interrupted one (since v0.55.0,
  [#2620](https://github.com/scttfrdmn/cargoship/issues/2620)), while a version under the old
  key is in the chain, or write one full version under the new key with `sync
  --force --kms-key-id NEW --encrypt-manifest`, after which no run needs it. See
  [Envelope-encrypt the manifest](/guides/features/encryption#envelope-encrypt-the-manifest).
- Once a dataset is encrypted, a sync without the same options fails rather than writing
  the next version under weaker encryption. `--force` writes a full version instead. It
  continues the dataset ([#1454](https://github.com/scttfrdmn/cargoship/issues/1454)),
  so while the dataset holds a version with an encrypted manifest, `dataset prune` still
  refuses it. Since v0.52.0 a `--force` full version with a plaintext manifest warns of
  that on stderr, naming those versions in the order to `cargoship delete` them (the
  furthest down the chain first, so none builds on one before it). It names at most 20,
  with the count of the rest: once those are deleted, `cargoship dataset prune` names one
  of the rest each time it refuses.
  A [`ghostship`](/enterprise/ghost-ship#encryption) cycle refuses the same since v0.52.0
  ([#1641](https://github.com/scttfrdmn/cargoship/issues/1641)); its watch path's
  `drop_encryption: true` starts a new dataset instead.
- Since v0.56.0 a sync is refused, exit `2`, when its `--kms-key-id` (or
  `storage.kms_key_id`) is the AWS managed key `alias/aws/s3`, or its alias
  ARN, and the previous version's data is under another key: every principal
  in the account may use `aws/s3` through S3, so `s3:GetObject` alone would
  read the new version
  ([#2936](https://github.com/scttfrdmn/cargoship/issues/2936)). Nothing is
  written. Pass the customer managed key the data is under, or `--force` to
  start a full version under `aws/s3` on purpose. A fleet cycle refuses the
  same. See
  [Resume, sync and fleet agents](/guides/features/encryption#resume-sync-and-fleet-agents).
- Since v0.52.0 a sync checks the versions it builds on as `restore` checks them
  ([#1629](https://github.com/scttfrdmn/cargoship/issues/1629), see
  [A plaintext manifest beside KMS-encrypted data](/guides/verifying#a-plaintext-manifest-beside-kms-encrypted-data)).
  A plaintext manifest that isn't stored under its data's KMS key is refused, and the
  sync exits `1` without writing anything: a version built on it wouldn't restore.
  `--dry-run` refuses too. Pass `--trust-plaintext-manifest` if you know the manifest is
  genuine. Every later sync checks the chain again, so pass it each time, or use `--force`
  once to start a full version that doesn't build on it.
- A `ghostship run` cycle makes the same check. A refused cycle fails and backs up nothing.
  Its heartbeat reports the source as failing, with the refusal as `last_error`, so
  `fleet monitor` alerts once the source has had no successful backup for longer than
  its threshold. A
  write-only writer may read its manifests but not its data, so it checks each plaintext
  manifest against the KMS key the manifest records for its data. A manifest that records
  none, such as one that names no data of its own, is checked against the key the version
  before it records. So is a manifest whose data `sync` can't find. A writer that diffs
  against its manifest cache checks that the version it builds on is still stored as it
  wrote it: an encrypted manifest replaced by a plaintext one is refused. Since v0.52.0
  the refusal names the way to start over ([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). A
  writer that read S3 gets the `cargoship sync --force` command line to run in its
  container once, with the watch path's `exclude_patterns` as `--exclude` and its
  encryption. A writer on its manifest cache gets the `rm` of its cache entry: its
  next cycle uploads a full version of a new dataset. Before, the refusal named a bare
  `cargoship sync --force`, which, without `--exclude`, backed up the excluded paths
  too, and after which a writer on its cache was refused again.

## sync vs. upload --incremental

Both do incremental transfers. Reach for `sync` when you want a repeatable
directory-mirroring workflow that finds the previous version for you. Reach for
[`upload --incremental`](/guides/uploading#incremental-sync) when you already
hold a specific previous manifest and want to layer one incremental pass on top
of it. They detect changes differently: `sync` compares size and modification time
only, while `upload --incremental` reads every same-size file and compares its
MD5 with the previous manifest's, which catches an edit that kept both.

## Best practices

::: tip
- **Always `--dry-run` first** on a new sync target — confirm the new/changed
  counts look sane before spending bandwidth.
- **Use `--force`** when mtimes can't be trusted (restored trees, CI, `rsync`): there
  is no content-comparison mode, so a full re-upload is the only way to re-baseline.
- **Add `--track-deletes`** only when you want the archive to mirror the source;
  leave it off when you want an append-only history.
- **Pin `--region`** (or set `AWS_REGION`) so scheduled syncs never guess wrong.
- **Run quiet in cron**: add `-q` and check the exit code.
:::

## See also

- [Uploading data](/guides/uploading) — one-shot uploads and the `--incremental` flag.
- [Resuming interrupted uploads](/guides/resuming) — for `upload`; a failed sync just runs again.
- [Concepts: upload & manifest](/intro/concepts#manifest) — what a sync produces.
- Reference: [Uploading & sync commands](/reference/commands/upload).
