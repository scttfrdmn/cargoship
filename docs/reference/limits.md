# Limits and sizing

The numbers that bound an upload, and the ones to plan around. Each is
CargoShip's own limit unless it says it is S3's. Sizes are binary: 1 MB here is
1,048,576 bytes, as the flags count them.

## File size

| Mode | Largest file | Why |
|------|--------------|-----|
| Chunked (the default for most trees) | No CargoShip limit | A file bigger than the chunk size gets a chunk of its own, and each chunk's part size grows to fit (below). |
| [Direct](/intro/concepts#direct-upload) | 5 GiB | Each file is one `PutObject`, which S3 caps at 5 GiB. |

**Chunked.** Each chunk is one S3 object, streamed as a multipart upload in 64 MiB
parts. S3 allows 10,000 parts, so a chunk larger than about 625 GiB is sent with
larger parts, up to S3's 5 GiB per part; that costs that upload more buffer
memory. A chunk that could need more than 10,000 parts of 5 GiB is refused before
anything is sent. Today's upload commands don't split a file across chunks, so the
largest file you can store is the largest object S3 accepts.

**Direct.** When the automatic choice would pick direct mode for a tree that holds
a file over 5 GiB (possible only with a raised `--direct-upload-threshold-mb`), the
upload packs chunks instead and says so.
`--direct-upload` and `--force-direct-upload` refuse such a file before anything
is sent.

## When an upload uses direct mode

`upload` stores each file as its own object, uncompressed, when the tree meets
**all three** of these:

| Threshold | Default | Change it with |
|-----------|---------|----------------|
| Files | at most 1,000 | (fixed) |
| Total size | under 500 MB | `--direct-upload-threshold-mb N`; `0` turns the automatic choice off |
| Average file size | under 5 MB | (fixed) |

`--direct-upload=false` never uses direct mode, and `--encrypt-manifest` never
does either, so that object keys don't name files. `--direct-upload` uses it
whatever the thresholds say. Direct mode sends with 256 workers
(`--direct-upload-workers`). A full version of `sync` or `ghostship run`
chooses the same way, and its chunk-only flags (`--shard-count`,
`--shard-strategy`, a `--compression-level` other than `0`, `--enable-dedup`,
`--frame-size`) pack a small tree into chunks, as `upload`'s do. Since v0.52.0
an incremental of any of the three keeps its dataset's mode instead, but for a
file over 5 GiB, which packs it into chunks, and `upload`'s four mode flags
above, which choose it outright. See
[direct-upload mode](/guides/features/optimization#direct-upload-mode-for-small-trees).

## Chunks and frames

- **Files per chunk: at most 1,000.** The scanner reads files in batches of 1,000
  and packs each batch into chunks, so an upload of a million files stores at
  least a thousand chunks.
- **Chunk size: 10 MB to about 410 MB.** Each batch's chunk size is its total size,
  capped by a memory bound (80% of 4 GiB, shared by 8 workers) and never below
  10 MB. A file larger than that gets a chunk of its own. `upload` and `sync` have
  no flag to set it.
- **Frames: every 16 MiB.** Each compressed chunk is cut into independently
  decodable zstd frames, so restoring one file fetches only the frames that hold
  it, with a ranged GET. `upload --frame-size` changes it (`64MiB`, for example),
  and `0` turns framing off. A value of 8 EiB or more exits `2`; before v0.51.0
  it wrapped negative and turned framing off without a word. Since v0.52.0 a
  value under 64 KiB, other than `0`, exits `2` too
  ([#1627](https://github.com/scttfrdmn/cargoship/issues/1627)). Before that,
  `--frame-size 16`, meant as MiB, cut a frame every 16 bytes: more compressed
  bytes than the source, and a manifest that can run out of memory. See
  [the frame index](/reference/format/compression#random-access-frame-index-format-2-1).

## Shards and upload concurrency

| Command | Shards | Default |
|---------|--------|---------|
| `upload` | `--shard-count` 0 (automatic) or 1–32 | automatic, 4–32; falls back to 8 if the choice fails |
| `sync`, `ghostship run` | `--shard-count` 1–100 | 10 |
| `create upload` | `--shards` 1–32 | 8 |

Each shard has two upload workers, and each chunk sends four parts at once, so an
upload has up to **shards × 2 workers × 4 parts** in flight. S3's per-prefix
request limits apply only after S3 has scaled a prefix, so shards mainly set
concurrency.

- **The automatic choice stays low today.** The memory check behind it counts the
  CargoShip process's own memory rather than the machine's, so on current releases
  the automatic count usually ends up at 4 or 5, whatever the workload
  ([#1440](https://github.com/scttfrdmn/cargoship/issues/1440)). Pass
  `--shard-count` to go higher.
- **One chunk is limited by its four parts in flight.** At the 75–90 MB/s a single
  S3 stream usually manages, that is roughly 2.5 Gbps per chunk, which can cap a
  tree of a few large files ([#884](https://github.com/scttfrdmn/cargoship/issues/884),
  not yet measured on CargoShip).

See [sharding](/guides/features/sharding) and
[performance tuning](/guides/features/optimization).

## Manifest size

Every upload has one manifest, which CargoShip checks against these limits both
when it writes it and when it reads it. An upload whose manifest would be over a
limit fails at the end, after its data is sent, rather than store a manifest
`restore`, `verify` and `info` would refuse
([#1035](https://github.com/scttfrdmn/cargoship/issues/1035)).

| Limit | Value |
|-------|-------|
| Files in one manifest | 100,000,000 |
| Chunks in one manifest | 10,000,000 |
| Manifest object in S3 (gzip-compressed) | 512 MiB |
| Manifest JSON, decompressed | 4 GiB |

**The JSON limit is the one you can reach.** A file's entry is about 420 bytes of
JSON with a short path (55 bytes), and grows with the path. So the 4 GiB limit is
reached at roughly 10 million files with short paths, and sooner with long ones,
well before the 100,000,000-file count. The manifest is also built in memory while
the upload runs. **Split a tree of many millions of files into several uploads,**
for example one per top-level directory.

When CargoShip reads a chunk, it reads no more than the size its manifest records,
or 8 GiB when an old manifest records none.

## Objects and requests

| Upload | Objects stored |
|--------|----------------|
| Chunked | one per chunk (at least one per 1,000 files), plus the manifest |
| Direct | one per file, plus the manifest |

A partial manifest is stored while an upload runs, and removed when it
completes. On the 5,000-file benchmark corpus, a chunked upload made 7 requests
where per-file tools made 5,000 or more
([benchmarks](/reference/benchmarks)).

## S3-compatible stores

A store set with `AWS_ENDPOINT_URL` must support S3's conditional writes,
`If-None-Match: *` and `If-Match` on `PutObject`, and `If-None-Match: *` on
`CopyObject`. AWS S3 supports all three. CargoShip stores each manifest with
one of them, so that a new upload can't replace another upload's manifest and
two writers, such as two `balance` runs or a `dataset prune` and a `sync`,
can't silently overwrite each other's.

Since v0.58.0, a store that answers such a write `NotImplemented` fails it, and
CargoShip doesn't send it again without its condition. The command exits `1` with
`this S3-compatible store doesn't support conditional writes (If-None-Match / If-Match), which CargoShip requires so that two writers can't silently overwrite a manifest`,
followed by the key and the store's answer. Before, the write was sent again as
a plain `PutObject` (or, for a prune's backup, a plain `CopyObject`), and the
last writer won
([#3138](https://github.com/scttfrdmn/cargoship/issues/3138)). There is no
setting to turn this off. Use a store that supports conditional writes.

The store, or the endpoint in front of it, must also give each manifest's
`ETag` when it is read: a rewrite of the manifest is stored with `If-Match`
that ETag. Since v0.58.0, a rewrite whose read got none is refused before
anything is written, and the command exits `1` with `… the store gave no ETag
for …`: `balance --execute` that moves files and `balance --repair --execute`
that changes something, a `dataset prune` that compacts or stamps a version, a
`delete` that stamps one, and the stage annotations of `upload --dvc-auto`. A
dry run says it would be refused. A run that would store no manifest, as a
balance of a balanced upload, isn't refused. Before, the rewrite was a plain
`PutObject`, with a warning, and the last writer won
([#3150](https://github.com/scttfrdmn/cargoship/issues/3150)). So is a
`dataset prune` that deletes versions while a version it keeps was listed with
no ETag, as whether its manifest changed meanwhile can't be told, and its dry
run says the same. Two reads are of one object only when the store gave both
an ETag and the ETags are equal, and of two objects only when it gave both and
they differ: with none, on a HEAD of either, nothing tells. An ETag of only
quotes is none, and one ETag quoted in one answer and bare in another is the
same ETag. So a version's pre-v0.44.0 copy, which on a store that folds `//`
into `/` is the manifest itself, is kept: `balance` keeps it, and the chunks
it may name, and exits `1`, `balance --repair` and a `dataset prune` that
compacts the version keep it and exit `1`, deleting nothing, and a rerun of
`balance --repair` keeps it with a warning and exits `0`, as it stores
nothing. A dry run of each says so, and exits as the run does, as far as a
HEAD shows it before anything is stored. A write that
puts a manifest back, should a later step take it, is on condition of the ETag
of the manifest the command stored: when the response to that write gave none,
the command stops before the step and says so, as `balance` does before it
removes a version's pre-v0.44.0 copy, and an undo of a compaction that can't
be sent names the backup and the command that puts it back. AWS S3 gives an
ETag for every read and write.

## Resume

An interrupted upload can be resumed from its saved state. In a terminal,
`upload` offers to resume only an upload that is **at most 7 days old and at
least 1% done**; otherwise it starts a new upload. `--resume` resumes a matching
upload whatever its age or progress. See
[resuming](/guides/resuming).

The lock that keeps a second run of an upload, or a delete, out while one runs
excludes only runs under the same state directory, `~/.cargoship/state`, so
under the same home directory (`HOME`). Runs under another home directory
are not excluded until cross-host fencing
([#3112](https://github.com/scttfrdmn/cargoship/issues/3112)). That holds on
this host (another user, `sudo` with root's home directory, another
container) and on another host. Nor does the lock see a run whose
`~/.cargoship/state` was moved or removed while it ran. See
[what the lock excludes](/guides/resuming#what-the-lock-excludes).

## Budget store

- **10,000 spend records.** Past that, the oldest are folded into a
  carried-forward total for their project, so totals and burn rates don't change;
  only the per-record detail goes. See
  [where budgets are stored](/guides/cost/budgets#where-budgets-are-stored).
- **What a record counts.** One month's storage of what the upload stored, plus its
  requests, recorded once; later months aren't added
  ([#1444](https://github.com/scttfrdmn/cargoship/issues/1444)). A cost budget
  is enforced on the accrual ledger instead, which books every month (see
  [The budget gate](/guides/cost/budgets#the-budget-gate)).

## Pricing lookups

- **`restore` and `browse`** wait at most 10 seconds for the data-transfer price
  from the AWS Price List, then use the built-in table.
- **Other lookups** give up after 30 seconds, and a failed lookup isn't retried
  for 15 minutes by the same process. The budget gate of a long-running process,
  such as a `ghostship run` agent, also uses the table's price for those 15
  minutes, then tries the live price again.
- **Data transfer out** is priced at the first tier of internet egress ($0.09 per
  GB in us-east-1, for the first 10 TB a month), and the free 100 GB a month isn't
  subtracted, so the estimate errs high.

See [live pricing](/guides/cost/estimate#live-pricing).

## Names and IDs

- **Writer ID:** 1 to 63 characters from `A-Z`, `a-z`, `0-9`, `.`, `_` and `-`,
  not only dots and without `..`. `ghostship init --mint` needs 47 or fewer, so
  that the IAM user name `cargoship-writer-<id>` fits IAM's 64. Since v0.51.0 the
  IDs `fleet` and `writers` are reserved, because they name segments of a fleet's
  layout ([#1424](https://github.com/scttfrdmn/cargoship/issues/1424)).
- **Fleet base:** since v0.51.0 a fleet base (`s3://BUCKET/BASE`) with a `writers`
  segment, such as `s3://my-bucket/writers` or `s3://my-bucket/a/writers/b`, is
  refused: the control prefixes under it would fall inside a writer's data prefix,
  which that writer can write
  ([#1424](https://github.com/scttfrdmn/cargoship/issues/1424)).
- **File names** must be valid UTF-8; an upload that finds one that isn't fails,
  naming it ([#1003](https://github.com/scttfrdmn/cargoship/issues/1003)). A
  name with a control character or a carriage return, such as the `Icon\r`
  file macOS stores a folder's custom icon in, is stored under its own name.
  Since v0.55.0 every listing CargoShip makes asks S3 for the keys URL-encoded,
  because XML can't carry such a name: a plain listing fails on a control
  character, and reads a carriage return as a line feed
  ([#2610](https://github.com/scttfrdmn/cargoship/issues/2610)). An
  S3-compatible store must encode the keys when a listing asks for it, or
  ignore the request.
- **Upload ID:** the UTC date and 16 random hex digits, such as
  `20261203-9f3a6c2e1b0d4f57`. An upload made before v0.51.0 has 8, such as
  `20260721-a1b2c3d4`; both forms stay valid. A new upload refuses an ID already
  in use ([#1436](https://github.com/scttfrdmn/cargoship/issues/1436)).

## See also

- [Performance tuning](/guides/features/optimization)
- [Multi-prefix sharding](/guides/features/sharding)
- [Manifest schema](/reference/format/manifest)
- [Troubleshooting](/reference/troubleshooting)
