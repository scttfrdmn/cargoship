# Tier-aware storage

Tier-aware storage lets CargoShip assign an S3 storage class per chunk based on
how recently the files in it were accessed, instead of writing everything to one
class. Cold data lands in cheaper, slower tiers (GLACIER, DEEP_ARCHIVE) while hot
data stays instantly readable — cutting storage cost on archives that are rarely
touched.

The class applies to every object the upload writes. A chunked upload picks one
class per chunk; a [direct-mode](/guides/uploading) upload, which stores each
file as its own object, picks one class per file from that file's own access
time.

Enable it with `--auto-tier` on `cargoship upload` and choose a strategy. (`sync`
and `ghostship run` don't support `--auto-tier`.)

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --auto-tier --tier-strategy tier-aware --tier-max GLACIER
```

## Strategies

`--tier-strategy` controls how files are grouped into chunks before a class is
assigned (it requires `--auto-tier`):

| Strategy | Behavior | Use when |
|----------|----------|----------|
| `youngest-file` (default) | Conservative — a chunk takes the class implied by its *youngest* file, so nothing is tiered colder than any recent file it contains | You want savings without risking that a recently touched file lands in Glacier |
| `tier-aware` | Groups files by tier *before* chunking, so cold files cluster into cold chunks for the best savings | You have a clear hot/cold split and want maximum cost reduction |

## Age thresholds

The tier a file maps to is decided by how many days since it was last accessed.
With the defaults:

| Days since last access | Class |
|---|---|
| under 30 (`--tier-hot-days`) | `STANDARD` |
| 30 to under 90 | `STANDARD_IA` |
| 90 (`--tier-cold-days`) to under 180 | `GLACIER` |
| 180 (`--tier-archive-days`) or more | `DEEP_ARCHIVE` |

Each threshold is 0 or more; a negative one is refused (since v0.52.0). Their
order isn't checked, so two equal thresholds leave the class between them out.

The age is the file's **access time** (atime), or its modification time when the
filesystem reports no access time. Access times are unreliable on many systems: a
filesystem mounted `noatime` never updates them and `relatime` updates them only
occasionally, and backup or indexing tools that read files may refresh them. Check
how your source is mounted before you trust the result: a file that was read
yesterday can still look a year old and go to DEEP_ARCHIVE.

### CargoShip's own reads

CargoShip tiers a file from its access time as it was before CargoShip read the
file. The automatic shard count (no `--shard-count`) reads a sample of files
before the scan, and those files are tiered from the access times taken before
that read.

On Linux, CargoShip opens source files with `O_NOATIME`, so its reads leave
their access times alone, and a later upload of the same tree sees the times
your users left. Linux allows the flag only on a file the process owns, or with
`CAP_FOWNER` (root has it). For any other file, and on macOS and Windows, which
have no such flag, reading a file to upload it can update its access time:
Linux under `relatime` does when the access time is older than the modification
time or more than a day old, and macOS does when it is older than the
modification time (and always for a large file CargoShip memory-maps). A later
`--auto-tier` upload of the same tree then sees the file as just accessed and
stores it warmer. `--git-metadata` runs `git`, which reads the repository
without the flag. [Magika](/guides/features/magika)
runs in its own process and reads files without the flag.

A resumed `tier-aware` upload groups each file the interrupted run stored in the
class S3 lists it in, so it finds the stored chunks again and skips them. Since
v0.52.0, a resumed `--auto-tier` upload tiers each file the interrupted run
scanned but didn't store from the access time that run tiered it by, which its
local resume state records, not from its access time now. So a read of the
source between the two runs (the interrupted run's own, Spotlight's indexer, a
backup tool or an antivirus scan) no longer sends cold files to STANDARD
([#1825](https://github.com/scttfrdmn/cargoship/issues/1825)). The record
applies only to the file it was made of: the same size, modification time (to
the nanosecond) and identity as the interrupted run read. The identity is:

- on Windows, the volume serial number and file ID;
- on Linux ext4, xfs, btrfs and tmpfs, the device and inode number and the
  file's birth time;
- on an SMB mount with `noserverino`, the device alone;
- elsewhere (macOS, FreeBSD, and Linux's other file systems), the device and
  inode number.

Any other file is tiered by its own access time, as if not resumed:

- a file rewritten since with another size or modification time, including
  one set back to an old one (`touch -m -d`), or written under a clock that is
  behind;
- a file replaced since by another version (`rsync -a`, `cp -p`, `tar x`), or
  renamed over, that has another size, modification time or identity;
- a file modified after the interrupted run started, or with a modification
  time in the future;
- a file new since the interrupted run, and every file of a resume state saved
  before v0.52.0, which records none.

A file replaced or rewritten with the same size and exactly the same
modification time still matches where its identity is unchanged, and is tiered
by the record of the file it replaced. That takes a clamped modification time,
such as `SOURCE_DATE_EPOCH`, Nix's modification time of 1, or `tar --mtime`.
The identity is unchanged:

- for a file rewritten in place, on any file system;
- for a file deleted and created again where the identity is the device and
  inode number alone, and the file system can give the new file the old one's
  inode number: NFS, ZFS, overlayfs, f2fs, FUSE, cifs with `serverino`, and
  FreeBSD's UFS;
- for any file on an SMB mount with `noserverino`.

A remount that changes the device number (NFS, some FUSE mounts, an external
disk) makes every file miss its record, so each is tiered by its own access
time.

The resume state keeps a file's record only until a saved partial manifest
records the file as stored. So the records are of the files scanned but not
yet saved as stored, not of every file in the source
([#1851](https://github.com/scttfrdmn/cargoship/issues/1851)). That holds
across a chain of resumes: each keeps the records of the files its scan hasn't
reached yet, and drops those of the files it saves as stored, the chunks it
finds already stored included. A file split across chunks keeps its record
until the upload ends. Once a partial-manifest save fails after its request
was sent, the run drops no more records, since S3 can still store that older
snapshot after a later one.

A resume chunks the whole source again, and skips a stored chunk only when one
of its own chunks holds exactly that chunk's files. Once the source changes
between the runs (a file removed or changed, or a new file among a stored
chunk's files), the resume uploads the other files of that stored chunk
again. It has no record of most of them, and each of those that is unchanged
is tiered in the class its stored chunk is in, which the resume reads from its
one listing of the upload's objects, under both `--tier-strategy` values. Some
keep their record: a file split across chunks, and every file once a
partial-manifest save is unsure. Under `tier-aware` those take their stored
chunk's class too, and under `youngest-file` they are tiered by their record.
A `youngest-file` chunk is in its warmest file's class, so that class is never
colder than the file's own, unless a lifecycle rule has moved the stored chunk
since (from `STANDARD` to `STANDARD_IA` at 30 days, for example).

A file whose stored chunk the listing doesn't show is tiered by its own access
time at the resume. So is one whose stored chunk is in a class `--auto-tier`
can't pick: `INTELLIGENT_TIERING`, `GLACIER_IR` or `ONEZONE_IA`. The
interrupted run's read can have refreshed that access time, and under
`youngest-file` one such recent file makes its whole new chunk `STANDARD`.
CargoShip's [`intelligent-tiering` lifecycle template](/guides/cost/lifecycle)
(with `--tag-chunks`) moves chunks into `INTELLIGENT_TIERING` at day 0, so a
resume of an upload under it, after the source changed, tiers those files this
way.

Before v0.51.0 the shard estimate's read could send its samples to STANDARD
whatever their age, wherever that read updated the access time
([#1539](https://github.com/scttfrdmn/cargoship/issues/1539)), and a resume
could upload stored cold chunks again in STANDARD
([#1516](https://github.com/scttfrdmn/cargoship/issues/1516)).

Use `--tier-max` to cap how cold anything can go regardless of age: `STANDARD`,
`STANDARD_IA`, `GLACIER`, or `DEEP_ARCHIVE`. Setting `--tier-max STANDARD_IA`, for
example, prevents any chunk from being written to Glacier or Deep Archive.

## Cost confirmation

::: danger Cost implication
`--auto-tier` prompts for confirmation before it runs, with either strategy,
because it can store GLACIER and DEEP_ARCHIVE objects, and those carry
commitments that are easy to overlook. `youngest-file` puts a chunk in an archive
class when all of its files are old; `tier-aware` puts more data there. There is
no prompt when `--tier-max` is `STANDARD` or `STANDARD_IA`, since then nothing
can reach an archive class. Otherwise **only `--yes` skips the prompt**. Without
a terminal to ask on (a script, cron or CI, or an answer piped in) and without
`--yes`, the upload is refused with exit `2` before anything is written. Before
v0.47.0, `--quiet` skipped the prompt too, so a quiet scripted upload could write
DEEP_ARCHIVE objects without asking.

- **GLACIER** — 90-day minimum storage, per-GB retrieval charges, multi-hour
  restore times.
- **DEEP_ARCHIVE** — 180-day minimum storage, higher per-GB retrieval, a restore
  of up to about 12 hours (standard) or 48 hours (bulk).
- **Early deletion penalties** apply if an object is removed before its minimum
  duration.

Best for long-term archives accessed less than once a year. Pass `--yes` to
accept the prompt in automation, and set `--tier-max` to bound how cold anything
can go.
:::

## Budgets

Which class each chunk lands in isn't known until it is uploaded, so the
[budget gate](/guides/cost/budgets) prices an `--auto-tier` upload at the dearest
class the tiers can reach under `--tier-max`. For large files that is STANDARD's
storage; for many small files stored directly it can be DEEP_ARCHIVE's, whose
PUTs cost ten times STANDARD's.

The cost recorded after the upload is priced in the classes the chunks, or the
direct files, were stored in: one ledger record for each class, at that class's
rate. A resumed upload records the objects the interrupted run stored in the
class S3 lists them in, so a file read since, which the tiers would now place in
a warmer class, still counts where it is. Before v0.51.0 the whole upload was
recorded as STANDARD ([#1497](https://github.com/scttfrdmn/cargoship/issues/1497)).
Since v0.52.0 that holds for a resume state saved before v0.44.0 with a prefix
typed with a trailing slash (`p/`), whose chunks are stored under
`p//uploads/<upload-id>/`. That root is listed too, so their class is the one
S3 holds them in, and so is the tier a resumed `tier-aware` scan gives their
files. Before, they took the class the tiers place them in now
([#2064](https://github.com/scttfrdmn/cargoship/issues/2064)).

## See also

- [Multi-prefix sharding](/guides/features/sharding) — how chunks map to shards.
- [Restoring files: Glacier & Deep Archive](/guides/restoring#glacier).
- [Lifecycle & storage classes](/guides/cost/lifecycle).
- [Concepts: storage class & tier](/intro/concepts#storage-class-tier).
- Reference: [Compression format](/reference/format/compression).
- Reference: [Uploading & sync commands](/reference/commands/upload).
