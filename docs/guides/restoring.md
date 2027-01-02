# Restoring files

`cargoship restore` gets files back out of an upload, and — unlike
[`download`](/guides/downloading) — it handles Glacier / Deep Archive retrieval.
You select what to restore by path, content hash, Git commit, DVC pipeline stage,
or everything (`--all`), and CargoShip downloads only the chunks that contain those
files. For a `sync` dataset, restoring any version's URL restores the whole dataset
as it was at that version. The full flag list lives in the
[command reference](/reference/commands/inspect).

You rarely need `-r`/`--region`: the region comes from `AWS_REGION` or your profile,
else the bucket's own ([how the region is chosen](/start/aws-setup#region)).

```bash
cargoship restore S3_URL OUTPUT_DIR [selection flags]
```

`S3_URL` is the upload's URL as `upload` prints it:
`s3://BUCKET/PREFIX/uploads/UPLOAD_ID`, or `s3://BUCKET/uploads/UPLOAD_ID` for an
upload made to the root of a bucket. `info`, `list`, `verify`, `delete`,
`download`, `browse`, `shell` and the `dvc` commands take the same URL. A URL
without `uploads/UPLOAD_ID` is refused with a usage error (exit 2); the one
exception is [`--dataset-id`](#restoring-a-dataset-version), where `S3_URL` is the
dataset's bucket and prefix.

```bash
cargoship restore s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./out \
  --file data/train.csv --file models/model.pkl
```

## Selecting what to restore

Pick **one** selection mode:

- `--file` — one or more file paths (repeatable).
- `--all` — every file in the upload (disaster recovery).
- `--hash` — a single file, by its MD5 content hash.
- `--git-commit` — every file of an upload made at a given Git commit.
- `--dvc-stage` — all files produced by a named DVC pipeline stage.

Give exactly one mode (`--file` can repeat). Since v0.47.0 a restore with two
modes is refused (exit 2). It used to apply only the first of `--all`, `--hash`,
`--dvc-stage`, `--git-commit` and `--file`, in that order, and ignore the rest.
Since v0.57.0 a mode given empty (`--file ""`, `--hash ""`, `--git-commit ""`
or `--dvc-stage ""`) is refused too (exit 2), before the output directory is
created, as `download --files ""` is
([#3027](https://github.com/scttfrdmn/cargoship/issues/3027)). An empty
`--file` was taken for a path, matched no file, and exited 1, after it had
created the directory. An empty value of one of the others was read as none
given, so beside another mode it was ignored without a word.

```bash
# Everything, into an empty directory
cargoship restore s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./full-restore --all

# By MD5 content hash
cargoship restore s3://my-bucket/.../20260721-a1b2c3d4e5f60718 ./out \
  --hash d8e8fca2dc0f896fd7cb4cb0031ba249

# Everything a DVC stage produced
cargoship restore s3://my-bucket/.../20260721-a1b2c3d4e5f60718 ./out \
  --dvc-stage preprocess

# Everything uploaded at a Git commit (the full 40-character SHA)
cargoship restore s3://my-bucket/.../20260721-a1b2c3d4e5f60718 ./out \
  --git-commit 4fa59ee2c1d0b8e7a6f5d4c3b2a1908f7e6d5c4b
```

`--file` takes the path relative to the directory you uploaded
(`data/train.csv`), the full absolute path the manifest records, or just a file
name. A relative path matches the recorded path that ends with it, and a bare name
matches by file name; if more than one file matches, the restore is refused and
the candidates are listed, so it never picks one silently. `cargoship list` shows
the recorded paths. A file named more than once, by one name or by two (such as
`train.csv` and `data/train.csv`), is restored once and counted once. A
`--dry-run` counts it once too, and so does `restore jobs download` for a file
a Glacier restore's job names twice. Before v0.55.0 it was written, then
reported failed, exit 1
([#2702](https://github.com/scttfrdmn/cargoship/issues/2702)).

Since v0.52.0, a `--file` holding a `\`, such as `sub\y.txt` copied from a
Windows listing, is matched as written first, since on macOS and Linux a file
name may hold a `\`. If no file matches it that way, its `\` is read as a
separator. For a version uploaded from macOS or Linux, the restore then says on
stderr which file it took the target for, and where under the output directory
it wrote it. A Windows writer's version uses `\` as its separator, so there the
target names the file exactly and nothing is said. `restore --dry-run` and
`download --files` say the same.

`--hash` looks the hash up among the MD5s CargoShip records as it uploads each
file, in the same pass that takes the file's SHA-256. They are recorded whenever
per-file checksums are on, which is the default. An upload made with
`--no-file-checksums`, or before v0.46.0, has none, so `--hash` finds nothing in
it; restore by `--file` instead. When several files have the same content,
`--hash` restores one of them.

The `--git-commit` and `--dvc-stage` modes read the provenance metadata CargoShip
records at upload time, so you can reconstruct exactly the inputs or outputs of a
pipeline run:

- `--git-commit` matches the commit recorded by `upload --git-metadata`, exactly:
  give the full 40-character SHA (`git rev-parse HEAD`), not a short one. It
  restores every file of the matching upload, since an upload records one commit.
- `--dvc-stage` matches the stage names recorded by `upload --dvc-auto` or
  `--dvc-stage`. See [DVC integration](/reference/commands/dvc) for how stages are
  tracked.

## Restoring a dataset version

Every `sync` (or `upload --incremental`) adds a version to a dataset. Restoring a
version's own URL restores the dataset as of that version. To pick a version by
number or by date without looking up its upload ID, name the dataset and pass the
bucket and prefix as `S3_URL`:

```bash
# Dataset IDs and their version counts
cargoship dataset list s3://my-bucket/archives

# Version 3
cargoship restore s3://my-bucket/archives ./v3 --all \
  --dataset-id 20260721-a1b2c3d4e5f60718 --version 3

# The newest version made on or before 1 August, local time
cargoship restore s3://my-bucket/archives ./as-of --all \
  --dataset-id 20260721-a1b2c3d4e5f60718 --as-of 2026-08-01
```

Without `--version` or `--as-of`, `--dataset-id` restores the latest version.
`--version` and `--as-of` are mutually exclusive. `--as-of` names a day in your
local time zone and includes every version made on it.

A version counts as made when it and every version it builds on were made, so a
version recorded with an earlier time than its parent, after the writer's clock
stepped back, isn't taken for a day before its parent's. Since v0.55.0 that
holds after `dataset prune` compacts such a version, too: the compaction records
the newest time of the versions it merged, and counts from it
([#2706](https://github.com/scttfrdmn/cargoship/issues/2706)). A compaction an
earlier release stored counts from its own time. Since v0.56.0 a full version
(`sync --force`, or a fleet cycle's after its cache expired), which builds on no
version, counts as made no earlier than the version it records it replaced: a
full version a writer with its clock behind (a NAS with a dead clock battery)
recorded before the version it replaced, and every version built on it, isn't
taken for a day before that version's
([#2886](https://github.com/scttfrdmn/cargoship/issues/2886)). Since v0.57.0
that holds once `dataset prune` removes the version it replaced, too: prune
stores the full version again, recording the time it counted from
(`not_before`), and a compaction of a version built on it counts from that time
([#3005](https://github.com/scttfrdmn/cargoship/issues/3005)). A full version
stored since v0.57.0 records that time itself when it is later than its own
([#3053](https://github.com/scttfrdmn/cargoship/issues/3053)). In v0.56.0 such a
prune left the full version, and the versions built on it, counted from the
full version's own time again. A prune that can't store the manifest again (S3
refuses the write, or another command stored the manifest meanwhile) stops
before it deletes anything, and names a `--keep-last` that keeps the version it
continues. Object Lock doesn't stop the write, which stores a new version of the
manifest, as a compaction does. `delete` of the version a full version replaced
stores the full version again the same way, before it deletes anything, and
refuses when it can't: the full version's manifest is encrypted
(`--encrypt-manifest`), or S3 refuses the write. So does `delete
--allow-dependents` of a version that a full version replaced a version built
on. `--allow-undated-replacement` deletes it anyway, and names on stderr each
full version it leaves counted from its own time
([#3053](https://github.com/scttfrdmn/cargoship/issues/3053)). In v0.56.0 such a
delete left the full version counted from its own time. A full version records the version it replaced
since v0.52.0, when that is known. One that records none, in a forked dataset or
from an earlier release, counts from its own time: a version numbered below it
may be another branch's, written after it. In
a forked dataset (two syncs built on one version), `--as-of` takes the version
on the branch the latest version continues, as `--version` does. Since v0.57.0
that branch is followed across a full version to the version it records it
replaced ([#3007](https://github.com/scttfrdmn/cargoship/issues/3007)). Before,
a full version on the latest version's line ended it there: `--as-of` a day
before the full version took the other branch's version, and `--version N`
refused a number both branches hold.
`browse --as-of` and `dataset diff` with a date select the same way. Before
v0.52.0 they took the newest version recorded on or before the day, whatever it
built on.

The other side of this is a writer whose clock was ahead. A version recorded
with a time in the future counts every version that continues it as made no
earlier than that time, a full version that records it replaced included, so
`--as-of` an earlier day can't reach them. To find one, list the versions with
`cargoship dataset versions S3_URL --dataset-id ID --json` and look for a
`created_at` later than that of the versions numbered above it. Restore the
versions after it with `--version N`.

Two names from different versions can differ only in case or Unicode
normalization (`Data.csv` in version 1, `data.csv` in version 2). Since v0.55.0,
when the newer version records that its source ignores case, as a sync from
macOS's APFS or from NTFS does, a name that differs only in the case of its
ASCII letters is one place there, and the dataset's latest version holds only
the newer name ([#2703](https://github.com/scttfrdmn/cargoship/issues/2703)).
`--version` of the older version still restores the older name. Otherwise the
manifest can't tell a rename from two separate files, and a case-insensitive destination
(macOS, Windows) or a normalizing one (macOS) can hold only one of them. By
default such a restore is refused before anything is written, and the error names
each pair. Restore to a destination that tells the names apart (a case-sensitive
Linux filesystem) to keep both, or pass `--newest-name-wins` to restore the newer
version's file and leave the older one out. The summary then lists every name
that was left out.

Since v0.58.0 the checks a restore makes before it fetches anything leave such
an older name out first, as the restore does: it isn't listed as a file that
will fail, or that `--skip-existing` keeps
([#3185](https://github.com/scttfrdmn/cargoship/issues/3185)). Two rules decide
it:

- **What a restore retrieves from Glacier doesn't depend on the destination's
  answers.** It retrieves the chunks a `--dry-run` of it counts. An older
  name's chunk is left out only where every answer the destination could give
  leaves the name out. The restore's own write, and a
  `restore jobs download` in another process, write only some of those files,
  so neither needs a chunk that wasn't retrieved. A retrieval can therefore
  fetch a chunk that the write then doesn't use, such as the older name's on a
  destination that turns out to ignore case. That chunk is counted in the
  chunks and the cost the restore says it retrieves.
- **What the restore lists, and what it writes, follow the answers of the
  destination's probes, asked in the process that writes.** A restore that
  isn't a dry run asks the destination whether it ignores case and
  normalization before its checks. Its lists of files that will fail and files
  `--skip-existing` keeps, and its writes, follow those answers. A `restore jobs
  download` asks again, and writes by its own answers. The files a probe makes
  to ask are removed. A probe that fails gives no answer: the checks judge the
  older name as a dry run does, and the restore asks again before it requests
  a retrieval from Glacier, and before it writes. If that probe fails too, and
  the restore holds a pair whose older name only the answer it assumed leaves
  out, the restore is refused, whatever its existing-file policy. The refusal
  names the pair and the probe's error, and nothing is written. No file is
  left out on a guess. That includes a destination whose probe fails, such as
  a read-only one, that already holds every file, restored with
  `--skip-existing`: v0.57.0 left the older name out on the guess and exited
  `0`, and the restore now refuses. Make the destination writable, so its
  probe can answer, and restore again, or restore the names of each pair
  separately. No flag gets past the refusal.
- **`restore jobs download` checks and reads only chunks the restore
  retrieved.** It checks (HEADs), prices and counts the chunks the restore
  retrieved, less those of the files `--skip-existing` keeps, and reads some of
  them. A name that its own probe's answers leave out is neither read nor
  counted as a file to read again.

A `--dry-run` writes nothing at the destination, so it can't ask: it leaves out
only a name that every answer leaves out, and its lists can name both the older
and the newer name where the destination's case or normalization decides. So
can those of a restore whose destination isn't there yet. Before, the checks
judged the older name too, so a restore could list it as a file that will fail
and then leave it out, and exit `0`. And a restore whose probe failed left the
older name out because of the answer it assumed, and exited `0`.

On Windows, two names that differ only in trailing dots or spaces
(`report.txt` and `report.txt.`, or `d/f.txt` and `d./f.txt`) are one file,
since Windows drops a name's trailing dots and spaces. A Linux or macOS source
can hold them as two files. Since v0.52.0 two such names from one version are
refused before anything is written, as two names for one file are, and two from
different versions are handled as a rename, as above
([#1621](https://github.com/scttfrdmn/cargoship/issues/1621)). Before, the second
file replaced the first, and both were counted restored. Restore them on Linux
or macOS to keep both.

A destination that ignores case is asked about two names the way it compares
them ([#2192](https://github.com/scttfrdmn/cargoship/issues/2192)). macOS's
APFS folds case by Unicode's case folding, which also makes `ſ` and `s`, `ς`
and `σ`, `µ` and `μ`, or `ß` and `ss` one name, but not `ı` and `i`. Windows
compares names one character at a time by its own uppercase table, which
leaves many letters as they are, so `ſ` and `s`, `ς` and `σ`, `µ` and `μ`, and
`ß` and `ss` are all two names on NTFS. Before v0.53.0 names were compared
lower-cased. Two files such as `ſ.txt` and `s.txt` were restored into one file
on macOS, and the restore counted both restored and exited 0. Two names that
both keep apart, such as `İ.txt` and `i.txt`, were refused.

The restore asks the destination itself whether it ignores case or
normalization, not each directory under it. A directory under it can still
ignore case where the destination doesn't. Examples are an ext4 casefold
directory (`chattr +F`), a FAT, exFAT, SMB or case-insensitive APFS volume
mounted under the destination, and a Windows directory with case sensitivity
turned off. There, `sub/A.txt` and `sub/a.txt` aren't refused before anything
is written. Since v0.55.0, under the default policy and `--skip-existing`, the
restore writes each file without replacing anything already at its name
([#2615](https://github.com/scttfrdmn/cargoship/issues/2615)). It uses
`renameat2` with `RENAME_NOREPLACE` on Linux and `renameatx_np` with
`RENAME_EXCL` on macOS. Elsewhere, on a filesystem without them (NFS, some
FUSE filesystems), and under a seccomp profile that refuses `renameat2` (as
Docker's default does), it checks the name just before the rename. It does
that for one file of a directory at a time, while other directories' files go
on. It falls back only on the filesystem that lacks the rename, so other
filesystems mounted under the destination still use it. A check that fails,
as a stale NFS handle or a timeout does, fails that file alone and renames
nothing. The files after it are still restored.
So the second file of the pair fails, and the first is kept:
`refusing to restore sub/a.txt: something is at that name now, which wasn't when the restore checked the destination: …`.
The restore restores the rest and exits `1`. A file written at a name
after the restore checked the destination is kept the same way. Before, the
second file replaced the first, both counted as restored, and the restore
exited `0`. Under `--overwrite`, which replaces what is at a file's name, the
second file still replaces the first. Don't pass `--overwrite` to a
destination with such a directory under it.

A Linux or macOS source can also hold a name Windows can't create at all:
- a name with `<`, `>`, `:`, `"`, `|`, `?`, `*` or a control character;
- a name with a backslash (`a\b.txt`), which Windows reads as a separator
  between names. Before v0.52.0 it restored as `a/b.txt`, and could merge with
  a real `a/b.txt`;
- a device name: `CON`, `PRN`, `AUX`, `NUL`, `COM1` to `COM9`, `COM¹` to
  `COM³`, `LPT1` to `LPT9`, `LPT¹` to `LPT³`, `CONIN$` or `CONOUT$`, also with
  spaces or dots after it (`CON `). Before Windows 11, this includes a device
  name with an extension, such as `aux.c`;
- a directory whose name ends in a space, in two or more dots, or in a space and
  a dot (`d /f.txt`, `d../f.txt`, `d ./f.txt`). Windows makes the directory
  without them, but looks for a file under it with them. It drops a single
  final dot both ways, so a name that ends in one dot (`d./f.txt`) is one name
  both ways, `d`, as above.

Since v0.52.0 a restore on Windows counts each such file as failed before it
requests or writes anything for it, and names the rule the name breaks
([#2072](https://github.com/scttfrdmn/cargoship/issues/2072)). The other files
restore. For a name that only a directory breaks, `restore --flatten` and
`download --flatten` restore the file without its directories. Otherwise, or in
`cargoship shell` and `browse`, which have no `--flatten`, restore it on Linux
or macOS. Before, such a file failed partway, with an error that named a
temporary file or said `path escapes from parent`. Any file stored after it in
the same chunk failed too.

A restore or `browse` from Glacier or Deep Archive checks these names before it
requests a retrieval, which is billed. It requests no retrieval of a chunk
that only such files need, so this restore is billed none for them
([#2104](https://github.com/scttfrdmn/cargoship/issues/2104)). A chunk that
another file of the restore needs is still retrieved. A job saved before
v0.52.0 still holds such chunks, and `restore jobs check` requests one again
when its restored copy has expired. A restore that exits without `--wait`
before its retrievals finish lists each file that will fail and why. So does a
restore that refuses more of them than the five reasons its error lists.
`--dry-run` lists them as files that would fail, and its estimate leaves their
chunks out. With `--json` it gives each one's `path` and `reason` under
`would_fail`.

The same goes for a stored 8.3 name that Windows would open as a file or
directory already at the destination, as described under Windows 8.3 short
names below ([#2112](https://github.com/scttfrdmn/cargoship/issues/2112)).
That check looks at the destination as it is when the retrieval is
requested.

The same goes, on any platform, for a file whose path the destination refuses
to write through ([#2193](https://github.com/scttfrdmn/cargoship/issues/2193)).
That is one under a name in its path that is a regular file or a symbolic link
there (`data` for `data/a.txt`), or, under `--overwrite`, one whose own path
holds a symbolic link or a directory. A restore never writes through a link,
and can't replace a directory with a file. Without `--overwrite`, anything
already at a file's path is handled by the existing-file policy, as below.
Since v0.53.0 the restore fails each such file before it fetches anything for
it, with the reason (`refusing to restore under data: path component is a
symlink`), and a restore from Glacier or Deep Archive requests no retrieval of
a chunk that only such files need. Before, the Glacier pre-flight passed them.
The restore then requested the chunk's retrieval and failed the files once the
chunk arrived, along with the files stored after them in that chunk. A directory
at a file's path failed only after the whole file had been written.

A version can hold one file twice, under two spellings of a Windows source root
(`C:\Data\x.txt` and `c:\data\x.txt`), as a v0.51.1 `dataset prune` compacted a
chain whose root changed case
([#1972](https://github.com/scttfrdmn/cargoship/issues/1972)). Both copies
restore to `x.txt`. If they hold the same bytes, the restore writes one and
says on stderr which it left out. A newer version's copy wins over an older
one's. If one version's copies aren't recorded as the same bytes, nothing it
records says which is newer, so the restore is refused before anything is
written, naming each copy with its size and modification time. Pass
`--keep-copy` with the recorded path of the copy to restore, once for each
file. The slash form needs no quotes, and every shell passes it as it is:

```bash
cargoship restore s3://my-bucket/archives/uploads/<id> ./restored --all \
  --keep-copy c:/data/x.txt
```

The refusal's example double-quotes a path that holds a space or a character
such as `&` or `(`, which every shell then passes as it is. For a path that
holds `$`, a backtick, `!`, `%` or a curly quote (such as `$RECYCLE.BIN`), it
asks you to quote the path for your shell, since some shell reads each of
those even in double quotes. In sh, bash, zsh and PowerShell, single quotes do it:
`--keep-copy 'C:/$RECYCLE.BIN/x.txt'`.

Of copies with the same bytes, `--keep-copy` chooses the copy that is read. A
`--keep-copy` that names no such copy, or two copies of one file, is a usage
error (exit 2). The copies are decided before anything is requested: a version
in Glacier whose copies need a `--keep-copy` is refused before any retrieval is
requested or a job saved, and `--dry-run` says whether the restore would refuse
or which copies it would leave out. A restore that waits on Glacier saves
`--keep-copy` with its job, and `restore jobs download --keep-copy` replaces it.
`download` and `browse` take the flag as well. `list` and `verify` name each
such file on stderr and say what a restore does with it, and `list --json`
reports them as `root_spelling_copies`.

### Windows 8.3 short names

On an NTFS volume that makes 8.3 short names, a file whose name isn't a valid
8.3 name gets a second name, its alias. For example, `LongFileName.txt` is also
`LONGFI~1.TXT`. Windows makes them on the system drive by default.

A Linux or macOS source can hold `LongFileName.txt` and a file literally named
`LONGFI~1.TXT` as two files. Restored to such a volume, they were one: the
second was written over the first through its alias, and both were counted
restored.

Since v0.52.0 a restore on Windows refuses such a pair before anything is
written, and names both stored files
([#2071](https://github.com/scttfrdmn/cargoship/issues/2071)). This applies to
two file names in one directory and to two directory names. It asks the
destination whether its volume makes short names, once and only when the
restore holds such a pair. A probe that fails counts as a volume that does.
Restore such files on Linux or macOS, or to a volume that makes no short names.
To check a volume, run `fsutil 8dot3name query D:`. Restoring each file to a
separate directory with `--file` also works, but `--flatten` doesn't help,
since the two names are in one directory already.

The pair is found from the names alone. NTFS makes an alias from the long
name's first six characters (with spaces and all dots but the last dropped),
`~1` to `~4`, and the first three characters of its extension. Past four such
names in a directory, it uses two characters, four hex digits of a hash, and a
number (`LO1A2B~1.TXT`). The hash can't be predicted from the names, so a
stored name of that hashed form is matched by its first two characters and its
extension only. It may refuse a pair the volume would keep apart, such as
`LO1A2B~1.TXT` beside `LogFile-2026.txt`, but it never lets one merge. A
character beyond ASCII in the long name matches whatever follows it, for the
same reason.

Names are compared as NTFS compares them, by its uppercase table
([#2235](https://github.com/scttfrdmn/cargoship/issues/2235)). Before v0.53.0
they were compared lower-cased, which made the Kelvin sign `K` and `k`, or `İ`
and `i`, one name, though NTFS keeps each pair apart. So a pair across two
such directories, `K/LongFileName.txt` beside `k/LONGFI~1.TXT`, refused a
restore that works. And of two such names in one directory only the first was
checked for an alias.

The restore's own temporary files count as names too. Each file is written as
`.cargoship-restore-<hex>.tmp` beside where it goes, and a file with no
checksum of its own waits as one until its chunk is proven. Such a file's alias
is `CARGOS~1.TMP` to `CARGOS~4.TMP`, or of the hashed form past four, such as
`CA1A2B~1.TMP`. A stored file of that name would replace the waiting file
through its alias. So a stored name that may be such an alias is refused the
same way, in a directory that a file is restored to and at the top of the
destination.

A stored name in 8.3 form can also be the alias of something already at the
destination under another name. When `--overwrite` would write such a file
name over that file, that one file fails and the file there is kept. A
directory name works the same way. A stored `LONGDI~1/a.txt` would otherwise be
written into an existing, unrelated `LongDirName`, and with `--overwrite` would
replace `LongDirName\a.txt`. That file fails too, and the directory there is
left as it was. The error names what the alias opens, and says to restore the
file to a new or empty directory, or on Linux or macOS. This check runs on any
Windows volume, without the probe: a volume where 8.3 names have been turned
off keeps the ones it made before, and the probe finds that it makes none
([#2112](https://github.com/scttfrdmn/cargoship/issues/2112)). It reads each
destination directory that holds such a name once per restore. A name in 8.3
form that is there, in a directory the restore can open but not list, can't be
checked, so that file fails under any policy, `--skip-existing` included, and
the restore exits 1.

Since v0.52.0 the same file fails under `--skip-existing` and the default
policy too, with the same error
([#2105](https://github.com/scttfrdmn/cargoship/issues/2105)). Before, the
alias was taken for a file of that name: `--skip-existing` counted the stored
file as kept, and the default policy refused the whole restore, saying
`LONGFI~1.TXT` already exists. The other files restore.

Since v0.53.0 these checks compare names as NTFS does
([#2235](https://github.com/scttfrdmn/cargoship/issues/2235)). NTFS keeps a
long s (`ſ`) apart from `S`, and a dotless i (`ı`) apart from `I`. Before, a
file such as `ſongfi~1.txt` in the directory was taken for a file named
`SONGFI~1.TXT`. A stored `SONGFI~1.TXT`, which the volume opens as
`SongFileName.txt`, then went to the existing-file policy as it did in
v0.51.1. The default policy refused the whole restore, and `--skip-existing`
counted the stored file as kept. Only the check just before the write stopped
`--overwrite`. Now that file fails under every policy like any other alias,
and the other files restore.

Each file whose path has a name in 8.3 form is checked once more just before
it is written, on any Windows volume. So a file that another process creates
during the restore, such as `LongFileName.txt`, isn't replaced through the alias
the volume gives it: the stored `LONGFI~1.TXT` fails with the same error, and
the rest of its chunk restores. That includes an `--enable-dedup` duplicate
written from it, and the other files of a direct upload's object. Another
process can still create such a file between
that check and the write. When the name is a directory's and is caught only
here, the directories the restore made under it for that file are left in
the other directory, empty: a stored `LONGDI~1/sub/a.txt` leaves an empty
`LongDirName\sub`.

A volume mounted in a directory under the destination is a reparse point
there, as a junction is. The restore writes nothing through one: the files
under it fail with `refusing to restore under …: path component is not a
directory`, and none of them can be written over another through an alias
there.

On Linux or macOS, a FAT volume (`vfat`, `msdos`) finds a file by its 8.3
short name too, and a restore there doesn't check for one. That hasn't been
verified on such a volume. Restore files like these to a filesystem without
short names, such as ext4, APFS or exFAT.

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
match, none of those files is written. Every file's size in the archive must also
match the size the manifest records, with or without a checksum of its own (since
v0.51.0 for a file without one).

- `--no-verify` skips restore-time verification (faster, but a corrupted stored
  object would be written out silently). Leave it on unless you have a specific
  reason not to.

The manifest is checked too, before anything is written. Since v0.51.0:

- **A plaintext manifest over KMS-encrypted data.** When the data is under a KMS
  key and the plaintext manifest isn't stored under that key, restore refuses it
  (exit `1`), since it may have replaced an encrypted manifest. Find out how it got
  there, then pass `--trust-plaintext-manifest` if it's genuine. See
  [A restore refuses the manifest as not trusted](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted).
- **A copied or moved upload.** A manifest that records another upload ID was
  copied or moved from that upload, and the keys it names are that upload's.
  Restore refuses it (exit `1`); `--allow-relocated` reads it from this upload's
  own objects instead.
- **A chain uploaded from more than one directory.** An `upload --incremental
  --prev-manifest` of a parent uploaded from another directory made a chain whose
  versions record different source roots. Files are matched by their whole path,
  so a file a newer version replaced would come back, and an older directory's
  files would be written under their whole path. Since v0.52.0 restore refuses it
  (exit `1`), and restore, `list` and `verify` name each directory and the
  versions that record it. `--allow-mixed-roots` restores it anyway
  ([#1713](https://github.com/scttfrdmn/cargoship/issues/1713)). A Windows
  writer's root is compared without case, as NTFS and SMB compare names:
  `C:\Data` and `c:\data` are one root, so a chain of both restores, each file
  at its place under it, while the names under it keep their case
  ([#1826](https://github.com/scttfrdmn/cargoship/issues/1826)). A newer version
  whose source ignores case hides an older version's file at the same path
  without case, root included, even one whose own root keeps case. For example,
  a version uploaded from macOS at `/data` that holds the file `/data/dir` hides
  `/Data/dir/x`, uploaded from Linux at `/Data`. So `--allow-mixed-roots`
  restores the latest version without that file, and says nothing.
  `restore --version` of the older version still restores it
  ([#2796](https://github.com/scttfrdmn/cargoship/issues/2796)). The same holds
  for:
  - **A compacted chain.** `dataset prune` refuses to compact such a chain, in a
    dry run too, unless `--allow-mixed-roots`. A compacted chain is one manifest
    with one root, so readers judge it by its files instead: restore refuses one
    whose files aren't all under the root it records, and `list` and `verify`
    name that root and a file outside it. That covers one compacted before
    v0.52.0. A root recorded relative or unclean (`ghostship run ./my-data`
    records `./my-data`) is compared clean, so it holds the files walked under
    it.
  - **`download`.** It refuses to write a file outside the version's source
    root, whether no selector chose the files or one did (`--pattern '*'`
    selects every file). A selection of files under that root only gets the
    warning.
  - **`browse` and the shell's `get`.** Since v0.54.0 they refuse, as
    `download` does, a selection that holds a file outside the version's source
    root, before anything is restored or retrieved. `browse --allow-mixed-roots`
    and `get --allow-mixed-roots` restore it anyway. Before, both only warned,
    then restored the older directory's files, a file a newer version replaced
    among them, and `browse` exited `0`
    ([#2302](https://github.com/scttfrdmn/cargoship/issues/2302)).
  - **The `dvc` commands.** `dvc export` refuses, as `download` does, since it
    would write `.dvc` files for the copies a newer version replaced. `dvc
    stages` and `dvc status` warn, on stderr, so `--json` output stays clean.
  - **`info --json` and `list --json`.** They warn on stderr too, and say it in
    a `mixed_source_roots` field
    ([#1827](https://github.com/scttfrdmn/cargoship/issues/1827); see
    [Inspecting](/guides/inspecting)). `info --json`'s stdout is still the
    version's manifest as stored, with the field after its own members. A
    chain it can't resolve gets a warning on stderr, and doesn't fail it.
  - **`restore jobs download`.** A job keeps the restore's `--allow-mixed-roots`.
    One saved without it, as every job before v0.52.0 was, is refused and stays
    ready for a run with the flag.

A `--dry-run` of a version whose manifests the restore doesn't trust exits
`1`, as the restore does, since v0.55.0
([#2617](https://github.com/scttfrdmn/cargoship/issues/2617)). Such a version
is a plaintext manifest over KMS-encrypted data, or an encrypted manifest
sealed under another KMS key than the version it builds on. The dry run judges
each object the restore would read, as the pre-flight's `HEAD` found it, the
way the restore's read of that object judges it, and reads no data. The
restore judges each read, not the version: through a version refused for its
data under a KMS key, it reads a file whose object is stored outside KMS,
which shows nothing of the manifest. So a dry run of only such files exits
`0`, as the restore does. It prints its plan, then the restore's refusal,
`dry run: restore refused: …`, with the flag that gets past it. With `--json` the plan is still on stdout, with the refusal as
`read_refused`. `download --dry-run` does the same, with `download refused: …`.
A dry run that would read no data, such as one whose files `--skip-existing`
all keeps, refuses nothing, as the restore reads nothing. Before, the dry run
exited `0` with the plan and said nothing of the refusal.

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
  Only a regular file counts as an existing copy of a file. A directory, a
  symbolic link (one that leads to a file included) or anything else that isn't
  a regular file at a file's path fails that file, and what is there is left as
  it was. The other files are restored and the restore exits `1`. Before
  v0.54.0 these were counted as kept, so the restore exited `0` with no copy of
  the file ([#2301](https://github.com/scttfrdmn/cargoship/issues/2301)).

The same flags apply to `download`, `browse` and `restore jobs download`. In
`cargoship shell`, use `get -f` to replace an existing file. A restore from
Glacier makes this check before it requests a retrieval, as described under
[Refused before any retrieval](#refused-before-any-retrieval).

With `--skip-existing`, a restore or `browse` from Glacier or Deep Archive
requests no retrieval of a chunk that only the files it keeps need, and
`--dry-run` leaves those chunks out of its estimate
([#2234](https://github.com/scttfrdmn/cargoship/issues/2234)). Before, the
restore requested and paid for such a chunk, then kept every file in it. A
chunk that a file the restore writes needs is still retrieved. The check looks
at the destination as it is when the retrieval is requested. If you remove a
kept file before a saved job's download, that file fails then, since its chunk
wasn't retrieved: run the restore again for it. The same holds for a kept file
whose chunk the restore's or `browse`'s pre-flight left out, removed after the
pre-flight, before the restore reads it (as during `--wait`): it isn't read
from a chunk that wasn't retrieved or priced. It fails, and the restore says to
run it again, which checks the file's chunk, prices its read and requests any
retrieval it needs first
([#2512](https://github.com/scttfrdmn/cargoship/issues/2512)).

### Stopping a restore

Ctrl-C (`SIGINT`) or `SIGTERM` stops a restore or a download, which exits
`130` or `143`, since v0.55.0
([#2619](https://github.com/scttfrdmn/cargoship/issues/2619)). The files it
finished are kept. Each file is written to a temporary file,
`.cargoship-restore-<hex>.tmp`, beside where it goes, and the temporary files
of the files it was still writing are removed. The error says how to finish:
run the same command again with `--skip-existing`, which keeps the files
already restored. With `--overwrite` or `--skip-existing` already given, run the
same command again. A second signal ends the command at once. It exits `130`
or `143` only when the signal stopped every file that failed. A file counts as
stopped by the signal only if its download was cut short: the signal came
before the file's data arrived in full, and its download ended cancelled, with
the connection closed or reset under it, or short of its length. Anything
else, including a timeout or a corrupt stored object, is reported as the
file's own failure, whenever it happens:
- a checksum or size that doesn't match the manifest, or data that doesn't
  decode, such as a corrupt zstd frame or a bad tar header, for data that
  arrived in full, even while the rest of the chunk holding it was still
  downloading;
- a timeout, of the request or of its data, or a failure to connect;
- a refusal of its path, of what is at its name, or of how its data is stored;
- an error S3 answered with, such as `AccessDenied`, `NoSuchKey` or
  `InvalidObjectState`.

A restore with such a failure keeps exit `1` and its error, and so does one
whose read the signal stopped when its manifest or its data's storage is then
refused. A warning says the signal came and counts any files it stopped.
Before v0.55.0
the signal killed the command, and the file it was writing was left as a
temporary file, whole or part-written, which nothing removed and a later
`upload` or `sync` of the directory stored.

Since v0.55.0 these other commands stop this way, with the same exit codes
([#2661](https://github.com/scttfrdmn/cargoship/issues/2661)):
- `browse`, once its files are chosen. Until then, in the terminal UI, Ctrl-C
  quits it without restoring. To finish, run the same `browse` command again
  and select the files again, with `--skip-existing` unless it had
  `--overwrite` or `--skip-existing`.
- `restore jobs download`. A stopped download sets its job back to `ready`,
  so the retrieval already paid for isn't lost. Before, the job was left
  `downloading`, which its next download refused. To finish, run the same
  command again, with `--skip-existing` unless the job or the command already
  applies `--overwrite` or `--skip-existing`. A download that the signal
  stopped some files of, while others failed on their own, exits `1` and also
  leaves its job `ready`: the same command again reads the files the signal
  stopped, and tries the others again.
- The archive shell's `get`. A signal during a `get` stops it, removes its
  temporary file, and ends the shell, which exits as the `get` did: `130` or
  `143` when the signal stopped it, `1` when it failed on its own, `0` when it
  had finished. Open the shell again and run the same `get`.
- The archive shell's `cat` and `head`, as they read the file or print it.
  The shell ends as it does for a `get`, and the `cargoship-cat-*` or
  `cargoship-head-*` directory the file was read into is removed. Before, the
  signal killed the shell and left that directory, in the system's temporary
  directory, with the file in it.

A restore or download names on stderr the temporary files already in the
directories it writes to, as such a run left them, and leaves them as they
are, since a restore running there now may be writing one:
`⚠️  1 temporary file(s) of a restore or download are already in the directories this one writes to: "…/.cargoship-restore-….tmp". …`.
It names up to five and counts the rest. It leaves out any name the upload
holds a file under: before v0.55.0 a `sync` could store such a file, and a
restore of that upload writes it back. Unless one is a file of yours, delete
them once no restore or download into that directory is running.

### File permissions

A restored file gets the permission bits it was archived with, so a `0600` key
comes back `0600` and a `0755` script stays executable. A file archived as
`0000` comes back `0000` (since v0.48.0; before, it came back `0644`). Setuid,
setgid and sticky bits are never restored. A file stored as its own object (the
direct-upload layout) has its mode in the manifest since v0.47.0. One uploaded
earlier has no recorded mode: it keeps the mode of the file it replaces under
`--overwrite`, and is otherwise created `0644`. A file `balance --execute`
moved before v0.52.0 comes back `0644`, because balance wrote it into its new
chunk with that mode
([#1954](https://github.com/scttfrdmn/cargoship/issues/1954)): set its mode
again after the restore. Since v0.52.0 a file balance moves keeps the mode,
owner and group its source chunk recorded, so one an earlier balance already
moved keeps `0644`. [Recovery](/reference/recovery#files-a-balance-moved-restore-as-0644)
says how to find those files, and where a versioned bucket still holds their
original modes. While a file is
being written it is a `0600` temporary file in the same directory, so it is
never readable by others before its final mode is set.

Windows has no Unix permission bits, so an upload made on Windows records
`0644` for a writable file and `0444` for a read-only one (since v0.51.0). An
earlier upload from Windows recorded `0666` for every writable file, so its files
restore world-writable on Unix; `chmod` them after restoring.

```bash
# Recreate the directory structure (default)
cargoship restore s3://my-bucket/.../20260721-a1b2c3d4e5f60718 ./out --file data/train.csv

# Drop the file straight into ./out as train.csv
cargoship restore s3://my-bucket/.../20260721-a1b2c3d4e5f60718 ./out --file data/train.csv --flatten
```

## Glacier & Deep Archive {#glacier}

When the chunks you want live in Glacier Flexible Retrieval or Deep Archive, they
must be **thawed** before download. `cargoship restore` requests that retrieval
for you and reports the estimated cost:

- `--tier` — retrieval speed, in upper or lower case. From GLACIER: `expedited`
  (1–5 min), `standard` (3–5 h, the default), `bulk` (5–12 h). From DEEP_ARCHIVE:
  `standard` (within about 12 h) or `bulk` (within about 48 h). Faster tiers cost
  more. S3 has no expedited retrieval from DEEP_ARCHIVE, so `--tier expedited` is
  refused before anything is requested when a chunk to restore is in DEEP_ARCHIVE.
- `--wait` — block until the thaw finishes, then download automatically.
- `--restore-days` — how many days to keep the restored copy available (default 7;
  1 or more).
- `--max-restore-cost` — abort if the estimated retrieval cost exceeds this USD limit.
  Leave it out for no cap; a value must be more than 0, and finite. To see the cost
  and request nothing, use `--dry-run`. Before v0.52.0, `0` or a
  negative value turned the cap off without a word, and `--restore-days 0` or less
  kept the copy for the default 7 days; each is now a usage error (exit `2`).
  The check runs before any retrieval is requested, so an aborted restore costs nothing.
  It compares the **net** retrieval cost, after your
  [contract pricing](/guides/cost/pricing#contract-pricing).
- `--dry-run` — show the size and estimated cost without requesting a retrieval or
  restoring anything. It writes nothing at the destination, so it doesn't probe
  it, but it says whether the restore would be refused there, or may be
  (see [Refused before any retrieval](#refused-before-any-retrieval)).

A chunk in INTELLIGENT_TIERING that S3 has moved to one of its opt-in archive
tiers needs the same retrieval (since v0.51.0; before, restore requested none and
the download failed). The Archive Access tier is retrieved like GLACIER and the
Deep Archive Access tier like DEEP_ARCHIVE, so `--tier expedited` is refused for
the latter. The restored object moves back to the Frequent Access tier instead of
being a copy that expires, so `--restore-days` doesn't apply to it.

S3 bills no retrieval for INTELLIGENT_TIERING, a restore from its archive tiers
included, at any `--tier`. The AWS Price List lists no Intelligent-Tiering
retrieval, restore or request fee (checked on 2026-12-04). So the estimate counts
these chunks at $0 and says why, both in the dry-run summary and on stderr:

```
   Retrieval cost:    $0.0000 USD (Standard tier)
                      INTELLIGENT_TIERING retrieval: no fee, verified 2026-12-04
```

`--json` adds `"retrieval_no_fee": {"INTELLIGENT_TIERING": "2026-12-04"}`. When
other chunks put the restore over `--max-restore-cost`, the refusal says the
INTELLIGENT_TIERING ones were counted at $0.

```bash
cargoship restore s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./out \
  --dvc-stage train --tier standard --wait --max-restore-cost 5.00
```

Always check the price first with `--dry-run` on archived data — bulk is the
cheapest tier, expedited the most expensive:

```bash
cargoship restore s3://my-bucket/.../20260721-a1b2c3d4e5f60718 ./out --all --dry-run
```

For a small upload whose one chunk is in DEEP_ARCHIVE, the dry run prints:

```
🧊 1 chunk(s) are archived and need a retrieval request (none sent) — ready about 9–12 hours after one is sent
💰 Estimated retrieval cost: $0.0007 USD (0.03 GB at Standard tier)
   including $0.0001 for 1 restore request(s)

📊 Dry-run summary:
   Chunks:            1
   Data (compressed): 31 MB
   Retrieval cost:    $0.0007 USD (Standard tier)
   Data transfer out: $0.0027 USD
                      if the data leaves AWS for the internet; to EC2 in us-east-1 it transfers nothing billable
   Not checked:       whether the destination ignores case or Unicode normalization, or, on Windows, makes 8.3 short names
                      or can be created when it isn't there, or written in;
                      the restore probes it with files before it requests a retrieval or writes anything
```

**Retrieval** is everything S3 bills to get the data back, apart from data
transfer:
- for each chunk in GLACIER or DEEP_ARCHIVE, a restore request (per 1,000:
  GLACIER $10 expedited, $0.05 standard, free bulk; DEEP_ARCHIVE $0.10 standard,
  $0.025 bulk) and the per-GB retrieval fee of its tier;
- for each chunk in GLACIER_IR, STANDARD_IA or ONEZONE_IA, which is read
  without a restore, the per-GB retrieval fee S3 bills on every read ($0.03 per
  GB for GLACIER_IR, $0.01 for the IA classes).

On many small chunks the requests can cost far more than the gigabytes: 1,000
GLACIER chunks of 10 MiB at `expedited` cost $10.29, $10 of it requests. The
prices are CargoShip's built-in table (said on stderr), net of your
[contract pricing](/guides/cost/pricing#contract-pricing): a `retrieval_per_gb`
override replaces the per-GB fee, a discount on `retrieval` comes off both, and
either shows as `net (list $…, savings $…)`.

**Data transfer out** is what downloading the restored data to a machine outside
AWS costs. It assumes the data leaves AWS for the internet; a restore run on EC2
in the bucket's region transfers nothing billable, so ignore the line there. The
price is AWS's internet egress, live from the Price List when the credentials
allow `pricing:GetProducts` (else the built-in table, said on stderr), at its first
tier: it errs high, never low. With an
[egress waiver](/guides/cost/pricing#egress-waiver-gdew) configured, the line
reads:

```
   Data transfer out: $0.0000 USD net (list $0.0027, savings $0.0027), waived under GDEW (applied at the payer account; credit expected next month)
```

`--max-restore-cost` caps the retrieval only, not the data transfer. With
`--json`, the dry run gives `retrieval_cost_usd` (net), `retrieval_cost_list_net`,
`egress_cost_usd` (net) and `egress` (`size_gb`, `list_cost`, `net_cost`,
`savings`, `list_price_per_gb`, `price_source`, `discounts_applied`, `waiver`,
`waiver_percent`, `assumes`); a finished restore's JSON gains `egress_cost_usd`.
Where each price comes from is on [How CargoShip prices](/guides/cost/pricing). Nothing records restore costs in
the budget ledger: budgets count uploads.

::: warning Retrieval costs real money
Glacier and Deep Archive charge a restore request per chunk and per-GB
retrieval fees on top of storage, and `expedited` is billed at a premium.
Glacier Instant Retrieval and the IA classes charge per GB read. Use `--dry-run` to see the estimate and
`--max-restore-cost` as a hard ceiling so a large accidental restore can't run up
the bill.
:::

### Refused before any retrieval

A restore is refused as a whole, before anything is written, when:
- two files would restore to one path at the destination. This covers names
  that differ only in case or Unicode normalization on a destination that
  ignores them, `--flatten`'s basenames, and Windows' 8.3 short names and
  trailing dots;
- a file would restore at a path that other files of the restore go under,
  such as `d` beside `d/x.txt`, as on a destination that ignores case `D`
  beside `d/x.txt` would. No scan finds both, but a dataset can hold them, and
  `verify` reports it ([#2195](https://github.com/scttfrdmn/cargoship/issues/2195)).
  Before v0.53.0 the restore wrote one, and failed the other partway, after
  downloading its chunk ([#2235](https://github.com/scttfrdmn/cargoship/issues/2235));
- an older version's name is one the destination can't tell apart from a newer
  version's file, without `--newest-name-wins`;
- files are already at the destination, without `--overwrite` or
  `--skip-existing`.

Since v0.52.0 a restore or `browse` from Glacier, Deep Archive or
INTELLIGENT_TIERING's archive tiers makes these checks before it requests any
retrieval, waits on one, or saves a job. It is refused with the same error,
which adds that no retrieval was requested
([#2128](https://github.com/scttfrdmn/cargoship/issues/2128)). Before, it
requested the retrieval, and paid for it (INTELLIGENT_TIERING bills none), and
was refused only when the files were downloaded, hours later. The checks look
at the destination the way the restore does: they create the directory if it
isn't there, and write and remove a few probe files. The probes find out
whether it ignores case or normalization and, on Windows, when two of the files
could share an 8.3 short name, whether it makes short names (see
[Windows 8.3 short names](#windows-8-3-short-names)). They remove a directory
they created only while it is still that directory, and empty. A restore whose
chunks can all be read now makes the same checks when it starts. A probe file
that can't be removed is left there. That happens under a macOS ACL that allows
making a file but not removing one, and in a Linux directory with the
append-only attribute (`chattr +a`), which stops root too. Since v0.54.0 the
restore names such a file on stderr, with why
([#2490](https://github.com/scttfrdmn/cargoship/issues/2490)). The same ACL or
attribute usually keeps you from deleting it too, until it is lifted. Before,
the file was left without a word. A DVC export that probes its output directory
does the same.

Since v0.54.0 such a restore, and `restore jobs check` before it requests a
retrieval again, also checks that it can write its files at the destination
([#2459](https://github.com/scttfrdmn/cargoship/issues/2459)). It tries each
directory it writes files in the way the restore writes them: it creates and
removes a file there named like a restore's temporary file. Where it would
make a directory first, it makes that directory and removes it. So a
directory's ACL is honoured, on Windows too, not only its mode bits. A
destination that is there and that you can't write to is refused with
`write in destination directory …: permission denied` (or
`read-only file system` on a read-only volume), and a directory it can't
make there with `create destination directory: mkdir …`, each saying that no
retrieval was requested. The restore opens each directory under the
destination it writes through for reading, so one you can write to but not
read (mode `0333`) is refused too. Before, the retrieval was requested and paid
for, a job saved, and its download failed every file. Files written only
in a directory under the destination that can be written to aren't refused,
nor are those `--skip-existing` keeps. A directory the check made and couldn't
remove, as under an ACL that allows making a directory but not removing one,
is named in the refusal. Where the restore isn't refused, it is named on stderr
instead ([#2490](https://github.com/scttfrdmn/cargoship/issues/2490)): the restore
makes it too, but `restore jobs check` and a Glacier restore without `--wait` don't
restore. A restore whose chunks can all be read makes no such
check: it pays for nothing first, and fails each file it can't write. Where
it can't remove that file's temporary file either, as under an ACL that
allows making a file but not removing one, or the append-only attribute on
Linux, the file's failure names it, since v0.54.0:
`its temporary file "…/.cargoship-restore-….tmp", holding the bytes written for it (not a restored copy), is left there, as it couldn't be removed (…)`
([#2533](https://github.com/scttfrdmn/cargoship/issues/2533)). A file that
fails its checksum names it the same way. One that held a chunk member the
restore read only to match a duplicate against, which no file's failure is
about, is named on stderr, and the chunk's other files are still restored:
`⚠️  Couldn't remove "…/.cargoship-restore-….tmp", a temporary file holding a chunk member the restore read to match a duplicate, so it is left there (…)`.
Before, each was left with the bytes in it, and nothing said so.
Since v0.55.0 an `upload` or `sync` of the directory doesn't back up a file
left there with such a name, and names it on stderr
([#2660](https://github.com/scttfrdmn/cargoship/issues/2660)); before, it
stored it as a source file. See
[A stopped restore's temporary files](/intro/data-safety#a-stopped-restore-s-temporary-files).

`--dry-run` writes nothing at the destination, so it doesn't probe it. Since
v0.54.0 it makes these checks for each answer the probes could give, and only
reads what is at the destination
([#2146](https://github.com/scttfrdmn/cargoship/issues/2146)):
- a refusal made whatever they answer is said on stderr as
  `⚠️  Would refuse: …`, and with `--json` as `would_refuse`. Files already at
  the destination under the default policy are one, and so are two `--flatten`
  basenames that are the same;
- a refusal made for some answers only is said on stderr as
  `⚠️  May refuse, if the destination ignores case: …`, or whichever answers
  it is made for. Two names that differ only in case are one. `--json` gives
  it in `may_refuse`, a list of objects, each with the answers as `if` and
  the reason as `reason`, and leaves it out of `would_refuse`. The restore is
  refused for the first whose answers hold, and for none when none do.

A destination that isn't there yet is neither made nor probed: the restore
creates it empty, so no file is already there. One the restore can't create
is a refusal made whatever the probes answer, with the restore's reason,
`create destination directory: mkdir …`. That covers a destination on a
read-only volume, in a directory that can't be searched, that is a file or a
symlink to nothing, or that is under either. A read-only mount of a writable
volume (a `:ro` bind mount or volume, a Kubernetes `readOnly` volume) is a
read-only volume too. On Linux, one in a directory you
can't write to is one too: the dry run asks the kernel's own check of what
`mkdir` may do (`faccessat2`) rather than creating anything.

Elsewhere the check the dry run can make there may be stricter than the
restore's: on macOS, and on Linux without `faccessat2` (kernels before 5.8,
such as RHEL 8's and Amazon Linux 2's, or a container whose seccomp profile
refuses it). There, one in a directory you can't write to is
`⚠️  May refuse, if no ACL or privilege lets the restore create the destination there: …`.
On macOS an ACL can allow adding a subdirectory but not a file, and the
restore then creates the destination. A read-only volume is found either way.
When the restore may create it, what it does next is said too:
- if it would refuse the files whatever the probes answer, the dry run says
  `⚠️  Would refuse: …` with that reason;
- if it may refuse them for some answers, the next line says
  `⚠️  Otherwise, may refuse, if the destination ignores case: …`, and
  `may_refuse` lists both.

For a restore that requests a retrieval, the dry run asks the same check of
each directory there that the restore writes files in, or makes one in. It
also checks that you can read each of those directories, and each one on the
way to them from the destination, because the restore opens them for
reading. On Linux with `faccessat2`, on a writable volume, one you can't
write to, or can't read, is
`⚠️  Would refuse: write in destination directory …: permission denied`.
Elsewhere it is
`⚠️  May refuse, if no ACL or privilege lets the restore write files there: …`,
or `… create directories there: …`. On a read-only volume nothing lets the
restore write, so it is `⚠️  Would refuse: …` everywhere, on macOS and
without `faccessat2` too: with `read-only file system`, or with
`permission denied` for a directory you can't read or search, as the
restore gives it. That refusal comes after any other the dry run finds, as
the restore checks it last.

On Windows the dry run doesn't check whether a destination can be created,
or written in, and `Not checked` says so. The reason given for a refusal made whatever the
probes answer is the one the restore gives on a destination that ignores
neither case nor normalization. Elsewhere the restore may name another
reason first. The summary still ends with `Not checked`, for what the
probes would find out, and the restore makes all these checks itself before it
requests anything. Before v0.54.0 the dry run made none of them, and
`would_refuse` gave only the refusal of copies a `--keep-copy` must choose
between.

A job a restore saves (without `--wait`) records its `--overwrite` or
`--skip-existing`, and `restore jobs download` applies it, so you don't pass
the flag again. The download says so when it applies it. A download that
passes either flag replaces the job's. The download makes the checks again,
against the destination as it is then. A job saved before v0.52.0 records
neither, so its download refuses files already there unless you pass one, as
before.

The job's flag applies only to the job's own directory, the one its restore
named and checked. A download with `--output` naming another directory applies
only its own flags there, so it refuses files already there unless you pass
`--overwrite` or `--skip-existing` to it. The job then names that directory,
and no longer records the restore's flag.

`restore jobs check` requests a job's retrieval again when a chunk's restored
copy has expired, which is billed again. Since v0.52.0 it first makes these
checks, with the settings saved with the job, as its download would. When the
download would be refused, it requests nothing, says why, and exits `1`.

A refusal a flag lifts leaves the job pending. Check it again once the
destination allows it, or give the check the flag the refusal names:
`--overwrite`, `--skip-existing`, `--newest-name-wins` or `--keep-copy`, as in
`cargoship restore jobs check <job-id> --overwrite`. The check records the
flag with the job, as the restore records its own, makes the checks with it,
and requests the retrieval again, and the job's download then applies it.
These flags need the ID of a pending job. A job a v0.51.1 restore saved into a
directory that already held some of its files, whose restored copies expired,
is finished this way. A job saved before v0.43.0 with a relative output
directory can't be checked with them: its download names a directory with
`--output`, and applies only its own `--overwrite` or `--skip-existing` there.
A check of a ready job is told to give the flags to its download, and one of a
finished job to run the restore again.

No flag lifts two of the job's files restoring to one path at its destination,
or a selection that names no file of its manifest (a content hash, DVC stage
or commit it doesn't hold). The check requests nothing for such a job, and
marks it failed, as its download would, so `restore jobs clean` removes it.
For two files at one path, run the restore again, to separate directories or
without `--flatten`.

Whether the destination ignores case or Unicode normalization, or makes 8.3
short names, is found by writing a probe file there. When that fails, as on a
destination that is briefly full or read-only, the restore assumes the
platform's usual answer: macOS and Windows filesystems ignore case, and a
Windows volume makes short names. Two files at one path only by such an
answer don't fail the job, nor, under `--newest-name-wins`, does an older name
that such an answer alone would leave out
([#3185](https://github.com/scttfrdmn/cargoship/issues/3185)). The check leaves
it pending and names the probe's error, so you can check it again once the
destination can be written, or run the restore again to another destination.
A download refused the same way leaves a ready job ready, names the probe's
error, and says to download it again once the destination can be written, or
to another destination with `--output`. Its retrieval is paid for, and the
restored copies expire, so it isn't thrown away. Some probes fail on a
destination however often they are made, such as the short-name probe on some
network shares, so another destination is the way on.

### Chunks whose reads would be refused {#refused-chunks}

A restore refuses to read data that a manifest it doesn't trust decides, such
as a plaintext manifest over KMS-encrypted data (see
[Integrity](#integrity-verified-as-it-restores)). Since v0.54.0, from Glacier,
Deep Archive or INTELLIGENT_TIERING's archive tiers, a restore or `browse`
makes that check for each archived chunk before it requests anything. It uses
how the chunk's HEAD says S3 stored it, and the same check the read makes
([#2148](https://github.com/scttfrdmn/cargoship/issues/2148)). It makes the
same check for each chunk in GLACIER_IR, STANDARD_IA or ONEZONE_IA, which S3
bills for each GB read, before it reads anything
([#2458](https://github.com/scttfrdmn/cargoship/issues/2458)). A chunk whose
read would be refused isn't retrieved, waited for, read, priced, or counted
against `--max-restore-cost`. The restore names it:

```
⚠️  1 object(s) aren't retrieved or read, as a read of each would be refused, so nothing is paid or waited for them and their files fail (#2148, #2458):
     archives/uploads/20261203-9f3a6c2e1b0d4f57/shard-0/chunk-0.tar.zst
   upload 20261203-9f3a6c2e1b0d4f57's data is stored with SSE-KMS under … it is not trusted
   💡 if you know the manifest is genuine (…), pass --trust-plaintext-manifest
```

Before, the restore requested the retrieval of such a chunk, paid for it
(INTELLIGENT_TIERING bills none), and waited hours or saved a job. Then it
refused every file in the chunk. A chunk in GLACIER_IR or an IA class was
priced and counted against the cap, and a GET was sent for it, which S3 may
bill as a read, before the restore refused its files.

The restore still restores the files it can read, and fails the files of the
refused chunks with the refusal. It exits `1` with `restore refused: …`, and
the error says how many files whose reads weren't refused it restored. When nothing
else is left to retrieve, that happens at once.

A chain of versions is judged as a whole, as a read judges it. When one
version of the chain is refused, so is every chunk under a KMS key, whichever
version it belongs to. Only the chunks outside KMS are read, since how such a
chunk is stored shows nothing about the manifest.

A `--dry-run` says which chunks it `wouldn't` retrieve. With `--json`, it
lists each under `refused_chunks`, with its `key` and `reason`, and leaves them
out of `chunks`, `bytes` and the cost. The list is `[]` when there are none.
Since v0.55.0 a dry run that lists any exits `1`, as the restore does, with
the refusal as `read_refused`
([#2617](https://github.com/scttfrdmn/cargoship/issues/2617)).
With `--trust-plaintext-manifest`, or `--trust-manifest-key` with each key the
refusal names (both keys, for a change of key), the chunk is trusted, so it is
retrieved and read as before.

A restore that saves a job records the refused chunks in the job, and its
`--json` status gives `chunks_refused`. It also records the storage class of
each chunk it priced, and its `--max-restore-cost`. The job's download checks
each chunk it reads by its HEAD before any GET, so the files of a refused
chunk fail with the same refusal, not as objects S3 can't serve yet. A chunk
moved into GLACIER_IR or an IA class since the restore, as by a lifecycle
rule, is judged by its class now.

A chunk that S3 bills each GB read of, whose read the restore didn't price,
is one it left out, or one whose class S3 billed less to read, or nothing,
when it ran, such as STANDARD_IA then and GLACIER_IR now. When the restore
had a `--max-restore-cost`, the download doesn't read such a chunk, as the
read would spend past the cap. Its files fail, and the download names it.
When the restore had no cap, the download reads it, and says what S3 bills
for the reads
([#2458](https://github.com/scttfrdmn/cargoship/issues/2458)).

When the download can't HEAD a chunk, it doesn't read it, so nothing is
read that wasn't checked. It names the chunk, and says which of them the
restore left out as refused. When those chunks' files are the only ones
that failed, the job stays `ready`, and the download says how to retry:
with `--skip-existing` once files are already there. A chunk whose HEAD
finds it missing, at its key and every other place it may be, is named as
missing, since retrying won't restore its files. A missing chunk, or any
other failure but the one described next, marks the job failed.

Under `--skip-existing`, the download doesn't check the chunks that only the
files it keeps need. A kept file deleted while the download checks the
chunks it reads isn't restored from its chunk, since the chunk may not have
been checked. It fails, and the download says why. When such files, and
those of chunks it couldn't HEAD, are the only ones that failed, the job
stays `ready`. Run again, the download checks the file's chunk. It then
reads the chunk, or withholds the read, as described above for a chunk
whose read the restore didn't price. A kept file replaced by anything but a
regular file, or one under a directory that has since become a symlink or a
file, or lost its search permission, fails with that reason, as any such file
does, and marks the job failed
([#2475](https://github.com/scttfrdmn/cargoship/issues/2475),
[#2482](https://github.com/scttfrdmn/cargoship/issues/2482)).

The download's refusal says to pass the flag to `cargoship restore`, run
again, and not to the download. A download given one of the flags still
doesn't read an archived chunk the restore left out, since it wasn't
retrieved. Under a cap, it doesn't read a GLACIER_IR or IA one either, since
it wasn't priced. It says so, fails their files, and marks the job failed.

The restore run again with the flag prices them and applies
`--max-restore-cost`. If nothing it needs is archived, it restores them at
once and saves no job, and the first job stays `ready`, with nothing left to
download. That holds only while the copies the first job's retrievals made
are still readable. Otherwise, or when the chunks it left out are archived,
it requests their retrieval and saves a new job, whose download then restores
them. Download that one, since the first stays `ready` beside it.

A job saved before v0.54.0 records none of this, since its restore retrieved
and priced every chunk. Its download reads them as before. Don't let a
cargoship older than v0.54.0 touch a job a v0.54.0 restore saved. It drops
the refused chunks and classes when it saves the job, and a download given
a flag then reads the refused chunks unpriced.

## Deferred restore jobs

Without `--wait`, a Glacier restore doesn't block for hours. Instead it requests
the thaw, saves a **job** under `$XDG_DATA_HOME/cargoship/restore-jobs/` (falling
back to `~/.cargoship/restore-jobs/`), and prints a job ID. You come back later
to finish the download:

```bash
# Kick off the thaw and walk away
cargoship restore s3://my-bucket/.../20260721-a1b2c3d4e5f60718 ./out --dvc-stage train

# List saved jobs and their status
cargoship restore jobs list

# Poll S3; mark jobs 'ready' once all chunks are accessible
cargoship restore jobs check

# Download a job once it's ready
cargoship restore jobs download JOB_ID

# Tidy up completed/failed jobs (default: older than 24h)
cargoship restore jobs clean --older-than 72h
```

Since v0.57.0 each save writes the job to a temp file, syncs it and renames it
into place, so a crash or a power loss leaves the job as it was or as saved
([#3006](https://github.com/scttfrdmn/cargoship/issues/3006)). On Windows, where
that rename is refused while another process has the job file open, a save
waits for it to close, for up to 2 seconds. A release before that wrote the job
file in place, which could tear it, and then `restore jobs list`, `check` and
`clean` left the job out without a word, with exit 0. Now each names a job file
it can't read and its path, does what it does for the other jobs, and exits 1:
`list` lists it as `unreadable`, `check` counts it as a check that failed, and
`clean` leaves it. What to do depends on why:

- **The file isn't a whole job** (the error says so, with its size and the time
  it was last written): a save a crash cut short tore it. The restore that saved
  the job printed `Restore job saved: ID`, and the file's start may still show
  its `s3_url`. The Glacier retrieval such a job tracks may have been requested,
  and billed. Run that restore again, which saves a new job and requests the
  retrieval only of the objects S3 has neither restored nor under way, then
  remove the file.
- **The file can't be read** (the error is the system's, such as `permission
  denied`): don't remove it, as it may be a valid pending job's. A restore run as
  another user, as with `sudo`, saves its job readable by that user alone (mode
  0600). Read its jobs as that user, or make the file yours.

`restore jobs check` accepts an optional job ID to poll just one job. It exits 0
when every job it checked is ready (or none is pending), 75 while a job still
waits on its retrieval, as `restore` exits, and 1 when a job couldn't be checked
or read, or its download would be refused (see
[Refused before any retrieval](#refused-before-any-retrieval)).
Before v0.51.0 it exited 0 in every case.
`restore jobs download` takes `--output` to restore somewhere other than the
directory saved with the job (needed when the job was saved with a relative path
and you run it from another directory), and `--overwrite` / `--skip-existing`,
which replace the restore's, saved with the job since v0.52.0. The restore's
applies only to the job's own directory, not to another one `--output` names.
It has no `--cache-gb`, nor has `restore` (since v0.58.0; deprecated, with no
effect, since v0.52.0): a restore keeps no chunk in memory once its files are
written, where before v0.52.0 it kept every chunk it read, up to 10 GB by default. A download refused because files exist leaves
the job in place, so you can run it again with one of those flags. A job saved by
`restore --allow-relocated` downloads the copied or moved upload the same way.
Before v0.52.0 the job didn't record the flag, so its download was refused, with
a hint to use `--allow-relocated`, which `restore jobs download` didn't have, and
the job was marked failed. Such a job is now refused and left ready; run
`restore jobs download JOB_ID --allow-relocated`. Since v0.53.0 a job saved by
`restore --trust-plaintext-manifest` records that flag too, and its download
reads the plaintext manifest the restore was told to trust
([#2214](https://github.com/scttfrdmn/cargoship/issues/2214)). A job saved
before then doesn't record it. Its download refuses the manifest again and
leaves the job ready, so pass `--trust-plaintext-manifest` to the download. See the
[command reference](/reference/commands/inspect) for the complete `restore jobs`
flags.


A restore that has to wait like this exits **`75`**, not `0`: the retrieval is
requested but nothing is restored yet, so a script can tell "restored" from
"come back later". `browse` does the same without `--wait`, and so does
`restore jobs download` on a job that is still pending. With `--json`, the
restore prints a status object instead of the restore statistics:

```json
{"status":"pending","job_id":"20260721-a1b2c3d4e5f60718-...","chunks_pending":4,"chunks_requested":4,"tier":"standard","retrieval_cost_usd":0.62}
```

If the job can't be saved, the restore exits `1` (the object carries an `error`
field): the retrieval was requested, but nothing records the restore, so run it
again once the chunks are accessible. See [Exit codes](/reference/exit-codes).

::: warning Changed in v0.44.0
Earlier versions exited `0` here, so `cargoship restore ... && rm -rf ./local`
deleted the local copy with nothing restored
([#979](https://github.com/scttfrdmn/cargoship/issues/979)).
:::

## Memory and concurrency {#memory}

A restore works on up to 16 chunks or frames at once. `download --workers` sets
that number for `download`; `restore`, `browse` and `restore jobs download` have
no flag for it. Since v0.52.0, the bytes those 16 read and decode into are
capped at 256 MiB in all, so a restore fits on a small host
([#2024](https://github.com/scttfrdmn/cargoship/issues/2024)):

- **A chunk read whole** counts its size. A chunk that would take the restore
  past the cap streams instead, as a chunk over 64 MiB always has.
- **A frame** counts its compressed and its decoded bytes, and is decoded into
  one buffer of its size. A frame can't stream, because its checksum is checked
  before it is decoded, so it waits for room.
- **A whole chunk, from an endpoint that ignores Range,** counts its size and
  room to decode its largest frame. Some S3-compatible endpoints answer a frame's
  request with the whole chunk. The restore keeps it for the chunk's other
  frames until they are done, so the chunk is downloaded once, and it counts
  against the cap all that time. Two such chunks that don't fit together are
  restored one after the other.
- **A frame larger than the cap** is restored on its own. Only frames of more
  than about 128 MiB can be, so only uploads with an `upload --frame-size` over
  128 MiB have them. The manifest records a frame's size, so its decode buffer
  starts at 64 MiB and grows as it decodes, rather than trusting a size that
  large at once. While it decodes, the restore can hold several times the
  frame's size.

So for framed chunks the cap, not the 16, sets how many frames are restored at
once. With the default 16 MiB frames of data that doesn't compress, such as
photos or video, each frame takes just over 32 MiB, so about 7 are restored at
once. Data that compresses takes less per frame, so more are restored at once.

The cap isn't a setting: it is fixed at 256 MiB. What you can change:

- **The frame size, at upload.** `upload --frame-size` sets it (16 MiB by
  default), for that upload's chunks; uploads already stored keep theirs.
  Smaller frames take less of the cap each, so more are restored at once. A file
  restores from its frames only when one frame holds all of it, though; a file
  that spans frames, as a larger one does and a smaller one can, restores from
  its whole chunk, so frames smaller than your typical file send more files
  down that path.
- **`download --workers`**, which lowers the number of chunks and frames at once.
  Raising it doesn't restore more frames at once than the cap allows.

The cap covers the bytes the restore reads and decodes into, except while a
frame larger than the cap decodes, as above. It doesn't cover
the zstd decoder's own buffers, the S3 SDK's, or memory the Go runtime hasn't
reclaimed yet, so a restore's heap runs somewhat above 256 MiB. In tests at 16
at once, it peaked under 400 MiB above where it started.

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
