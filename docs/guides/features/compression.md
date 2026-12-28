# Compression & content-aware levels

CargoShip compresses every chunk with [Zstandard](https://facebook.github.io/zstd/)
(zstd) as it streams to S3 — no separate compression pass, no temp files.
Compression is content-aware: CargoShip recognizes what a file *is* and picks a
level that's worth the CPU, so it doesn't waste cycles re-compressing data that's
already compressed. Smaller objects mean lower storage cost and faster uploads.

The on-disk details (frame format, how levels are recorded in the manifest) live
in the [compression format spec](/reference/format/compression); this guide is
about using it.

## How it works

Each `tar.zst` chunk is compressed independently as it's built, which is what
lets uploads stream with [bounded memory](/intro/how-it-works). The compressed
stream is cut into independent zstd **frames**, every 16 MiB by default
(`--frame-size`; `0` turns framing off), so a restore can read just the frames
that hold the files it needs. A [direct upload](/intro/how-it-works#small-uploads-direct-mode)
isn't compressed at all: each file is stored as-is.

The compression ratio depends entirely on content: text and logs compress well,
while media, archives and encrypted data barely move. CargoShip hasn't published
ratio measurements; run [`cargoship benchmark --file`](/guides/features/benchmarking)
on a sample of your own data to see what you'll get.

## Content-aware level selection

Rather than apply one blunt level to everything, CargoShip picks a level for each
**chunk** from its content, in two steps:

1. **Compress or not.** If more than half of the chunk's files (by count) are
   already-compressed formats, judged by file extension (`.jpg`, `.mp4`, `.zip`,
   `.gz`, …), the chunk is stored as a plain, uncompressed `.tar`. An extension
   that says nothing of the format (`.dat`, `.bin`, `.tmp`, or one CargoShip
   doesn't know) is judged by content. Since v0.55.0, each of the first 8 files
   of such an extension is judged on its own first bytes, and the majority of
   those 8 decides for the rest of that extension's files, a tie counting as
   compressible ([#2812](https://github.com/scttfrdmn/cargoship/issues/2812)).
   Before, the first such file alone decided. A file with no extension is
   judged on its first bytes each time. A file of 8 MiB or more whose first
   bytes name no format can also be probed by compressing a sample of it
   ([#511](https://github.com/scttfrdmn/cargoship/issues/511)).
2. **Which level.** Otherwise the chunk's predominant content type, by bytes,
   picks the zstd level:

| Predominant content | Level |
|---|---|
| Source code | 9 |
| Text, documents | 6 |
| Unrecognized | 5 |
| Binaries | 3 |
| Images, audio, video, archives | 1 |

The content type comes from [Magika AI file detection](/guides/features/magika)
when it is enabled, which recognizes content that file extensions miss (code in
`.bin` files, misnamed or extensionless files), and from the extension otherwise.

The practical upshot: **leave levels alone and CargoShip already avoids wasting
CPU on incompressible data**. The `--compression-level` flag below overrides the
level choice.

## Overriding the level

```bash
cargoship upload ./my-data s3://my-bucket/archives/ --compression-level 9
```

`--compression-level` is an **override**, not a ceiling: passing it pins *every
compressed* chunk to that level, so content-aware level selection is off, including
the low level it gives media-heavy chunks. Step 1 still applies: a chunk that is
mostly already-compressed files is stored as plain `.tar` whatever level you pass.
Omit the flag to keep automatic per-chunk selection, which is the recommended
default.

It accepts zstd levels 1–22, and `0`, the default, for content-aware selection. Higher levels compress more but
cost more CPU, and past a point the extra compression is slower to produce than
the bandwidth it saves.

::: warning Levels map to four bands
Go's zstd implementation exposes four internal levels, so the 1–22 range
collapses into four distinct behaviors: **1–2**, **3–5**, **6–8**, and **9+**.
Level 12 and level 19 produce identical output. CargoShip prints the effective
setting at upload start so you can see which band you landed in.
:::

| Level | Speed | Good for |
|-------|-------|----------|
| 1–2 | Fastest | CPU-bound uploads, mostly-compressed data |
| 3–5 | Fast | Streaming-friendly throughput |
| 6–8 | Slower | Balanced general use, text-heavy data |
| 9+ | Slowest | Cold archives you write once |

::: tip Total time, not just ratio
The fastest level isn't always the fastest *upload*. On a slow link a higher
level can win because there's less to send; on a fast link a lower level wins
because compression is the bottleneck. If you're optimizing a repeated large job,
benchmark a couple of levels rather than guessing — see
[Performance tuning](/guides/features/optimization).
:::

## When to drop the level

For data that's already compressed — media libraries, `.zip`/`.gz` archives,
encrypted blobs — a high level just burns CPU for no gain. A low level keeps the
pipeline fast:

```bash
cargoship upload ./video-library s3://my-bucket/media/ --compression-level 1
```

Content-aware selection already stores recognized pre-compressed formats as plain
`.tar` and uses level 1 for media, so this mainly matters when your data is
incompressible *and* its extensions don't say so (encrypted blobs, unusual
formats) — otherwise omitting the flag gets you the same result without pinning
the level for everything else in the tree.


## Best practices

::: tip
- **Omit `--compression-level`** — content-aware selection already picks a high
  level for text and code and backs off on incompressible files. Passing the flag
  turns that off for the whole upload.
- **Override to 9+ only for uniformly text-heavy archives** (logs, code,
  CSV/JSON), where every chunk wants the same high level anyway.
- **Override to 1 for media and pre-compressed data** — you won't shrink it.
- **Enable [Magika](/guides/features/magika)** for mixed or misnamed content so
  detection (and level choice) is accurate.
- **Benchmark for repeated big jobs** — the best level depends on your link speed
  and CPU, not just the data.
:::

## See also

- [Compression levels (format spec)](/reference/format/compression) — how it's stored and read back.
- [Magika AI file detection](/guides/features/magika) — sharpens content-type detection.
- [Multi-prefix sharding](/guides/features/sharding) — the other half of upload throughput.
- [Performance tuning](/guides/features/optimization) — balancing compression against bandwidth.
- Reference: [Uploading & sync commands](/reference/commands/upload).
