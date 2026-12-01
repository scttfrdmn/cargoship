# Archive & Manifest Format Spec

This is the authoritative, versioned specification for the CargoShip on-disk and
on-S3 storage format. It is written for **tooling authors** — anyone building a
reader, mounting layer, verifier, or migration tool that must consume CargoShip
archives without running CargoShip itself.

The format is **open, transparent, and portable** by design. Every chunk can be
extracted with standard `tar` and `zstd`, every direct-upload object is the file
itself, and every upload is described by a gzip-compressed JSON manifest you can
parse with any language. Reading your data doesn't depend on CargoShip being
installed, with one exception: an `--encrypt-manifest` manifest needs AWS KMS to
decrypt.

::: tip This spec describes the wire format, not the CLI
For command behavior and flags, see the [Command reference](/reference/commands/upload).
For the conceptual model behind chunks and shards, see
[How it works](/intro/how-it-works). This page is the contract that governs the
bytes and JSON on S3.
:::

## The seven pages

| Page | Covers |
|------|--------|
| [Archive layout & shard keys](/reference/format/archive-layout) | The `tar`/`.tar.zst` container, the S3 key scheme (including the `writers/` segment and the direct-upload `files/` layout), upload IDs, shard assignment, and per-object S3 metadata. |
| [Compression](/reference/format/compression) | The content-adaptive zstd level table, the plain-`.tar` fallback, and how a reader detects which applies. |
| [Manifest schema](/reference/format/manifest) | Every struct in the manifest JSON — `Manifest`, `FileEntry`, `ChunkEntry`, `ShardEntry`, and all optional metadata blocks — with exact field names, types, and JSON tags. |
| [Encryption](/reference/format/encryption) | The `EncryptionMetadata` block, S3 server-side data encryption, and the KMS-envelope-encrypted manifest wrapper. |
| [Split files](/reference/format/split-files) | The `{path}.part{N}` naming and `CARGOSHIP.*` PAX records used when a single large file spans multiple chunks. |
| [Reading archives (Go)](/reference/format/library-api) | Using the `github.com/scttfrdmn/cargoship/pkg/manifest` package to parse manifests, query files, and extract from chunks. |

## Format versioning

The format version is carried in the manifest's top-level `version` field. It is
independent of the CargoShip product version. The current format version is
**2.2**.

The format is **additive**: every field is either part of the stable core or an
optional (`omitempty`) block, and the reader is version-tolerant — it parses
older manifests transparently and ignores fields it does not recognize. There is
one format, not a family of parsers; the `version` string records which optional
capabilities a given manifest may use, and would only change its major digit for
a genuinely breaking change.

| Format version | Status | Notes |
|----------------|--------|-------|
| `2.2` | **Current** — written by all current releases | Adds optional dataset-versioning identity (`dataset_id`, `version_ordinal`; `versioning` feature) on top of 2.1, and the optional `writer_id` (`writers` feature). |
| `2.1` | Readable | Added the optional random-access frame index (`format_features`, `ChunkEntry.frames`, `FileEntry.archive_offset`) on top of 2.0. |
| `2.0` | Readable | Core format. |

The version constant is defined in the source as:

```go
const (
	// ManifestVersion is the current manifest format version.
	ManifestVersion = "2.2"

	// FormatFeatureFrames marks a manifest whose chunks carry a random-access
	// frame index (#436).
	FormatFeatureFrames = "frames"

	// FormatFeatureVersioning marks a manifest carrying dataset-versioning
	// identity (dataset_id, version_ordinal; #521).
	FormatFeatureVersioning = "versioning"

	// FormatFeatureWriters marks a writer-isolated upload (writer_id set;
	// objects under writers/<id>/; #520).
	FormatFeatureWriters = "writers"
)
```

### Optional blocks

Every non-core field is `omitempty` in the JSON — a manifest that uses none of
these serializes to just its core fields plus the `version` string. The additive
blocks are:

- `format_features`, `chunks[].frames`, `files[].archive_offset` — the 2.1
  random-access frame index (see [Compression](/reference/format/compression))
- `encryption` — [`EncryptionMetadata`](/reference/format/encryption)
- `deduplication` — `ManifestDeduplication`
- `version_info`, `git_metadata`, `dvc_compatibility`, `dvc_pipeline` — dataset and pipeline provenance
- `previous_manifest_id`, `sync_type`, `deleted_paths` — incremental sync chaining
- `dataset_id`, `version_ordinal` — dataset versioning (2.2; see [dataset versioning](/guides/inspecting))
- `writer_id` — writer isolation (the `writers` feature; see [Writer segment](/reference/format/archive-layout#writer-segment))
- `checksum_algorithm` — the hash used for chunk and per-file checksums (`sha256`)
- Per-file split fields (`offset`, `length`, `part_index`, `total_parts`) and DVC/dedup fields

### Compatibility rules for readers

::: info Reader contract
A conformant reader **must** follow these rules to remain forward-compatible.
:::

1. **Ignore unknown fields.** New optional fields may be added within a major
   version. A `2.x` reader must not fail on fields it does not recognize, and
   must still parse an older manifest (e.g. one without `format_features`).
2. **Treat absent optional blocks as "feature not used."** `encryption`,
   `deduplication`, and the DVC/Git blocks are pointers that are omitted when
   unused. Their absence is normal, not an error.
3. **Branch on `version` only for major changes.** Within `2.x`, behavior is
   additive. A future `3.0` would signal a breaking change and warrant explicit
   handling. CargoShip itself refuses a manifest whose major version is newer
   than it reads (since v0.43.0), with "upgrade cargoship", instead of misreading
   it.
4. **Do not assume compression from the manifest alone.** A chunk may be a plain
   `.tar` even when the manifest's top-level `compression_type` is `zstd`. See
   [Compression](/reference/format/compression) for the authoritative per-chunk
   signal (the key extension and the object's stored size).

## Stability guarantees

- The `tar` + `zstd` container and the `uploads/{upload-id}/shard-{n}/chunk-{m}`
  key scheme (with the optional `writers/{id}/` segment, and `files/` for direct
  uploads) are stable and extractable with standard tooling. Readers must take
  each key from the manifest rather than rebuild it: layouts written by earlier
  releases differ in places (see
  [Keys written by earlier releases](/reference/format/archive-layout#keys-written-by-earlier-releases)).
- The `version` field governs format compatibility; new minor additions are
  backward compatible and clients ignore unknown fields.
- CargoShip **reads** all historical format versions; it **writes** the current
  version (`2.2`).

## Next

Start with the [Archive layout & shard keys](/reference/format/archive-layout) —
it defines the object names and container that every other page builds on.
