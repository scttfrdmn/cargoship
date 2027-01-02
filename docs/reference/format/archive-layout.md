# Archive layout & shard keys

A completed upload is a set of data objects plus one **manifest** object, all
living under a single **upload ID** prefix in an S3 bucket. The data objects are
either **chunks** (tar archives holding many files) or, for a
[direct upload](#direct-upload-layout), one object per file. This page defines
the container format for a chunk, the S3 key scheme, how chunks are assigned to
shards, and the per-object metadata CargoShip writes.

## The chunk container

Each chunk is a POSIX `tar` archive, usually wrapped in a Zstandard stream:

```
chunk-{m}.tar.zst
└── [zstd stream: one or more frames]
    └── [tar archive]
        ├── /home/alice/data/file1.txt   (the file's absolute source path)
        ├── /home/alice/data/file2.log
        └── ...
```

- **Archive format:** POSIX `ustar`, with PAX extended headers where a member
  needs them (long or non-ASCII names, split-file records), written by Go's
  `archive/tar`.
- **Member names** are each file's absolute source path in `/` form (on Windows,
  `C:/src/a.txt`). The manifest's `source_path` is the directory that was
  uploaded, and restore recreates each file relative to it. `tar -xf` strips the
  leading `/`, so a manual extraction recreates the full original path under the
  extraction directory. The names, and the owner names in the headers, are
  readable by anyone who can read the chunk.
- **Compression:** the tar stream wrapped in Zstandard — **or none**, in which
  case the object is a plain `.tar`. See below. The zstd stream is cut into
  independently decodable frames every `--frame-size` bytes (16 MiB by default;
  `0` gives a single frame) — between files, or *within* a file where the frame
  fills, so a large file never becomes one unseekable multi-GB frame and a file
  of any size may span frames — and the manifest records a random-access
  frame index (format 2.1, see [Compression](/reference/format/compression)).
  Concatenated frames are a valid zstd stream, so a whole-object decode
  (`zstd -d`) is unaffected.
- Chunks are produced by streaming: files flow `tar → zstd → S3` through
  in-memory pipes, so nothing is staged to local disk.

### Packing order

Chunk assignment **preserves source order**: files are packed in the order they
are scanned (sorted / tree-walk order), and each chunk holds a **contiguous run**
of that sequence. A dataset of files `sorted[0..N)` packed into chunks of size *k*
yields `chunk-0 = sorted[0:k]`, `chunk-1 = sorted[k:2k]`, and so on — no
interleaving, regardless of `--shard-strategy` (the strategy chooses which *shard*
a chunk lands in, not which files a chunk contains).

A reader walking the archive in tree order can therefore rely on the walk staying
within one chunk at a time: it reads a chunk fully before moving to the next,
rather than jumping between chunks per file. This makes a tree-order traversal of
a packed archive sequential per chunk.

### tar attributes

Recorded on each entry, and applied by `cargoship restore`:

