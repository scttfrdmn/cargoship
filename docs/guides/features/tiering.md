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

The age is the file's **access time** (atime), or its modification time when the
filesystem reports no access time. Access times are unreliable on many systems: a
filesystem mounted `noatime` never updates them and `relatime` updates them only
occasionally, and backup or indexing tools that read files may refresh them. Check
how your source is mounted before you trust the result: a file that was read
yesterday can still look a year old and go to DEEP_ARCHIVE.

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

## See also

- [Multi-prefix sharding](/guides/features/sharding) — how chunks map to shards.
- [Restoring files: Glacier & Deep Archive](/guides/restoring#glacier).
- [Lifecycle & storage classes](/guides/cost/lifecycle).
- [Concepts: storage class & tier](/intro/concepts#storage-class-tier).
- Reference: [Compression format](/reference/format/compression).
- Reference: [Uploading & sync commands](/reference/commands/upload).
