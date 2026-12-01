# Architecture

CargoShip is built around a streaming pipeline optimized for large-scale transfers
to S3. The design goals are no staging copy of the data on local disk, bounded
memory, and high throughput through parallelism. For a gentler walkthrough see
[How it works](/intro/how-it-works); this page is the technical reference.

## Four-stage streaming pipeline

```
Scanner → Chunker → Archiver → S3 Uploader
```

Data flows through `io.Pipe` connections between stages, so the data is never
staged on local disk and peak memory stays proportional to `chunk_size × workers`.
CargoShip does keep small state files under `~/.cargoship/` (resume state, the cost
ledger and budget store, caches).

Small uploads skip the pipeline's packing stages: with up to 1000 files, under
500 MB in total and an average under 5 MB, `upload` and `sync` use **direct
upload**, storing each file as its own uncompressed object
(see the [archive layout](/reference/format/archive-layout#direct-upload-layout)).

### Scanner (`pkg/pipeline/`)

Discovers files via `filepath.Walk` and emits file metadata downstream. Supports
filtering by pattern, size, age, and content type; optional AI file-type
detection via [Magika](/guides/features/magika) (`pkg/detection/`, batched 100
files at a time); and metadata collection for compression hints.

### Chunker (`pkg/chunking/`)

Partitions the file stream into [chunks](/intro/concepts#chunk) for parallel
upload — content-aware sizing based on compression estimation, archive-padding
awareness, and an [adaptive shard count](/guides/features/sharding) tuned to the
workload.

### Archiver

Packages each chunk into a `tar` archive and compresses it with Zstandard
(`.tar.zst`), or leaves it as a plain `.tar` when more than half its files are
already compressed. The level is chosen per chunk from its predominant content type
(from the extension, or from [Magika](/guides/features/magika) when enabled) —
high for code, moderate for documents, minimal for media — unless
`--compression-level` pins one. Stream-based; no temp files.

### S3 uploader (`pkg/aws/s3/`)

Handles multipart uploads with multi-prefix sharding, an adaptive shard count
(4–32), parallel workers, and manifest generation. The AWS SDK retries failed
requests with exponential backoff. A chunk is retried as a whole only if none of
its stream has been read yet, since a retry of a consumed stream would upload only
the remainder ([#901](https://github.com/scttfrdmn/cargoship/issues/901)).

## Key packages

| Package | Purpose |
|---------|---------|
| `pkg/pipeline/` | Pipeline orchestration and stage coordination |
| `pkg/chunking/` | Content-aware chunking and sizing |
| `pkg/aws/s3/` | S3 multipart upload, sharding, retry |
| `pkg/manifest/` | Upload manifests for retrieval |
| `pkg/multiregion/` | Multi-region load balancing and failover (**experimental**; not wired into the CLI) |
| `pkg/detection/` | Magika AI file-type detection |
| `pkg/aws/cost/` | Budget tracking and cost forecasting |
| `pkg/compression/` | Compression algorithm selection |

## Multi-prefix sharding

CargoShip distributes chunks across multiple shard prefixes (`shard-0`,
`shard-1`, …), each with its own upload workers, so the shard count mainly sets
upload concurrency: shards × 2 workers × 4 parts in flight. S3's per-prefix request
limits apply only after S3 has scaled a prefix, so new prefixes don't add request
capacity at once. The shard count is auto-tuned by file count, compressed data
size, available CPU, and a minimum-chunks-per-shard floor for load balancing. See
[Multi-prefix sharding](/guides/features/sharding).

## Memory model

Memory usage is bounded at `O(chunk_size × workers)`. Reducing chunk size or
worker count directly lowers peak memory — useful on constrained hosts.

## Manifest system (`pkg/manifest/`)

Every upload generates a [manifest](/intro/concepts#manifest) recording file paths
and S3 keys, chunk boundaries and checksums, compression metadata, and timestamps.
The manifest is what makes selective restore possible without downloading whole
archives. See the [manifest schema](/reference/format/manifest).

## See also

- [How it works](/intro/how-it-works).
- [Archive & manifest format spec](/reference/format/).
- [Multi-region (experimental)](/guides/features/multi-region).
