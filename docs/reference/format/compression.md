# Compression

CargoShip compresses chunks with **Zstandard (zstd)**, choosing the level per
chunk from the content types of the files inside it. Chunks dominated by
already-compressed data skip zstd entirely and ship as a plain `.tar`. This page
defines the level table, the per-chunk decision, and how a reader determines
what actually happened.

## Content-adaptive levels

CargoShip classifies each file into a content type from its extension (and, when
available, an AI-detected type — see below), then maps that type to a zstd level.
The internal `compression.Level` values are:

```go
const (
	LevelFastest Level = 1
	LevelFast    Level = 3
	LevelDefault Level = 5
	LevelBetter  Level = 7
	LevelBest    Level = 9
)
```

`LevelBest` (9) maps to zstd's `SpeedBestCompression`. The default content-aware
mapping:

| Content type | Level | Constant | Rationale |
|--------------|-------|----------|-----------|
| Code (`.go`, `.py`, `.js`, `.ts`, `.java`, `.c`, `.rs`, …) | 9 | `LevelBest` | Highest text redundancy — best ratio. |
| Documents (`.pdf`, `.docx`, `.xlsx`, `.pptx`, `.rtf`, …) | 6 | — | Good compression on text-heavy formats. |
| Text (`.txt`, `.md`, `.log`, `.csv`, `.ini`, `.conf`, …) | 6 | — | Good compression, high redundancy. |
| Binary (`.exe`, `.dll`, `.so`, `.bin`, `.o`, `.class`, …) | 3 | `LevelFast` | Moderate benefit; keep it cheap. |
| Images (`.jpg`, `.png`, `.gif`, `.webp`, …) | 1 | `LevelFastest` | Already compressed. |
| Video (`.mp4`, `.mkv`, `.mov`, `.webm`, …) | 1 (algorithm `none`) | `LevelFastest` | Already compressed; compression skipped. |
| Audio (`.mp3`, `.flac`, `.aac`, `.ogg`, …) | 1 (algorithm `none`) | `LevelFastest` | Already compressed; compression skipped. |
| Archives (`.zip`, `.gz`, `.7z`, `.tar`, `.rar`, …) | 1 (algorithm `none`) | `LevelFastest` | Already compressed; recompression skipped. |
| Unknown / default | 5 | `LevelDefault` | Safe middle ground. |

::: info Levels 6 and 5 have no named constant
Documents and text use level `6`, and the default is `5` (`LevelDefault`). The
named constants (`LevelFastest`/`Fast`/`Default`/`Better`/`Best` = 1/3/5/7/9)
cover the common points; intermediate levels are used directly as integers.
:::