- File path (the tar entry `Name`, as above).
- Exact byte size.
- Modification time.
- File mode / Unix permissions. Restore applies them since v0.44.0
  ([#974](https://github.com/scttfrdmn/cargoship/issues/974)); earlier releases
  restored every file with the default mode.

Recorded in the tar header but **not** applied by restore:

- Owner and group (UID/GID and their names).

Not recorded:

- Extended attributes (xattrs), ACLs, and sparse-file information.
- Symbolic links and other non-regular files, which the scanner skips, and empty
  directories.
- Hard links, which are stored as separate copies of the file.

### Plain `.tar` vs `.tar.zst`

CargoShip skips zstd for chunks whose contents are already compressed. During
archiving it counts how many files in the chunk are compressible; **if more than
half are already-compressed formats** (images, video, audio, archives — see
[Compression](/reference/format/compression)), it writes the tar directly with
no zstd frame and names the object `.tar`.

::: warning The key extension is the authoritative compression signal
Do not infer compression from the manifest's top-level `compression_type` field,
and do not trust the `cargoship-compression` S3 metadata header — both always
report `zstd`/`tar` even for plain-`.tar` chunks (see the caveat below). The
reliable indicators, in order, are:

1. **The object key's extension** — `.tar.zst` (zstd frame) vs `.tar` (raw tar).
2. **Magic bytes** — a zstd frame begins with `0x28 0xB5 0x2F 0xFD`.

A robust reader should try zstd-decode and fall back to reading the stream as raw
tar (or branch on the extension).
:::

## S3 key scheme

Every object for an upload lives under one prefix keyed by the upload ID:

```
s3://{bucket}/{prefix}/uploads/{upload-id}/
├── manifest.json.gz                         # the index (see below)
├── shard-0/
│   ├── chunk-0.tar.zst
│   └── chunk-8.tar.zst
├── shard-1/
│   ├── chunk-1.tar.zst
│   └── chunk-9.tar.zst
└── … shards 2..N
```

The chunk key is:

```
{prefix}/[writers/{writer-id}/]uploads/{upload-id}/shard-{n}/chunk-{m}.tar.zst
```

| Component | Format | Example | Notes |
|-----------|--------|---------|-------|
| `{prefix}` | optional, user-set | `production` | S3 key prefix, normalized: leading and trailing `/` are dropped, so `s3://b/p/` and `s3://b/p` are the same location. At the bucket root there is no leading segment (the key starts `uploads/`). Every other character is kept as typed, `//`, `.` and `..` segments included. Since v0.52.0 the commands that write an upload refuse a prefix that cleans to the bucket root (`.`, `a/..`), exit 2 ([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)): a direct upload before v0.52.0 stored such a prefix's files at the bucket root's keys. They refuse one that cleans above the bucket root (`..`, `a/../..`) too: AWS [documents](https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-keys.html) a key whose `..` segments outnumber the segments before them as invalid. |
| `writers/{writer-id}` | optional | `writers/lab-nas-1` | Present only for a writer-isolated upload (`--writer-id`, or a fleet agent). See [Writer segment](#writer-segment). |
| `uploads` | fixed literal | `uploads` | Constant segment for all CargoShip uploads. |
| `{upload-id}` | `YYYYMMDD-{16 hex}` | `20261203-9f3a6c2e1b0d4f57` | The UTC date the upload started and 8 random bytes in hex. An upload made before v0.51.0 has 4 random bytes (`YYYYMMDD-{8 hex}`, such as `20260721-a1b2c3d4`). Both forms are valid, and a reader must not assume either length: the ID is the key segment after `uploads/`. A writer must not store under an upload ID that is in use: CargoShip lists `uploads/{upload-id}/` before the first write, and writes the final manifest with `If-None-Match: *` (#1436). On a 412 it reads the object back, and one that is byte for byte the manifest it sent is its own: a retried PUT whose first response was lost stored it (#1515). |
| `shard-{n}` | `shard-0` … `shard-{N-1}` | `shard-3` | Shard (S3 prefix) index, 0-based. |
| `chunk-{m}` | `chunk-0`, `chunk-1`, … | `chunk-42` | Chunk ID: unique within the upload, but not necessarily contiguous (a resumed upload numbers new chunks above the stored ones, and `balance --execute` writes `chunk-rebalance-{m}`, numbered since v0.52.0 from a random offset of up to 2^40 above the upload's IDs, so each run's keys are its own). |
| extension | `.tar.zst` or `.tar` | `.tar.zst` | zstd-wrapped, or plain tar for already-compressed chunks. |

::: info The manifest records each key
You never need to reconstruct a key by formatting rules: every `FileEntry`,
`ChunkEntry`, and `ShardEntry` in the [manifest](/reference/format/manifest)
carries its `s3_key` (and shards carry `chunk_keys`). Since v0.58.0 a recorded
key takes one of two forms, which every reader checks when it reads the
manifest ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)):

- a chunk key, `uploads/{upload-id}/shard-{n}/chunk-{m}.tar.zst` (or `.tar`),
  **relative to the manifest's `prefix`**, or that key already under the
  prefix. Join a relative one to the prefix to get the object key. A key of
  that shape is always relative, even when the prefix is `uploads` and the key
  starts with it, or the bucket is named `uploads`: under `s3://b/uploads` the
  chunk is at `uploads/uploads/{upload-id}/shard-0/chunk-0.tar.zst`;
- a direct file's full key, `{prefix}/uploads/{upload-id}/files/{path}`, which
  is never joined with the prefix again.

Each `{upload-id}` is an upload ID, and the manifest's `prefix` is its
canonical spelling: no leading or trailing `/`, and no empty, `.` or `..`
segment. A manifest that records any other form is refused, as the [format
floor](/reference/format/#format-floor-since-v0-58-0) refuses what a release
before v0.58.0 wrote: a `bucket/`-qualified key or a URL, which some older
upload paths stored; a key with a leading `/`; a direct file's key at
`{prefix}/{path}`, as a direct upload before v0.31.0 (format 2.1 and before)
recorded it, or under the prefix as `path.Join` cleaned it, as a direct upload
before v0.52.0 to a prefix with an interior `//`, or a `.` or `..` segment,
stored it (#2052). Each command treats such a manifest as one it can't
read: a read of it by its URL refuses it; `dataset versions` and `diff`, and
`restore --dataset-id --version N`, warn of it and go on; `dataset list`, a
restore of a dataset's latest version, `dataset prune` and `sync` refuse
while it is listed. So each object has one key: readers, `delete`, `dataset
prune`, `balance` and `lifecycle tag-existing` look for it there alone. Before
v0.58.0 they also tried the other keys some earlier writers stored an object
at (the table below), and read a version a `dataset prune` before v0.52.0
compacted under such a prefix at the keys of the files it merged there
(#1637, #2689, #2738). `manifest.ResolveObjectKey` implements these rules.

A manifest object is one directly in an upload folder with a manifest's
name: `manifest.json.gz` or `manifest.json`, their `manifest.encrypted.…`
forms, `manifest.partial.json.gz`, `manifest.partial.encrypted.json.gz`, a
compaction's `manifest.json.gz.pre-compact.bak`, or any other `manifest.…`
name with a `json` part, which a later release may give one. Since v0.54.0 a
file of your own there named `manifest.…` with no `json` part, such as
`manifest.txt` or `manifest.yaml`, doesn't count, but one with a manifest
object's name, such as `manifest.json`, still does
([#2169](https://github.com/scttfrdmn/cargoship/issues/2169)).

A release before v0.58.0 wrote an upload under whichever spelling of its
prefix it was given, and S3 keys the spellings apart. So a command that
would delete the objects of an upload root under the canonical spelling
that holds no manifest looks first in that upload's root under the prefix's
other spellings (`x//y`, `x/./y`, `./x/y` and `x/y/.` for `x/y`), where such
a release may have stored the manifest that names them, and refuses what it
finds there: `delete`, `scuttle` and `ghostship scuttle --purge-data` (see
[Layouts no release reads since
v0.58.0](#layouts-no-release-reads-since-v0-58-0)). The scheme here is for
understanding and for tools that scan a bucket without a manifest.
:::

### Writer segment

A writer-isolated upload adds `writers/{writer-id}/` between the prefix and
`uploads/`, and its manifest sets `writer_id` and the `writers`
[format feature](/reference/format/#format-versioning). A writer ID is 1–63
characters from `A-Z a-z 0-9 . _ -`, not only dots and without `..`.

Where the segment sits depends on how the writer ran:

| Writer | Data under |
|--------|--------------------------|
| `cargoship sync --writer-id ID`, `upload --writer-id ID`, `ghostship run SOURCE s3://BUCKET/BASE` | `s3://BUCKET/BASE/writers/ID/` |
| `ghostship run --config-url s3://BUCKET/BASE` (a signed fleet config) | `s3://BUCKET/writers/ID/`, at the **bucket root** ([#958](https://github.com/scttfrdmn/cargoship/issues/958)) |

A fleet's signed configs live separately, under `s3://BUCKET/BASE/fleet/ID/`. A
fleet agent's heartbeat is `writers/ID/status.json`, beside its uploads.

The segment is joined to `BASE` with `path.Join`, which resolves a `.` or `..`
segment, so `s3://BUCKET/a/../b` would name `b/writers/ID/`. Since v0.52.0
`sync --writer-id` and `upload --writer-id` refuse such a `BASE`, exit 2, as
`ghostship` does ([#1611](https://github.com/scttfrdmn/cargoship/issues/1611),
[#2095](https://github.com/scttfrdmn/cargoship/issues/2095)).

### Keys written by earlier releases

The [format floor](/reference/format/#format-floor-since-v0-58-0) refuses
every manifest a release before v0.58.0 wrote, so these archives restore only
with the release that wrote them. Tools that scan a bucket by pattern should
know them:

| Written by | Layout |
|------------|--------|
| before v0.44.0, at a bucket root | The manifest key began with `/uploads/` (an empty first segment). v0.44.0 to v0.57.x found it there; since v0.58.0 no command reads it, and one that meets it [refuses it](#layouts-no-release-reads-since-v0-58-0) ([#1012](https://github.com/scttfrdmn/cargoship/issues/1012), [#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). |
| `sync` to a trailing-slash prefix (`s3://b/p/`) before v0.44.0 | Chunks under `p//uploads/…`. v0.44.0 to v0.57.x restored these; since v0.58.0 no command reads them, and one that meets them [refuses them](#layouts-no-release-reads-since-v0-58-0) ([#1105](https://github.com/scttfrdmn/cargoship/issues/1105), [#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). |
| an upload or `sync` to `s3://b//p` before v0.44.0 | The release kept the slash after the bucket, so it recorded the prefix `/p` and stored everything under `/p/uploads/{upload-id}/`: the manifest, the chunks at `/p/` + the relative key each records, and each direct file at the full key it records, `/p/uploads/{upload-id}/{path}`. For a prefix with a `//` or a `.` or `..` segment, such as `/x//y`, that key is under the prefix as `path.Join` collapsed it, keeping the leading slash: `/x/y/uploads/{upload-id}/{path}`, apart from the manifest at `/x//y/uploads/{upload-id}/` ([#2143](https://github.com/scttfrdmn/cargoship/issues/2143)). v0.52.0 to v0.57.x read it there, and from v0.54.0 `delete` removed it whole ([#2132](https://github.com/scttfrdmn/cargoship/issues/2132), [#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). Since v0.58.0 no command reads it, and one that meets it [refuses it](#layouts-no-release-reads-since-v0-58-0) ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). |
| `create upload --prefix /p`, v0.44.0 – v0.44.1, and a resume, v0.44.0 – v0.51.x, of an upload whose state recorded `/p` | The manifest is at `p/uploads/{upload-id}/` and records the prefix `/p`. The chunks are at `/p/` + the relative key each records, apart from any a `create upload --resume` stored, at `p/` + that key, and each direct file is at the full key it records: for a prefix such as `/x//y`, `/x/y/uploads/{upload-id}/files/{path}`, where `path.Join` put it, with nothing under `/x//y/uploads/{upload-id}/`. v0.44.0 – v0.51.x reported it complete but couldn't restore it. v0.52.0 to v0.57.x read it, and from v0.54.0 `delete` removed it whole ([#2132](https://github.com/scttfrdmn/cargoship/issues/2132), [#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). Since v0.58.0 no command reads it; the format floor refuses its manifest, and a command that meets its chunks under `/p/uploads/` [refuses them](#layouts-no-release-reads-since-v0-58-0) ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). |
| `sync` to `s3://b//p/` before v0.44.0, typed with the trailing slash | `upload` trimmed that slash, and `sync` didn't, so it recorded the prefix `/p/` and stored everything under `/p//uploads/{upload-id}/`: the manifest, and the chunks at `/p/` + `/` + the relative key each records. v0.54.0 to v0.57.x read it there, and `delete` removed it whole ([#2545](https://github.com/scttfrdmn/cargoship/issues/2545)). Since v0.58.0 no command reads it, and one that meets it [refuses it](#layouts-no-release-reads-since-v0-58-0) ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). |
| `balance --execute`, v0.42.0 – v0.51.x, under the prefix `uploads` or in a bucket named `uploads` | Each `chunk-rebalance-{m}` it wrote is where those releases resolved its key: at the recorded key itself under the prefix `uploads` (`uploads/{upload-id}/shard-{n}/…`), and without the `uploads/` segment in a bucket named `uploads` (`{prefix}/{upload-id}/shard-{n}/…`). Readers before v0.58.0 looked there when the chunk was not at its key ([#1637](https://github.com/scttfrdmn/cargoship/issues/1637)); since v0.58.0 nothing looks there ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)). |
| a direct upload before v0.31.0 (format 2.1 and before) | Each file at the full key it records, `{prefix}/{path}`, never joined with the prefix again. Under the prefix `uploads`, the key of a path such as `d/shard-0/chunk-7.bin` has the shape of a relative chunk key; readers before v0.58.0 resolved it by the manifest's format version, so it named the recorded key ([#1637](https://github.com/scttfrdmn/cargoship/issues/1637)). Since v0.58.0 a manifest that records such a key is refused ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)). |
| an upload before v0.16.0 at the root of a bucket named `uploads` | Chunk keys recorded as the `Location` S3 returned. AWS returns a URL, which every release before v0.58.0 read alike; a server that returned `uploads/{key}`, the bucket and key without a scheme, left a key that resolves to itself, so those readers looked at `{key}` too. Since v0.58.0 a manifest that records a URL or a bucket-qualified key is refused ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)). The format version can't tell these releases from v0.16.0 – v0.24.x, so this holds for any chunk of format 2.0 and before at the root of such a bucket ([#1637](https://github.com/scttfrdmn/cargoship/issues/1637)). |
| a direct upload before v0.52.0 to a prefix that cleans to the bucket root (`x/..`) | Each file at the bucket root's `uploads/{upload-id}/files/{path}`, the key `path.Join` gave it, apart from its manifest under `x/../uploads/{upload-id}/`. Nothing tells such a key from a bucket-root upload's, so readers before v0.58.0 looked for the file under the prefix as typed, and didn't find it, and `cargoship resume` stored each such file of an interrupted upload again, there ([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)). Since v0.58.0 a manifest that records such a prefix is refused, and a resume of such an upload too ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167), [#3168](https://github.com/scttfrdmn/cargoship/issues/3168)). The bucket-root copies may be the only copy of those files: see [Resuming](/guides/resuming#copies-at-the-bucket-root-from-before-v0-52-0) before removing them. |
| before v0.24.3 | Chunk IDs could repeat across shards ([#494](https://github.com/scttfrdmn/cargoship/issues/494)), so identify a chunk by its `s3_key`, never by `id` alone. |

#### Layouts no release reads since v0.58.0

Four of the trees above hold uploads that no release since v0.58.0 writes
or reads: `p//uploads/` (and `/uploads/` at a bucket root), `/p/uploads/` and
`/p//uploads/`. Each command still looks for one there, with a `LIST` of one
key in each tree (in an upload's root there, `<tree><upload-id>/`, for a
read by its ID), and never takes what it finds for absent, for another
upload's, or for something it may delete. It names the object, as the
[format floor](/reference/format/#format-floor-since-v0-58-0) refuses what a
release before v0.58.0 wrote, and the way on: restore it with that release's
signed binary and upload it again, then remove it with that release's
`cargoship delete` ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)).

| Command | An object found there | S3 denies the look |
|---------|-----------------------|--------------------|
| a read by ID (`restore`, `verify`, `list`, `info`, `browse`, `download`, `shell`, `dvc`), when the upload's own keys miss | Refused, exit 1 | Exit 1: the upload isn't where this release reads it, and the trees couldn't be checked; never "not found" |
| `delete`, `scuttle`, `ghostship scuttle --purge-data`, `dataset prune`, `balance --execute`, `lifecycle tag-existing` | Refused, exit 1, before anything is changed | Refused, exit 1, naming the grant (`s3:ListBucket` on those prefixes); `delete --allow-unreadable` leaves them unchecked and says so |
| `sync`, a `ghostship run` cycle, a new upload's check that its ID is unused | Refused, exit 1, before anything is stored | A warning, and the run goes on (silent for the ID check, which a fleet writer's policy can't grant) |
| `dataset versions`, `list` and `diff`, `restore --dataset-id`, `fleet status` | A warning | A warning |
| `budget reconcile` | The location's open entries stay open, none counted | The same |

A policy that limits `s3:ListBucket` to `p/*` denies the look in
`/p/uploads/` and `/p//uploads/`: grant `s3:ListBucket` on those prefixes
too, or the destructive commands refuse.

A release before v0.58.0 also wrote an upload under whichever other spelling
of its prefix it was given (`x//y`, `x/./y`, …), and one before v0.52.0 stored
a direct upload's files under the prefix as `path.Join` cleaned it, apart
from its manifest. No release since writes or reads those. A destroyer that
acts on an upload root under the canonical spelling that holds no manifest
looks there first, with a `LIST` of one key in that upload's root under each
other spelling of the prefix: the prefix with `./` before it or `/.` after
it, or with one `//` or `/./` between two of its segments (`x//y`, `x/./y`,
`./x/y` and `x/y/.` for `x/y`). A deeper spelling, such as `x///y` or
`x/././y`, isn't looked under. That is `delete` of
an upload whose root holds no manifest, or nothing; `scuttle`, once for each
upload root it lists that holds none; and `ghostship scuttle --purge-data`,
once, in the `uploads/` tree under each other spelling of the writer's data
prefix. An object there refuses it, exit 1, before anything is changed,
naming the object, with the same way on; a listing S3 denies refuses it
too, naming the grant, and `delete --allow-unreadable` leaves it unchecked
and says so. A `delete` of an upload stored only under another spelling is
refused so, rather than reported as not stored. `scuttle` also refuses a
key it lists whose part before an `uploads/` segment isn't its canonical
spelling, such as `x//y/uploads/…`
([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)).

### Direct-upload layout

Small uploads take the direct-upload fast path (see
[Optimization](/guides/features/optimization)). There are no chunks: each file is
stored as its own object, uncompressed, under a `files/` segment, so no source
file can take the key of one of CargoShip's own objects:

```
s3://{bucket}/{prefix}/uploads/{upload-id}/
├── manifest.json.gz                         # the index
└── files/
    ├── manifest.json.gz                     # a source file with that name, kept apart
    └── data/
        └── report.csv                       # path relative to the source root
```

The key is:

```
{prefix}/uploads/{upload-id}/files/{relative-path}
```

`{relative-path}` is the file's path relative to the source root, with `/`
separators on every OS. Each object carries the metadata `cargoship-mode: direct`
and `cargoship-file-size`. Objects written before v0.44.0 also carry
`cargoship-file-path`, which held the file's absolute local path. It is no longer
written, because nothing reads it and it exposed names (#1037). An
`--encrypt-manifest` upload never uses this layout: its files always go into chunks.

A direct manifest lists the `direct` [format feature](/reference/format/#format-features)
in `format_features` and `required_features` (format 2.3). An older one is direct
when it records files and no chunks.

Uploads written by earlier releases keep the keys they were written with.
Since v0.58.0 only the first form below is read: a manifest that records
another is refused
([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)), as the format
floor refuses every manifest a release before v0.58.0 wrote, so restore such
an upload with the release that wrote it:

| Written by | Direct-object key |
|------------|-------------------|
| v0.44.0 and later | `{prefix}/uploads/{upload-id}/files/{relative-path}` |
| v0.31.0 – v0.43.x | `{prefix}/uploads/{upload-id}/{relative-path}` |
| v0.24.3 – v0.30.x | `{prefix}/{relative-path}` |
| up to v0.24.2 | `{prefix}/{basename}` |

The v0.31–v0.43 layout shares the upload's namespace with its manifest objects.
A source file at the root named `manifest.json.gz`, `manifest.json`,
`manifest.partial.json.gz` or `manifest.encrypted.json[.gz]` was overwritten or
deleted by CargoShip's own manifest writes, or (for the encrypted names) made
the manifest reader try to decrypt it (#1020). The `files/` segment exists to
prevent this.

## Shard assignment

A chunk's shard is a deterministic function of the chunk, chosen by
`--shard-strategy`. The default, `round-robin`, uses the chunk's ID:

```go
shardID := chunk.ID % shardCount
```

so chunk 0 → shard 0, chunk 1 → shard 1, …, chunk 8 → shard 0 with 8 shards. The
other strategies (`hash`, `size`, `type`, `directory`) derive the shard from the
chunk's contents, sizes, or paths instead — see
[Sharding](/guides/features/sharding). Each shard is an independent S3 key
prefix with its own upload workers, so the shard count mainly sets upload
concurrency (shards × 2 workers × 4 parts in flight). S3's per-prefix request
limits apply only once S3 has scaled a prefix.

::: warning Readers must not recompute assignment
The strategy is an **upload-time** choice and is not recorded in the manifest.
Every chunk's actual shard is recorded in its `ChunkEntry` (and in the `shards`
array), so readers must take the shard from the manifest rather than recomputing
it. A reader that assumes `chunk.ID % shard_count` will address the wrong object
for any archive written with a non-default strategy.
:::

CargoShip automatically selects between 4 and 32 shards when `--shard-count` is 0
(the default), from the workload's file count, size, and the machine's resources;
if automatic selection fails it falls back to 8. The value used for an upload is
recorded in the manifest's `shard_count` field, and every shard is enumerated in
the `shards` array. See
[Why sharding matters](/intro/how-it-works#why-sharding-matters).

## Per-object S3 metadata

CargoShip attaches user-metadata headers to each chunk object:

| Metadata key | Example | Meaning |
|--------------|---------|---------|
| `cargoship-chunk-id` | `42` | The chunk's `ID`. |
| `cargoship-file-count` | `150` | Number of files in the chunk. |
| `cargoship-chunk-size` | `524288000` | Uncompressed total size of the chunk's files, in bytes, as the scan found them. It is sent when the chunk's upload starts, before its files are read, so it differs from the manifest's `uncompressed_size` (the bytes archived, [#1820](https://github.com/scttfrdmn/cargoship/issues/1820)) when a file changed size in between. The manifest is the record. |
| `cargoship-compression` | `zstd` | Compression label — **see caveat**. |
| `cargoship-archive` | `tar` | Archive format label. |

Read them with:

```bash
aws s3api head-object \
  --bucket my-bucket \
  --key uploads/20260721-a1b2c3d4e5f60718/shard-0/chunk-0.tar.zst \
  --query 'Metadata'
```

::: warning Metadata compression header caveat
The `cargoship-compression` header is written as the literal string `zstd` (and
`cargoship-archive` as `tar`) on **every** chunk, including plain-`.tar` chunks
that were not zstd-compressed. Do not rely on this header to decide how to
decode a chunk. The authoritative signals are the **key extension** (`.tar` vs
`.tar.zst`) and the per-chunk `CompressionType` in the manifest. See
[Compression](/reference/format/compression).
:::

## The manifest object

The upload's index sits alongside the shards under the upload-ID prefix. Its
name depends on compression and encryption:

| Object name | Content |
|-------------|---------|
| `manifest.json` | Plain JSON. |
| `manifest.json.gz` | gzip-compressed JSON (the common case). |
| `manifest.encrypted.json` | KMS-envelope-encrypted wrapper (plain). |
| `manifest.encrypted.json.gz` | Encrypted wrapper, gzip-compressed. |

While an upload is running, and after one is interrupted, a **partial manifest**
records what has been stored so far so the upload can be resumed. It is removed
when the upload completes.

| Object name | Content |
|-------------|---------|
| `manifest.partial.json.gz` | Partial manifest, gzip-compressed JSON. |
| `manifest.partial.encrypted.json.gz` | Partial manifest of an `--encrypt-manifest` upload: the same encrypted wrapper, gzip-compressed, bound to the identity `<upload-id>#partial` so it can't stand in for the final manifest. |

::: warning `manifest.json.gz` is **gzip**, not zstd
The manifest uses gzip (`compress/gzip`), unlike the chunks which use zstd.
Decompress it with `gzip -d` / `zcat`, not `zstd -d`.
:::

See the [Manifest schema](/reference/format/manifest) for the JSON structure and
[Encryption](/reference/format/encryption) for the encrypted variants.

## Manual extraction with standard tools

Because the format is open, `aws`, `gzip`, `zstd` and `tar` alone recover an
upload with an unencrypted manifest and access to its objects and keys; see
[recovering without CargoShip](/reference/format/#recovery-without-cargoship)
for what that takes. zstd isn't preinstalled on macOS
(`brew install zstd`).

```bash
# 1. Fetch and read the manifest (gzip, not zstd)
aws s3 cp s3://my-bucket/uploads/20260721-a1b2c3d4e5f60718/manifest.json.gz .
gzip -dc manifest.json.gz | jq .

# 2. Download a chunk
aws s3 cp \
  s3://my-bucket/uploads/20260721-a1b2c3d4e5f60718/shard-0/chunk-0.tar.zst .

# 3. Decompress and extract (.tar.zst); tar strips the leading "/" from names
mkdir -p ./extracted
zstd -dc chunk-0.tar.zst | tar -xf - -C ./extracted/

# For a plain .tar chunk, skip the zstd step:
#   tar -xf chunk-0.tar -C ./extracted/
```

Some archives need more:

- **Direct uploads** have no chunks: each `files/…` object is the file itself.
- **Split files** span chunks as `{path}.part{N}` members; concatenate the parts
  in order. The upload commands don't split files, so their archives have none.
  See [Split files](/reference/format/split-files).
- **SSE-KMS objects** need `kms:Decrypt` on their key: S3 decrypts them on
  `GetObject` for a caller with it.
- **Archived objects** (GLACIER, DEEP_ARCHIVE or an INTELLIGENT_TIERING archive
  tier) must be restored first (`s3:RestoreObject`), which can take hours;
  until then `GetObject` refuses them.
- **Encrypted manifests** (`manifest.encrypted.json.gz`) need `kms:Decrypt` on the
  upload's key and an AES-256-GCM decrypt; see
  [Encryption](/reference/format/encryption).