::: info The encoder has four speeds
The zstd encoder CargoShip uses ([klauspost/compress](https://github.com/klauspost/compress))
offers four compression speeds, so a level selects one of them:

| Level | Encoder speed |
|-------|---------------|
| 1, 2 | `SpeedFastest` |
| 3, 4, 5 | `SpeedDefault` |
| 6, 7, 8 | `SpeedBetterCompression` |
| 9 and above | `SpeedBestCompression` |

So the "unknown" level 5 compresses like level 3, and `--compression-level 19`
or `22` compresses exactly like `9`. A reader needs none of this: every speed
writes standard zstd frames.
:::

### AI-assisted classification (Magika)

When CargoShip's optional Magika file-type detection is enabled, the detected
type is stored in `FileEntry.Metadata["magika_type"]` and takes **priority** over
the extension when picking a content type. This catches misnamed files and files
with no extension (e.g. source code in a `.bin` file). If no Magika type is
present, classification falls back to the extension. Either way the result is one
of the content types in the table above.

## The per-chunk plain-`.tar` decision

Compression is decided per chunk, not per file. While archiving a chunk,
CargoShip counts compressible vs. already-compressed files:

- If **more than half** the files are compressible, the whole chunk is written as
  `tar → zstd` at the level chosen from the chunk's content mix, and the object
  is named `.tar.zst`.
- Otherwise zstd is skipped: the tar stream is written raw and the object is
  named `.tar`.

A file counts as "already compressed" when its estimated compression benefit is
low — images, video, audio, and archives fall below the threshold, so a chunk
made mostly of those ships uncompressed.

That is judged by extension, except for one that says nothing of the format:
`.dat`, `.bin`, `.tmp`, or one CargoShip doesn't know. Since v0.55.0, each of
the first 8 files of such an extension is judged on its first bytes (a known
compressed format's signature), and the majority of those 8, a tie counting as
compressible, decides for the rest of that extension's files
([#2812](https://github.com/scttfrdmn/cargoship/issues/2812)). Before, the
first such file alone decided for every file with its extension. A file with no
extension is judged on its first bytes each time. A file of 8 MiB or more whose
first bytes name no format can also be probed by compressing a sample of it
([#511](https://github.com/scttfrdmn/cargoship/issues/511)). The same data can
therefore be stored as `.tar.zst` by one release and as `.tar` by another; a
reader goes by the object's name and metadata either way (below).

## What the manifest and metadata report

The manifest's top-level compression fields summarize the upload. They don't
describe every chunk:

- `compression_type` — e.g. `"zstd"`
- `compression_level` — the zstd level **most of the upload's compressed chunks**
  were compressed at (on a tie, the lowest of those levels). With
  `--compression-level N` every compressed chunk uses `N`; with content-aware
  selection (the default) each chunk's level suits its content, so other chunks
  may differ. `0` when no chunk was compressed: a direct upload, or one whose
  chunks are all plain `.tar`.
- `compression_ratio` — the chunks' stored bytes over their files' bytes, the sum
  of `compressed_size` over the sum of `uncompressed_size` (`0.27` means stored
  at 27% of the original size). It is `1.0` for an upload with no chunks, whose
  files are stored as they are, and can be a little over `1.0` when nothing
  compressed, from tar headers and padding.

::: warning Before v0.51.0 these were placeholders
Every manifest written before v0.51.0 records `compression_level` `3` and
`compression_ratio` `1.0`, whatever the upload did
([#1447](https://github.com/scttfrdmn/cargoship/issues/1447)). A reader treats
that pair as **unknown**: compute the ratio from the chunks' `compressed_size` and
`uncompressed_size`, and report the level as not recorded. CargoShip's `info` and
`list` do that.
:::

::: warning Do not decide decode strategy from the top-level fields or S3 headers
Both the manifest's top-level `compression_type` and the `cargoship-compression`
S3 object header report `zstd` even for a chunk that was written as a plain
`.tar`. To decode a specific chunk correctly, use — in order of reliability:

1. **The chunk key's extension**: `.tar.zst` = zstd-wrapped, `.tar` = raw tar.
2. **Magic bytes**: a zstd frame starts with `0x28 0xB5 0x2F 0xFD`.
3. **Try/fallback**: attempt zstd-decode; if the stream is not a zstd frame,
   read it as raw tar.

A per-chunk `CompressionType` in the manifest, when present, is the most specific
field-level signal, but the key extension is always definitive.
:::

## Random-access frame index (format 2.1)

By default the archiver cuts each compressed chunk's zstd stream into
independently decodable frames — a new frame once 16 MiB of uncompressed bytes
have accumulated (`upload --frame-size N` changes the size, to at least 64 KiB;
`0` writes a single frame) — and records a **frame index** in the manifest. A reader can then fetch
and decode just the frames that hold one file, instead of the whole chunk. A
single-frame chunk (`--frame-size 0`, a plain `.tar` chunk, or a pre-2.1 archive)
has no index, so restoring one file from it means reading the whole object.
Chunks of one upload can differ in frame size: a state saved by v0.51.1 or
earlier can record a size below 64 KiB, and a resume of it frames the chunks it
stores at 16 MiB ([#2100](https://github.com/scttfrdmn/cargoship/issues/2100)).
A reader takes each chunk's frames from that chunk's own index.

**A file of any size may span frames.** The archiver cuts a frame wherever it
fills: at a file boundary, and since v0.24.4 *mid-entry* too, rather than
emitting one unseekable multi-GB frame
([#502](https://github.com/scttfrdmn/cargoship/issues/502)). So a large file spans many
frames, and a file smaller than `--frame-size` straddles a cut when the frame
fills while it is written. A mid-entry cut ends a complete, valid frame — a zstd
frame boundary need not align with a tar block — so readers are unaffected except
that retrieving such a file means fetching the *range* of frames its bytes
occupy. The procedure below locates frames by the byte range of the file's tar
header and data; never
assume one frame holds a file
([#3140](https://github.com/scttfrdmn/cargoship/issues/3140)).

The index lives in three additive fields (all `omitempty`):

- `format_features` — contains `"frames"` when any chunk carries a frame index.
  Since format 2.3 `required_features` does too: `frames` is a
  [must-understand feature](/reference/format/#format-features).
- `chunks[].frames[]` — per frame: `compressed_offset`, `compressed_size` (its
  byte range within the chunk object, for a ranged `GET`), `uncompressed_offset`,
  and `uncompressed_size` (its span in the tar stream).
- `files[].archive_offset` — the byte offset of the file's data within the
  uncompressed tar stream (right after its tar header). `0` or absent is no
  usable offset: a tar header always comes first, so a real data start is never
  `0`. A duplicate ([#970](https://github.com/scttfrdmn/cargoship/issues/970)) has none, nor,
  since v0.42.0, does a file a balance moved. A nonzero offset need not be the
  file's: a balance before v0.42.0 kept a moved file's offset into the tar of
  the chunk it left ([#903](https://github.com/scttfrdmn/cargoship/issues/903)). So a reader takes it only
  by the rule below.

Each frame also carries `checksum` — the SHA-256 (hex) of its **compressed**
bytes, i.e. exactly what a ranged `GET` of
`[compressed_offset, compressed_offset+compressed_size)` returns.

To read a single file with the index: **a frame read is a shortcut. Take it only
when all of these hold, and otherwise walk the tar.**

1. Let *len* be the part's `length` for a split part (`total_parts` above `1`)
   that records one, and the file's `size` otherwise.
2. The frames fully cover `[archive_offset-512, archive_offset+len)`, the file's
   tar header and its data: the frames that overlap it follow one another with
   no gap, the first starts at or before `archive_offset-512`, and the last ends
   at or after `archive_offset+len`.
3. The 512-byte header that ends at `archive_offset` names the file: its `path`,
   or for a split part `{path}.part{N}`, where `N` is its `part_index`.
4. The header's size field isn't `0`, unless *len* is `0`. A `0` for a file
   that isn't empty may be a size in a PAX record, which the 512 bytes don't
   hold, so the walk reads it.

An `archive_offset` of `0`, or none, fails 2, and a stale one (above) fails 2
or 3. For the read, take each frame that overlaps the range, in order (one or
several, whatever the file's size), and ranged-`GET` its
`[compressed_offset, compressed_offset+compressed_size)`;
**verify the fetched bytes against the frame's `checksum` before decoding**;
zstd-decode each frame on its own and join them in order; check 3 and 4 on the
joined bytes; and slice them at `archive_offset` minus the first frame's
`uncompressed_offset` for *len* bytes
([#3140](https://github.com/scttfrdmn/cargoship/issues/3140)).

A header that names the file with a size that is neither *len* nor `0` means the
archive holds other bytes than the manifest records, as for a file that changed
while a release before [#910](https://github.com/scttfrdmn/cargoship/issues/910) uploaded it: fail the
file. CargoShip's restore fails it as an integrity error
([#2646](https://github.com/scttfrdmn/cargoship/issues/2646)).

Frames tile the object contiguously, each begins with the zstd magic
`0x28 0xB5 0x2F 0xFD`, and each `checksum` matches its bytes — all three of
which `cargoship verify --deep` checks. Readers without frame support decode the
whole (concatenated-frame) stream exactly as before.

To walk the tar, decode the whole chunk the file's `s3_key` names and walk it to
the file's member, by the name in 3. Fail the file when no member has that
name, and when the member's size isn't *len*: the archive holds other bytes
than the manifest records.

A duplicate has no member of its own. Its `s3_key`, `chunk_id` and `shard_id`
are its original's, as `original_s3_key`, `original_chunk_id` and
`original_shard_id` record, only when it records a `duplicate_of_hash` and
v0.24.3 or later wrote the manifest ([#481](https://github.com/scttfrdmn/cargoship/issues/481)). Even then
the upload sets them only when it finds its original stored, and a duplicate it
doesn't set has the scan's empty `s3_key`. An empty `s3_key` names no chunk, so
the duplicate's chunk is unknown: fail that file, loudly. Otherwise its member, in
the chunk its `s3_key` names, is a regular file of the duplicate's `size` whose
SHA-256 is its `duplicate_of_hash`, or its `checksum` when it records no
`duplicate_of_hash`. CargoShip hashes each member of that size to find it, and
fails the file when none matches
([#970](https://github.com/scttfrdmn/cargoship/issues/970)).

CargoShip's own restore (`SelectiveExtractor.BatchRestore`) takes the shortcut
more narrowly. It never takes it for a split part or a duplicate, and fetches a
frame only when that one frame holds all of the file's data,
`[archive_offset, archive_offset+size)`. Since v0.51.0
([#1427](https://github.com/scttfrdmn/cargoship/issues/1427)) it slices that frame only where the 512
bytes before the data, in that frame, are a tar header that names the file. It
walks the tar when the header is in an earlier frame or names another member,
and when its size field is `0` for a file that isn't empty. A header that names
the file with another size fails that file, as an integrity error
([#910](https://github.com/scttfrdmn/cargoship/issues/910), [#2646](https://github.com/scttfrdmn/cargoship/issues/2646)).
For a file that spans frames, too, it reads the whole chunk, and finds the
member by the file's `path`, or a duplicate's by content.

On that walk, with verification on, a member whose bytes don't match the
file's checksum fails only that file, as an integrity error. The walk has read
the member in full, so it goes on to the chunk's other files
([#3165](https://github.com/scttfrdmn/cargoship/issues/3165)). A member whose
size isn't *len*, or whose type isn't a regular file's, fails only its file too
where something proves every file the walk restores from the chunk: its own
checksum, or the chunk's. The walk skips that member by its header and goes on.
If the header was the corrupt part, a file past it can only fail its proof, and
is never restored with another file's bytes. Where something doesn't prove
every file, such a member stops the walk there. A duplicate of a file whose
bytes don't match its checksum fails with it, named. A file or a duplicate
refused for what is at its path, as a directory made there during the restore,
fails alone too, and the member is still read for the other duplicates. The
first three files a walk fails this way are reported one by one, and the rest
together, with their count, up to three of their names, and the first one's
cause. The walk also stops where the stream itself breaks, as a header that
claims more bytes than the stream holds
([#985](https://github.com/scttfrdmn/cargoship/issues/985)) breaks it at the
next member. The files a stopped walk hasn't restored fail with what stopped
it: those from where it stopped on in the chunk, and those before it still
held for the chunk's checksum. They are reported together, with their
count and up to three of their names, so one broken chunk doesn't crowd out the
others' errors. The files restored before it stay restored. Before that fix, a
member of the wrong size stopped every walk, and those files failed with its
error, counted with it and unnamed. A member of a file the restore didn't ask
for is skipped by its header, unchecked.

A file whose `s3_key` is empty it fails, named, before it fetches anything,
with or without `--no-verify`: the manifest records no object for it, so no data
is known to hold it. That is decided first, whatever is at the file's path:
`--skip-existing` doesn't keep it, and a file there doesn't refuse the restore.
The restore's pre-flight and `--dry-run` say the same, and its other files are
restored ([#3163](https://github.com/scttfrdmn/cargoship/issues/3163)). Before that fix, it read such a
file as a direct upload's object, at the key the read prefix alone names, and
under `--no-verify` wrote whatever object was there as the file.

## Content-integrity contract (for readers and mount layers)

A reader — including a random-access mount layer such as
[lith](https://github.com/scttfrdmn/lith) — should verify bytes against the
manifest's strong hashes rather than a weak witness like an S3 ETag (a multipart
ETag is not a content hash). The manifest records SHA-256 (hex; the algorithm is
`checksum_algorithm`) at three granularities, all optional:

| Granularity | Field | Attests | Use for |
|---|---|---|---|
| Whole file | `files[].checksum` | the file's full content | verifying a reassembled file |
| Whole object | `chunks[].checksum` | the entire chunk object | `verify --deep`, full-object fetches |
| Per frame | `chunks[].frames[].checksum` | one frame's compressed bytes | **incremental verification of a ranged fetch** |

Per-frame checksums are the granularity a streaming/mount reader wants: fetch a
frame's byte range, verify it against `frames[].checksum`, then decode — so a
changed or hostile endpoint is caught at the range level without downloading the
whole object.

**Fallbacks.** These fields are additive and may be absent:
- A chunk without `frames` (a single-frame chunk, or any pre-2.1 archive) has no
  per-frame hashes; verify at whole-file or whole-object granularity instead.
- An archive may lack `files[].checksum` — either written before per-file checksums
  existed, or (v0.27.0–v0.38.0) a framed chunk, where they were skipped for upload
  throughput. `verify --deep` then falls back to the chunk's own digest and reports
  those files as *covered by chunk digest*: a pass that proves the bytes at chunk
  granularity. Only when nothing vouches for the bytes — no per-file checksum, no
  usable chunk digest, or an unrecomputable `checksum_algorithm` — are they
  *unverifiable*, which fails. A reader must decide its own policy for that case.

## Manifest compression (separate concern)

The manifest object itself is compressed with **gzip**, not zstd, when stored as
`manifest.json.gz`. This is independent of chunk compression. Decompress the
manifest with `gzip`/`zcat`. See
[Archive layout](/reference/format/archive-layout#the-manifest-object).

## Reader guidance

- Branch on the chunk key extension to pick a decoder; keep a raw-tar fallback.
- Do not assume a uniform level across chunks — each chunk was compressed at the
  level appropriate to its own content.
- Treat `compression_ratio` as an upload-wide statistic, not a per-chunk value;
  per-chunk sizes are in each `ChunkEntry` (`uncompressed_size` /
  `compressed_size`).
- Read `compression_level` `3` with `compression_ratio` `1.0` as unknown: a writer
  before v0.51.0 recorded that pair for every upload.
