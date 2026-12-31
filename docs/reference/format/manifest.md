# Manifest schema

The manifest is a single JSON document describing an entire upload: every file,
which chunk and shard holds it, the chunks themselves, per-shard rollups, and
optional metadata blocks for encryption, deduplication, and DVC/Git provenance.
It is the source of truth for every read operation.

This page documents the schema by its Go source structs, exactly as serialized.
Field names, types, and JSON tags below match
`pkg/manifest/types.go` and are the authoritative reference for a manifest
reader in any language.

## Serialization

- **Encoding:** JSON, pretty-printed (`json.MarshalIndent` with two-space
  indent).
- **Compression:** optionally gzip — `manifest.json` (plain) or
  `manifest.json.gz` (gzip). Decompress `.gz` with gzip, **not** zstd.
- **Encryption:** optionally KMS-envelope-encrypted into a
  `manifest.encrypted.json[.gz]` wrapper — see
  [Encryption](/reference/format/encryption).
- **Version:** the top-level `version` is `"2.3"` for current uploads; the
  reader is additive/version-tolerant and still parses older manifests. See
  [format versioning](/reference/format/#format-versioning). A reader refuses a
  manifest whose `required_features` names a feature it doesn't know; see
  [format features](/reference/format/#format-features).

::: info Timestamps
All time fields serialize as RFC 3339 / ISO 8601 strings (Go `time.Time`), e.g.
`2026-07-21T12:34:56Z`.
:::

::: tip Machine-checkable schema
A JSON Schema (draft-07) for this manifest ships in the repo at
[`pkg/manifest/schema.json`](https://github.com/scttfrdmn/cargoship/blob/main/pkg/manifest/schema.json)
and is embedded as `manifest.SchemaJSON`. It is **drift-checked in CI** against
the Go structs below (`TestSchemaMatchesStructs`), so the schema, the structs,
and this page cannot silently diverge. Tooling authors can validate manifests
against it in any language. An [independent-reader test](https://github.com/scttfrdmn/cargoship/blob/main/pkg/manifest/independent_reader_test.go)
proves a manifest and a file can be read with only `gzip`, `json`, `tar`, and
`zstd` — no CargoShip code.
:::

## `Manifest` (top level)

```go
type Manifest struct {
	// Version of the manifest format (for future compatibility)
	Version string `json:"version"`

	// Upload metadata
	UploadID    string    `json:"upload_id"`    // Unique upload session ID (timestamp-random)
	CreatedAt   time.Time `json:"created_at"`   // When upload started
	CompletedAt time.Time `json:"completed_at"` // When upload finished

	// Source information
	SourcePath string `json:"source_path"` // Original local path that was uploaded
	Hostname   string `json:"hostname"`    // Machine that performed the upload

	// SourceLink is the path the source was given as when it was a symbolic
	// link to a directory (#1359). upload and sync follow such a link, as
	// `find -H` does, and SourcePath is then the directory it resolved to: the
	// one the files were read from, the one their paths sit under, and the one
	// sync matches earlier versions on. A sync whose link now points elsewhere
	// warns, using this field. Omitempty and inert: absent when the source was
	// a directory, and on every manifest written before v0.48.0.
	SourceLink string `json:"source_link,omitempty"`

	// Sync information (Issue #148)
	PreviousManifestID string `json:"previous_manifest_id,omitempty"` // For version chain in incremental syncs
	SyncType           string `json:"sync_type,omitempty"`            // "full" or "incremental" (empty = full for backwards compat)

	// Dataset versioning (Issue #521). DatasetID names the version chain this
	// upload belongs to — it defaults to the chain root's UploadID (see
	// DatasetIDOf), so every version of a dataset shares one ID. VersionOrdinal is
	// this version's 1-based position in the chain. Both are omitempty and inert:
	// a manifest without them (a legacy upload, or a user who never uses the
	// `dataset` commands) behaves exactly as before; DatasetIDOf derives the
	// identity lazily for legacy manifests.
	DatasetID      string `json:"dataset_id,omitempty"`
	VersionOrdinal int    `json:"version_ordinal,omitempty"`

	// Writer isolation (Issue #520). WriterID names the agent/host that produced
	// this upload in a shared bucket; when set, the upload's objects live under a
	// `writers/<writer_id>/` key segment (see pipeline.WriterPrefix) so a fleet
	// sharing one bucket/prefix never collides. Advisory attribution only: the key
	// path is authoritative for location, and WriterID is deliberately NOT bound
	// into the manifest encryption scheme (CSH-SEC-004) so relocation (#335) still
	// works. Omitempty and inert — a manifest without it is a legacy single-writer
	// upload and behaves exactly as before.
	WriterID string `json:"writer_id,omitempty"`

	// Paths removed in this incremental version relative to its predecessor
	// (Issue #555). Recorded only when the upload was run with delete tracking.
	// The chain-merge (ResolveEffective) treats these as tombstones so a file
	// deleted in a later version is dropped from the reconstructed dataset.
	// Absent on pre-#555 manifests (treated as "no deletes").
	DeletedPaths []string `json:"deleted_paths,omitempty"`

	// TrackDeletes records whether the sync that wrote this version records
	// the files deleted from its source (#1757): true for `sync
	// --track-deletes` and `ghostship run --track-deletes`, false for one
	// without. Nil on an upload that isn't a sync and on every manifest
	// written before v0.52.0: not known. Omitempty and inert; a reader that
	// doesn't know it ignores it.
	TrackDeletes *bool `json:"track_deletes,omitempty"`

	// ReplacesManifestID is the version a full version written in place of
	// an incremental one continues (#1890). Such a version builds on
	// nothing, so this says which line of the dataset it continues, for
	// `dataset prune`. A sync records the HEAD it replaced only when that is
	// the dataset's only head; a fleet cycle's full version records the
	// writer's own last version, as its manifest cache names it, or, when
	// the cycle read its versions from S3, the version it replaced only when
	// that is the dataset's only head.
	// Empty on any other version, when the version isn't known (a forked
	// dataset, a cache entry at an older schema), and on every manifest
	// written before v0.52.0. Omitempty and inert; a reader that doesn't
	// know it ignores it.
	ReplacesManifestID string `json:"replaces_manifest_id,omitempty"`

	// NotBefore is the earliest time a read by date counts this version as
	// made, when that is later than its CreatedAt (since v0.57.0): `dataset
	// prune` records it on a kept version it doesn't compact when it removes
	// the version that one continues, `delete` on a full version when it
	// deletes the version that one replaced, and a writer on a full version
	// it stores, the time the version it replaced counts from. Omitted when
	// zero; see below.
	NotBefore time.Time `json:"not_before,omitzero"`

	// RebalanceCheck records that a check of this manifest's balanced files
	// ran (#1940). Nil on a manifest no check marked, and on every manifest
	// written before v0.52.0. Omitempty; see below.
	RebalanceCheck *RebalanceCheck `json:"rebalance_check,omitempty"`

	// Compaction records that dataset prune stored this manifest as the
	// compaction of its version (since v0.55.0). Nil on any other manifest,
	// and on a compaction stored before v0.55.0. Omitempty; see below.
	Compaction *CompactionRecord `json:"compaction,omitempty"`

	// SourceFoldsCase records whether the filesystem the files were read
	// from opens a name under another case as the same file (#2297): true
	// on a source that ignores case, false on one that keeps it, or whose
	// scan found a directory holding two names equal but for case or
	// Unicode normalization. Nil when
	// the upload couldn't tell, and on every manifest written before
	// v0.54.0. Omitempty and inert; see below.
	SourceFoldsCase *bool `json:"source_folds_case,omitempty"`

	// S3 location
	Bucket string `json:"bucket"` // S3 bucket name
	Prefix string `json:"prefix"` // S3 prefix (key prefix)
	Region string `json:"region"` // AWS region

	// Statistics
	TotalFiles  int64 `json:"total_files"`  // Total number of files
	TotalBytes  int64 `json:"total_bytes"`  // Total uncompressed size
	TotalChunks int   `json:"total_chunks"` // Total number of chunks (archives)
	ShardCount  int   `json:"shard_count"`  // Number of S3 prefix shards

	// Compression
	CompressionType  string  `json:"compression_type"`  // "zstd", "gzip", etc.
	CompressionLevel int     `json:"compression_level"` // Compression level used
	CompressionRatio float64 `json:"compression_ratio"` // Actual compression ratio achieved

	// ChecksumAlgorithm names the hash used for chunk (and per-file) checksums,
	// e.g. "sha256" (#271). Empty on manifests written before checksum capture
	// existed; verify --deep treats those as unverifiable rather than assuming.
	ChecksumAlgorithm string `json:"checksum_algorithm,omitempty"`

	// FormatFeatures lists the optional format capabilities present in this
	// manifest, e.g. "frames" when chunks carry a random-access frame index
	// (#436). Absent/empty means none; readers must ignore features they do not
	// recognize. It is advisory — the presence of the underlying fields
	// (ChunkEntry.Frames, FileEntry.ArchiveOffset) is authoritative.
	FormatFeatures []string `json:"format_features,omitempty"`

	// RequiredFeatures lists the features in FormatFeatures that a reader must
	// understand to read this manifest correctly (format 2.3, #1504): frames,
	// direct and encrypted-manifest today. A reader refuses a manifest that
	// requires a feature it doesn't know ("this archive needs a newer
	// cargoship"). ToJSON adds each one the manifest uses, so a writer needn't.
	RequiredFeatures []string `json:"required_features,omitempty"`

	// Encryption (Issue #163)
	Encryption *EncryptionMetadata `json:"encryption,omitempty"` // Encryption configuration if enabled

	// Deduplication (Issue #108)
	Deduplication *ManifestDeduplication `json:"deduplication,omitempty"` // Deduplication metadata if enabled

	// DVC integration (Issue #172) — all omitempty for v1.0 backward compatibility
	VersionInfo      *VersionInfo      `json:"version_info,omitempty"`      // Dataset version and experiment metadata
	GitMetadata      *GitMetadata      `json:"git_metadata,omitempty"`      // Git repository state at upload time
	DVCCompatibility *DVCCompatibility `json:"dvc_compatibility,omitempty"` // DVC remote compatibility settings
	DVCPipeline      *DVCPipeline      `json:"dvc_pipeline,omitempty"`      // DVC pipeline provenance (Issue #185)

	// Files - array of all files with their locations
	Files []FileEntry `json:"files"`

	// UnstoredFiles is, in a compaction (since v0.55.0), the entries with
	// no stored copy of the versions it merged that the rule for a rename
	// only in case still counts. No reader lists, verifies or restores
	// them. Omitempty; see below.
	UnstoredFiles []FileEntry `json:"unstored_files,omitempty"`

	// Chunks - array of all chunks with their metadata
	Chunks []ChunkEntry `json:"chunks"`

	// Shards - array of shard information
	Shards []ShardEntry `json:"shards"`
}
```

::: tip `compression_type` / `compression_level` / `compression_ratio` are upload-wide
They summarize the upload, not each chunk. `compression_level` is the level most
compressed chunks used (`0` when none was compressed), and `compression_ratio` is
the chunks' stored bytes over their files' bytes. A chunk of already-compressed
data can ship as a plain `.tar` even when `compression_type` says `zstd`. Before
v0.51.0 every manifest recorded the placeholders `3` and `1.0`; read that pair as
unknown. See [Compression](/reference/format/compression#what-the-manifest-and-metadata-report).
:::

::: tip `source_path` and `source_link` (since v0.48.0)
`source_path` is always the directory the files were read from, and every
`path` sits under it. When the source was given as a symbolic link to a
directory (`cargoship sync /data/latest …`, with `latest` → `run-43`),
`source_path` is the resolved directory (`/data/run-43`) and `source_link` is the
link as given (`/data/latest`). Since v0.53.0 a source given on Windows as a
junction or a volume mount point is recorded the same way
([#2235](https://github.com/scttfrdmn/cargoship/issues/2235)). `sync` matches earlier versions of a dataset on
`source_path`, so a dataset belongs to the directory, not to the link. The field
is optional: a reader that doesn't know it loses nothing, and a manifest without
it (every one written before v0.48.0, and any whose source was a directory) reads
exactly as before.

Since v0.52.0 `source_path` is recorded cleaned, the form the `path`s under it
take ([#1782](https://github.com/scttfrdmn/cargoship/issues/1782)). A reader
relates a `path` to `source_path` as recorded and, when it isn't under it, with
both cleaned. A `ghostship run` agent before v0.52.0 recorded a relative or unclean
root as written (`./data`, with its files under `data/`), and that manifest reads
as one of the cleaned root, `data`. That is still a relative root, another than
`/srv/data`: a chain with versions of each records two roots, which restore and
`dataset prune` refuse. So an agent since v0.52.0 that backs up
`/srv/data` uploads a full version of the dataset, at its next change, rather than
build on such a version.
:::

::: tip `source_folds_case` (since v0.54.0)
Whether the source's filesystem ignores case: `true` on macOS's APFS and on
NTFS, which ignore case by default, and `false` on Linux's filesystems and on a
case-sensitive APFS volume. An upload or sync finds out by looking up one name
of the source directory with its ASCII letters' case swapped. When no name of
the directory holds an ASCII letter, as in one that holds only `2024/` and
`2025/`, it reads the names of the directories in it, breadth first, up to 256
names in 16 directories. It writes nothing. The field is absent when no name it
read holds an ASCII letter.

A filesystem can ignore case at the root and keep it in a directory below it:
a Samba share of a filesystem that keeps case, a directory that WSL made case
sensitive, or a case-sensitive volume mounted inside the source. Such a
directory can hold both the file `dir` and the directory `Dir/`. So when the
scan finds a directory that holds two names equal as `verify` compares them
(below), the version records `false`, whatever the probe found. That covers
`dir` beside `Dir`, and also `straße` beside `strasse` and a name in NFD
beside its NFC form, which NTFS keeps apart. One such pair in any directory
makes the whole version record `false`. The scan compares each name a directory
holds with the names beside it, including the name of an excluded directory and
of one it can't read, but it reads no name inside such a directory. A version
whose only change is deletions records what the merged view of the chain it
builds on does (below).

A reader uses it when it merges a chain. A newer version's file hides an older
version's entries at the paths above and below it
([#2195](https://github.com/scttfrdmn/cargoship/issues/2195)). When the newer
version records `true`, the paths are compared by their ASCII letters without
case ([#2297](https://github.com/scttfrdmn/cargoship/issues/2297)): the file `dir`
hides an older `Dir/x.dat`, and files under `Data/` hide an older file `data`.
On a source that keeps case those are two paths, and both stay. Letters beyond
ASCII are compared as recorded, since filesystems that ignore case don't all
fold them alike.

The whole path is compared, root included, and only the newer version's value
decides. So under `--allow-mixed-roots`, a newer version whose source ignores
case hides an older version's file at the same path without case, even one
whose own root keeps case
([#2796](https://github.com/scttfrdmn/cargoship/issues/2796)). For example, a
version uploaded from macOS at `/data` that holds the file `/data/dir` hides
`/Data/dir/x` of a version uploaded from Linux at `/Data`, a file in a real
directory of another root. The latest version then omits that file without a
word, and `restore --version` of the older version still finds it. A merged view
records one root and one value for all its entries, so it can't say which root
and value each entry came from, and the merge can't tell such a file from one
the newer version replaced.

The merged view of a chain records what its newest version records, except
that it records `false` when a version the view holds a file of records `false`.
A version that records nothing, as each written before v0.54.0, defers to the
newest. So when a version excludes a directory in which an older version found
a pair, the older version's files are still compared exactly. And `verify` of
an upgraded dataset still fails a `Dir/x.dat` that a sync before v0.54.0 kept
beside `dir`. The view's value is only what `verify` compares by; the merge
itself hides older entries by each newer version's own value. A compaction a
`dataset prune` writes is the view, so it records `false` while it holds a file
of a version that does.

When the view `verify` checks records `true`, it fails one that holds `dir`
beside `Dir/x.dat`. It compares names as a restore to a destination that
ignores case and Unicode normalization does, so it fails `ä` beside `Ä/x.dat`
too, as such a restore refuses the pair. A source that holds such a pair in one
directory records `false` (above), so `verify` compares its names exactly. A
view whose newest version records nothing, as each written before v0.54.0, is
compared with case.

A reader that doesn't know the field compares paths with their case, as
v0.53.x does: it keeps both entries, and a restore to a destination that
ignores case refuses them, naming both.
:::

::: tip `previous_manifest_id` and `dataset_id` (since v0.52.0)
Every version of a chain records its dataset's `dataset_id`. A reader following
`previous_manifest_id` refuses an ancestor that records a different `dataset_id`
than the versions after it: the chain links into another dataset
([#1615](https://github.com/scttfrdmn/cargoship/issues/1615)). The error names
the version that links into it; nothing overrides the refusal, but
`cargoship delete` of that version removes it, and the versions before it then
read as before. A version that records none, written before dataset versioning,
is followed as before.
:::

## `FileEntry`

One entry per file (or per part, for [split files](/reference/format/split-files)).

```go
type FileEntry struct {
	// File information
	Path    string    `json:"path"`     // Absolute source path, in / form (see below)
	Size    int64     `json:"size"`     // File size in bytes
	ModTime time.Time `json:"mod_time"` // Last modification time

	// Location in archive
	ChunkID int    `json:"chunk_id"` // Which chunk contains this file
	ShardID int    `json:"shard_id"` // Which shard the chunk is in
	S3Key   string `json:"s3_key"`   // Full S3 key for the chunk

	// File splitting information (Phase 5)
	Offset     int64 `json:"offset,omitempty"`      // Start offset for partial files (0 = full file)
	Length     int64 `json:"length,omitempty"`      // Length of this part (0 = full file)
	PartIndex  int   `json:"part_index,omitempty"`  // Part index for split files (0 = not split)
	TotalParts int   `json:"total_parts,omitempty"` // Total parts if split (0 or 1 = not split)

	// Data offset within the chunk's uncompressed tar stream (#436, #492),
	// right after the file's tar header, so a reader can locate a file without
	// walking tar headers. The archiver records it for each file it writes
	// into a chunk, framed .tar.zst and plain .tar. 0 or absent is no usable
	// offset (a tar header always comes first, so a real data start is never
	// 0): walk the tar instead. A duplicate (#970), a file a balance moved
	// (since v0.42.0), and a direct-upload file (its own object, no enclosing
	// tar) have none. A nonzero offset need not be the file's: a balance
	// before v0.42.0 kept a moved file's offset into the tar of the chunk it
	// left (#903). A frame read is a shortcut, taken only when all of these
	// hold, and otherwise walk the tar: (1) len is the part's length for a
	// split part that records one, and size otherwise; (2) the frames fully
	// cover [archive_offset-512, archive_offset+len); (3) the 512-byte header
	// that ends at archive_offset names the file, or a split part's
	// {path}.part{N}; (4) the header's size field isn't 0, unless len is 0
	// (a 0 for a file that isn't empty may be a size in a PAX record, which
	// the walk reads). The walk fails the file when its member's size isn't
	// len. See Compression for the read.
	ArchiveOffset int64 `json:"archive_offset,omitempty"`

	// Unix mode bits of a direct-upload file (#1241, since v0.47.0). See below.
	// nil = not recorded; a recorded 0 (a mode-0000 file) is written as 0.
	Mode *uint32 `json:"mode,omitempty"`

	// The ETag of the PUT that stored a direct-upload file (#2700, since v0.55.0).
	ObjectETag string `json:"object_etag,omitempty"`

	// Optional metadata
	Checksum    string            `json:"checksum,omitempty"`     // SHA256 checksum (optional)
	ContentHash string            `json:"content_hash,omitempty"` // MD5 hex digest for DVC compatibility (Issue #172)
	Metadata    map[string]string `json:"metadata,omitempty"`     // Additional metadata

	// DVC provenance (Issue #172)
	DVCMetadata *DVCMetadata `json:"dvc_metadata,omitempty"`

	// Deduplication (Issue #108)
	IsDuplicate       bool   `json:"is_duplicate,omitempty"`
	DuplicateOfHash   string `json:"duplicate_of_hash,omitempty"`
	OriginalChunkID   int    `json:"original_chunk_id,omitempty"`
	OriginalShardID   int    `json:"original_shard_id,omitempty"`
	OriginalS3Key     string `json:"original_s3_key,omitempty"`
	DeduplicationRefs int32  `json:"deduplication_refs,omitempty"`

	// The chunk a balance moved this file out of (#1940, since v0.52.0).
	RebalancedFrom string `json:"rebalanced_from,omitempty"`
}
```

::: warning `path` is the absolute source path
`path` holds each file's **absolute** path on
the machine that uploaded it, in `/` form (`/home/alice/data/a.txt`, or
`C:/src/a.txt` from Windows). Restore makes it relative to the manifest's
`source_path` to rebuild the tree under the output directory. A plaintext
manifest therefore reveals the uploader's directory layout, including user names
in home-directory paths; use `--encrypt-manifest` if that matters.
:::

### `mode` (since v0.47.0)

`mode` holds the source file's Unix mode bits, in the form a tar header records
them: the permission bits, plus `0o4000` (setuid), `0o2000` (setgid) and
`0o1000` (sticky). JSON writes it as a decimal integer, so `0755` appears as
`493`. Only [direct-upload](/intro/concepts#direct-upload) entries carry it,
since a direct object has no tar header; a chunked file's mode is in its tar
header. Uploads written before v0.47.0 have no `mode`. A writer on Windows,
which has no Unix permission bits, records `0644` for a writable file and `0444`
for a read-only one, in `mode` and in tar headers alike (since v0.51.0; earlier
writers recorded `0666` for a writable file).

Restore applies `mode` under the same rules as a tar header's mode (since
v0.44.0): the permission bits only, never setuid, setgid or sticky. Without a
recorded mode, a restored file keeps the mode of the file it replaces under
`--overwrite`, or else gets `0644`. The field is additive and omitted when not
recorded, so the manifest version stays `2.2`: a reader that predates it ignores
the key and restores direct files as it always did.

A chunked `--enable-dedup` duplicate has no tar member of its own: its bytes are
the original's member. Since v0.51.0, restore gives a duplicate the `mode` it
records, if any (#1431). A duplicate with no recorded mode gets the mode in the
original's tar header, as every release before v0.51.0 did.

A `mode` of `0` is a recorded mode: the file was mode `0000` (RHEL ships
`/etc/shadow` that way), and it restores as `0000`, as a tar header's `0000`
does (both since v0.48.0, #1342). Absent and `0` are different. v0.47.x wrote no
key for a `0000` file, so its entry reads as not recorded, and a v0.47.x reader
treats `"mode": 0` the same way.

### `object_etag` (since v0.55.0)

`object_etag` holds the ETag S3 returned for the PUT that stored a
[direct-upload](/intro/concepts#direct-upload) file's object, as S3 gives it,
quotes included. A resume checks it: it skips sending a file the interrupted run
stored only while S3 lists the object at that ETag, as well as at the recorded
size. An object stored over since, at the same size, holds other bytes, so the
file is sent again (#2700). An entry written before v0.55.0 has no `object_etag`,
and its object is judged by its size, as before. Chunked files don't carry it.
The field is additive and omitted when not recorded, so a reader that predates it
ignores the key. It is not an integrity check of the bytes: `checksum` is.

::: warning Two different hashes — know which is which
- `Checksum` is a **SHA256** and is the integrity signal for the file.
- `ContentHash` is an **MD5** hex digest, recorded since v0.46.0 for
  `restore --hash` and DVC compatibility (`dvc status`, `dvc export`,
  `--generate-dvc-files`). Uploads written earlier don't have it. It is **not**
  an integrity guarantee — do not use it for verification.
:::

### `rebalanced_from` and `rebalance_check` (since v0.52.0)

`balance --execute` moves files out of the chunks the upload wrote into chunks
it names `uploads/<id>/shard-<n>/chunk-rebalance-<m>.tar.zst` (`.tar` when
uncompressed), and repoints each moved file's `s3_key` there. Since v0.52.0 it
also records, in `rebalanced_from`, the key of the chunk the file was in before
any balance moved it, as the manifest recorded that key: the upload's chunk, or,
in a version `dataset prune` compacted, the merged version's chunk the
compaction named. A later balance keeps it. A copy of an upload read under
another upload ID re-roots it as it re-roots `s3_key`.

A balance before v0.52.0 recorded nothing. In a compacted version, it could
read a moved file from another version's chunk and store those bytes as the
file ([#1930](https://github.com/scttfrdmn/cargoship/issues/1930),
[#1940](https://github.com/scttfrdmn/cargoship/issues/1940)). So an entry that
names a `chunk-rebalance-` chunk and records no `rebalanced_from` is one such a
balance moved, or moved again from where one put it, and only a check against
its original chunk can vouch for it. A balance since v0.52.0 doesn't record an
origin for a file it moves out of such a chunk, so the entry stays unrecorded.

`rebalance_check` marks a manifest whose unrecorded entries were checked:

```go
type RebalanceCheck struct {
	CheckedAt        time.Time `json:"checked_at"`        // when the check ran
	CargoshipVersion string    `json:"cargoship_version"` // the release that ran it
	Unresolved       []string  `json:"unresolved,omitempty"`
}
```

On a manifest a check of its own marked, each such entry was repaired, or found
to hold its original chunk's bytes (and then records `rebalanced_from`), or is
listed by path in `unresolved`: no stored chunk holds the file as its entry
records it, or two do, and the operator accepted it as it is. A version's mark
vouches only for the manifest it is in, so merging versions drops it. Since
v0.52.0 a compaction, which stores a merged manifest with the entries of every
version it merges, checks each version as stored before it merges them: each
unrecorded entry by the order of its balance and its version's compaction, then
by its chunk's mark, reading no chunk's data. It marks the merged manifest when
it keeps at least one unrecorded entry and each one is an entry its version's
check cleared, or is in a version marked checked. So on a compaction's mark,
each unrecorded entry was cleared by its version's order or its chunk's mark,
or came from a version already marked checked. The paths that version's mark
lists in `unresolved`, of the entries the merge keeps, are listed again.
Otherwise the merged manifest isn't marked, and `verify --deep` checks its
unrecorded entries. A check that can't run warns, and the merge isn't marked.

The mark vouches for the unrecorded entries as they are. Any writer that adds
or changes an unrecorded entry must drop `rebalance_check`.

Both fields are additive and omitted when not recorded, so the format version
stays `2.3` and neither is a required feature: every release reads the manifest.
A release before v0.52.0 that rewrites the manifest (its `balance --execute`, or
a compaction by its `dataset prune`) drops both. That leaves the entries it
wrote unrecorded and the manifest unmarked, which is what it must be: that
release may have changed them.

Since v0.52.0 a chunk a balance stores also carries the S3 user metadata
`cargoship-rebalance: by-key` (the header `x-amz-meta-cargoship-rebalance`)
when every file the balance moved into it records where its bytes came from:
its entry records `rebalanced_from` already, or it was moved out of a chunk
that isn't a balance's. The mark says that the balance read each of those
files from the chunk the file's entry named
([#1938](https://github.com/scttfrdmn/cargoship/issues/1938)) and recorded its
origin. It is on the chunk object, which no compaction rewrites, so it stays
where a compaction by an earlier release drops `rebalanced_from`. A chunk that
holds a file moved out of an earlier balance's chunk with no recorded origin
is stored without it: that file may hold another version's bytes
([#1930](https://github.com/scttfrdmn/cargoship/issues/1930)), which only the
content checks can vouch for. The mark is sent with the chunk's PutObject, so
it needs no permission beyond `s3:PutObject` and no request of its own. An
upload's own chunks never carry it.

The mark survives a copy in place that is a single CopyObject under the
default `COPY` metadata directive, such as a change of storage class, and a
lifecycle transition. A multipart copy keeps it only if the tool copies the
metadata: AWS CLI v2 does by default, unless `--metadata-directive` is set;
v1 doesn't. A copy that drops it is safe: the chunk's files then go to the
content checks, as an older balance's do. On an S3-compatible store, one that
rejects the header fails the balance before its manifest is written, and the
new chunks are removed; one that drops it leaves the chunk to the content
checks.

### `compaction` (since v0.55.0)

`compaction` marks a manifest that `dataset prune` stored as the compaction of
its version: the merge of the version and every version it built on, so it
lists their entries, each with the key its own upload wrote:

```go
type CompactionRecord struct {
	CompactedAt      time.Time `json:"compacted_at"`                // when prune built it
	CargoshipVersion string    `json:"cargoship_version"`           // the release that built it
	NewestCreatedAt  time.Time `json:"newest_created_at,omitzero"` // the newest created_at it merged
}
```

`balance` takes a manifest that records it for one that may list another
upload's entries, as it takes one with a `.pre-compact.bak` beside it. Before
v0.55.0 that backup was the only record of a compaction, and prune's recovery
advice said to delete it
([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)). Either record is
enough; a compaction stored before v0.55.0 whose backup is gone has neither.
What a compaction records of the versions it merged belongs in this object
too.

The field is additive and omitted when not recorded, so the format version
stays `2.3` and it isn't a required feature: every release reads the manifest,
and one before v0.55.0 ignores it. Such a release drops it when it rewrites
the manifest (its `balance --execute`), which leaves the backup as the only
record, as before v0.55.0.

`newest_created_at` is the newest `created_at` of the versions the compaction
merged, its own included, and of what a compaction among them recorded here
([#2706](https://github.com/scttfrdmn/cargoship/issues/2706)). A read by date
(`--as-of`, `dataset diff` with a date) counts a version from the newest
`created_at` of it and its ancestors
([#1640](https://github.com/scttfrdmn/cargoship/issues/1640)), and a compaction
has no ancestors, but keeps its version's own `created_at`. After a writer's
clock stepped back, that can be older than a change it merged, so a date
between the two took the compaction, which holds the later change. Such a read
counts a compaction from the later of `created_at` and `newest_created_at`.
`created_at` itself is unchanged, so `dataset versions` and every other reader show
the version's own time. The field is omitted when zero. A compaction stored
without it (by a release before v0.55.0, which records no `compaction` at all)
is counted from its `created_at`, as before, and a release before v0.55.0
counts every compaction so: it reads the manifest, and ignores the field.

### `not_before` (since v0.57.0)

`not_before` is the earliest time a read by date (`--as-of`, `dataset diff`
with a date) counts the version as made, when that is later than its
`created_at` ([#3005](https://github.com/scttfrdmn/cargoship/issues/3005)).
Such a read counts a version from the newest `created_at` of it and of the
versions it continues: its parent (`previous_manifest_id`), or, for a full
version, the version it records it replaced (`replaces_manifest_id`,
[#2886](https://github.com/scttfrdmn/cargoship/issues/2886)). A full version
that a writer whose clock was behind recorded counts from the version it
replaced. Once `dataset prune` or `delete` removed that version, the full
version counted from its own `created_at` again, and a date before the version
it replaced took it, or a version built on it.

So when `dataset prune` removes the version that a kept version continues, and
doesn't compact the kept one, it stores the kept version's manifest again with
`not_before` set to the time that version counted from. A compaction records
that time in `compaction.newest_created_at` instead, and when another prune
compacted the version meanwhile, it records `not_before` on that compaction.
Prune records `not_before` only when it is later than what the manifest
records, and never lowers it. It sets the field in the JSON as stored and keeps
every other byte, so `created_at` is unchanged, and so are the `bucket` and
`prefix` the manifest records and a field a later release recorded that this
one doesn't know. A read counts the version from the latest of `created_at`,
`compaction.newest_created_at` and `not_before`.

`delete` stores a full version's manifest again the same way, before it
deletes anything, when deleting a version lowers the time the full version
counts from: a full version that records it replaced the version deleted, or,
with `--allow-dependents`, one that replaced a version built on it
([#3053](https://github.com/scttfrdmn/cargoship/issues/3053)). It records the
time the full version counted from with the version there. It doesn't for a
version that builds on the one deleted, which the delete leaves unrestorable.
With `--allow-undated-replacement`, a full version whose manifest delete can't
store again is left without `not_before`.

A writer records `not_before` on a full version too, since v0.57.0, when it
stores it ([#3053](https://github.com/scttfrdmn/cargoship/issues/3053)).
`sync --force`, a fleet cycle's full version, and the one
`upload --incremental` stores in place of a chain with a version held rooted
record the time a read counts the version they replaced from, when that is
later than their own `created_at`. So the full version keeps that time once the
version it replaced is gone. A fleet cycle that didn't list its manifests, as
on a writer that can't read them, takes the time from its manifest cache entry.
An entry written before v0.57.0 records none, so that cycle's full version
records the replaced version's own time, a lower bound, and the cycle's
heartbeat note says so. `upload` counts the time as a read does, over the
destination's listing, by the same rule. When it can't list the destination or
read a manifest listed there (no `s3:ListBucket`, `s3:GetObject` or
`kms:Decrypt`, a disabled key, a manifest that doesn't parse), it records no
`not_before`, as v0.56.0 did, and says so: a read by date may then count that
full version from its own time once the version it replaced is gone, until
`dataset prune` or `delete` records the time when they remove that version.

The field is additive and omitted when zero, so the format version stays `2.3`
and it isn't a required feature: a release before v0.57.0 reads the manifest
and ignores the field, so it counts such a version from its own `created_at`
again. Such a release also drops the field when it rewrites the manifest (its
`balance --execute`).

### `unstored_files` (since v0.55.0)

A version written before v0.42.0 may record a file with an empty `s3_key`: a
failed run's entry, never stored
([#902](https://github.com/scttfrdmn/cargoship/issues/902)). The merged view of
a chain drops such an entry, so no reader lists, verifies or restores it. But
the merge still counts it as a file at its name when it decides whether a newer
version renamed a file only in case (see `source_folds_case`). A compaction
`dataset prune` stores, and a fleet writer's manifest cache entry, keep each
such entry that the rule still counts in `unstored_files`, apart from `files`.
So a later merge over the compaction decides as the merge of the versions it
replaced does
([#2747](https://github.com/scttfrdmn/cargoship/issues/2747)). The merge also
counts a stored file that a newer version's file hid because the path changed
between a file and a directory (`A.txt` once `A.txt/f` is stored), unless a
newer version renamed it only in case. The view keeps a record of each such
path here too, with no `s3_key`: one for each path, so a directory that became
a file adds one for each file it held.
Without them, a merge over a compaction took a newer version's `A.TXT`, from
a source that ignores case, for `a.txt` renamed, and a prune that compacted
the versions dropped `a.txt` from the dataset without naming it as dropped
([#2789](https://github.com/scttfrdmn/cargoship/issues/2789)). Each entry is a
`FileEntry` with an empty `s3_key`, and readers treat it as they treat such an
entry of a merged chain: they ignore it. A reader refuses a manifest whose
`unstored_files` holds an entry with an `s3_key`, or with a path that is empty,
holds a NUL byte, or is only separators, `.` and `..`, and names the field
(`unstored_files[N].s3_key` or `unstored_files[N].path`). A compaction never
records such an entry.

The field is additive and omitted when empty, so the format version stays `2.3`
and it isn't a required feature. A release before v0.55.0 ignores it, and drops
it when it rewrites the manifest. The rule then counts only the merged
versions' entries that have a stored copy. The entries count toward the limit on
a manifest's files.

### The `Metadata` map

Several attributes are carried as string keys in the `metadata` map rather than
dedicated struct fields. Notably:

| Key | Meaning |
|-----|---------|
| `magika_type` | AI-detected content type (Magika label, e.g. `python`). |
| `magika_mime` | AI-detected MIME type, recorded when `magika.use_mime_type` is true. |
| `magika_score` | Magika confidence score. |
| `content_hash` | MD5 content hash (also surfaced in the `ContentHash` field). |
| `atime` | Access time, when captured. |

Readers should treat this map as open-ended and ignore keys they do not use.

### Deduplication fields on a file

When deduplication is active and a file is a byte-for-byte duplicate of another,
`IsDuplicate` is `true`, and no second copy of its bytes exists in S3. Its
`S3Key`, `ChunkID` and `ShardID`, and its `OriginalS3Key`, `OriginalChunkID` and
`OriginalShardID`, name the stored copy's chunk only when it records a
`DuplicateOfHash`, v0.24.3 or later wrote the manifest
([#481](https://github.com/scttfrdmn/cargoship/issues/481)), and the upload found its original stored.
Otherwise its `S3Key` is empty, which names no chunk, so a reader fails that
file. Its bytes are a member of the chunk its `S3Key` names: the regular member
of its `Size` whose SHA-256 is its `DuplicateOfHash`, or its `Checksum` when it
records no `DuplicateOfHash`.

## `ChunkEntry`

One entry per chunk (one `.tar.zst` or `.tar` object).

::: warning Identify a chunk by `s3_key`
Since v0.24.3 chunk IDs are unique within an upload, but not necessarily
contiguous: a resumed upload numbers new chunks above the stored ones, and
`balance --execute` adds `chunk-rebalance-{n}` objects, numbered since v0.52.0
from a random offset of up to 2^40 above the upload's IDs. Archives written earlier
can repeat an `id` across shards
([#494](https://github.com/scttfrdmn/cargoship/issues/494)). A chunk's stable,
unique identity is therefore its **`s3_key`**: join a `FileEntry` to its chunk on
`s3_key` (or on `(shard_id, chunk_id)`), never on `chunk_id` alone. Like every
recorded key, `s3_key` is normally relative to the manifest's `prefix`; see
[the key scheme](/reference/format/archive-layout#s3-key-scheme).
:::

```go
type ChunkEntry struct {
	// Chunk identification
	ID      int    `json:"id"`       // Chunk ID
	ShardID int    `json:"shard_id"` // Which shard this chunk belongs to
	S3Key   string `json:"s3_key"`   // Full S3 key

	// Contents
	FileCount        int      `json:"file_count"`        // Number of files in this chunk
	FilePaths        []string `json:"file_paths"`        // Paths of files in this chunk (for quick lookup)
	UncompressedSize int64    `json:"uncompressed_size"` // Total uncompressed size
	CompressedSize   int64    `json:"compressed_size"`   // Actual compressed size in S3

	// Timestamps
	CreatedAt  time.Time `json:"created_at"`  // When chunk was created
	UploadedAt time.Time `json:"uploaded_at"` // When upload to S3 completed

	// Checksums
	Checksum string `json:"checksum,omitempty"` // SHA256 of compressed archive

	// The release whose upload wrote the chunk, such as "0.55.0" (since v0.55.0)
	WrittenBy string `json:"written_by,omitempty"`

	// Random-access frame index (#436); absent for single-frame chunks
	Frames []FrameEntry `json:"frames,omitempty"`
}

// FrameEntry maps one independent zstd frame to the tar bytes it decodes to.
// Frames tile the chunk object. A file may span several frames: a reader
// assembles its decoded range across the frames that cover it.
type FrameEntry struct {
	CompressedOffset   int64  `json:"compressed_offset"`   // byte offset of the frame in the object
	CompressedSize     int64  `json:"compressed_size"`     // frame length in compressed bytes
	UncompressedOffset int64  `json:"uncompressed_offset"` // frame's first byte in the tar stream
	UncompressedSize   int64  `json:"uncompressed_size"`   // frame length after decompression
	Checksum           string `json:"checksum,omitempty"`  // SHA-256 (hex) of the frame's compressed bytes (#439)
}
```

See [Compression → Random-access frame index](/reference/format/compression#random-access-frame-index-format-2-1)
for how a reader uses `frames` + `archive_offset` to fetch and decode a single
file.

`Checksum` here is the **SHA256 of the compressed archive object** — verify a
downloaded chunk against it before extracting. It is **optional and omitted for
framed chunks** (`frames` non-empty): a framed chunk's `FrameEntry.Checksum`es
tile the entire compressed object, so they already cover it and the redundant
whole-object hash is not computed (#522). A reader should therefore verify a
framed chunk via its per-frame checksums and treat an empty `checksum` as
"covered by frames," not "unverifiable"; unframed chunks always carry it as their
object-level integrity.

### `written_by` (since v0.55.0)

The CargoShip release that wrote the chunk, such as `"0.55.0"`: an upload's,
or, since [#2725](https://github.com/scttfrdmn/cargoship/issues/2725), a
`balance --execute`'s. A restore and a `verify --deep` bound the decode of a
chunk that records it by the sizes its entry and its files' entries record:
twice the larger of `uncompressed_size` and the sum of its files' sizes, plus
16 KiB per file and 8 MiB
([#2701](https://github.com/scttfrdmn/cargoship/issues/2701)). A chunk that
decodes past that fails, as one that isn't the chunk the manifest records. A
balance reading the chunk to move its files, and the check of the files a
balance before v0.52.0 moved, bound its decode the same way (#2725).

A chunk an earlier release wrote records no `written_by`, and neither does one
an upload padded with an archive padding member (a library option,
`EnableArchivePadding`, which `uncompressed_size` doesn't count), so its decode
isn't bounded, as before v0.55.0. No manifest records which release wrote a
chunk before this field, and before v0.42.0
([#910](https://github.com/scttfrdmn/cargoship/issues/910)) a file that grew
after the scan could be stored whole, past every size its manifest records. A
compaction keeps the field as each chunk records it. The format `version` can't
stand in for it, since a compaction records its own.

## `ShardEntry`

One entry per shard (S3 prefix), with rollup statistics.

```go
type ShardEntry struct {
	// Shard identification
	ID     int    `json:"id"`     // Shard ID (0-based)
	Prefix string `json:"prefix"` // S3 prefix path (e.g. "uploads/20260721-a1b2c3d4e5f60718/shard-0")

	// Statistics
	ChunkCount       int   `json:"chunk_count"`
	FileCount        int64 `json:"file_count"`
	UncompressedSize int64 `json:"uncompressed_size"`
	CompressedSize   int64 `json:"compressed_size"`

	// S3 keys
	ChunkKeys []string `json:"chunk_keys"` // All chunk S3 keys in this shard
}
```

The statistics count the manifest's own entries: the files and chunks under
its own `uploads/<id>/`, as its upload recorded them when it stored each
chunk. A version `dataset prune` compacted also lists the
entries of the versions it merged, each with the shard ID of the upload that
stored it, and they count in none of its shards. The compaction keeps the
newest version's statistics, which count its own entries, and since v0.55.0 a
`balance` recounts them the same way
([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)). A balance before v0.55.0 counted a merged entry in the shard
with its shard ID, and none past the shard count. In a compacted version, an
entry whose key names no upload under the manifest's prefix counts in none
either: `balance` refuses such a version, and `balance --repair` keeps the
statistics it records rather than recount them, moving only each file it
repairs, out of its rebalance chunk's shard and into the shard a recount
counts it in, if any. So it does in an incremental
version, which can list a file in its ancestor's chunk. Only those list
another upload's entries, so in an upload, or a full version a sync stored,
every entry with a key is its own. An entry that has no key (never
stored) counts in none: the upload counted a file a failed run listed with no
key ([#902](https://github.com/scttfrdmn/cargoship/issues/902)) in no shard.

## Provenance blocks (v2.0, optional)

These pointer fields are `omitempty` and appear only when the corresponding
feature was used. A reader must tolerate their absence.

### `VersionInfo`

```go
type VersionInfo struct {
	DataVersion  string `json:"data_version,omitempty"`  // e.g. "v1.2.0"
	ExperimentID string `json:"experiment_id,omitempty"` // DVC experiment ID
	Tag          string `json:"tag,omitempty"`           // free-form grouping label
}
```

### `GitMetadata`

```go
type GitMetadata struct {
	Commit string `json:"commit,omitempty"` // HEAD commit SHA (full 40-char hex)
	Branch string `json:"branch,omitempty"` // current branch (empty in detached HEAD)
	Tag    string `json:"tag,omitempty"`    // nearest annotated tag (git describe --tags)
	Remote string `json:"remote,omitempty"` // fetch URL of "origin"
	Dirty  bool   `json:"dirty,omitempty"`  // true if working tree had uncommitted changes
}
```

### `DVCCompatibility`

```go
type DVCCompatibility struct {
	Enabled           bool   `json:"enabled"`
	DVCVersion        string `json:"dvc_version,omitempty"`         // e.g. "3.51.2"
	CacheDir          string `json:"cache_dir,omitempty"`           // resolved DVC cache dir
	DVCFilesGenerated bool   `json:"dvc_files_generated,omitempty"` // .dvc sidecars written
}
```

### `DVCMetadata` (per-file)

Attached to a `FileEntry` when the file is a tracked output of a DVC stage.

```go
type DVCMetadata struct {
	Stage        string `json:"stage,omitempty"`         // DVC stage that produced this file
	Pipeline     string `json:"pipeline,omitempty"`      // pipeline name from dvc.yaml
	ExperimentID string `json:"experiment_id,omitempty"` // DVC experiment run
}
```

### `DVCPipeline` and its parts

Pipeline provenance for one named stage, extracted from `dvc.yaml` / `dvc.lock`.

```go
type DVCPipeline struct {
	StageName    string         `json:"stage_name"`
	PipelineFile string         `json:"pipeline_file,omitempty"` // path to dvc.yaml (repo-relative)
	Command      string         `json:"command,omitempty"`       // stage command from dvc.yaml
	Deps         []DVCDep       `json:"deps,omitempty"`
	Outputs      []DVCOut       `json:"outputs,omitempty"`
	Params       map[string]any `json:"params,omitempty"`     // resolved params from dvc.lock
	ExecutedAt   time.Time      `json:"executed_at,omitempty"` // mtime of dvc.lock (proxy for last run)
	LockHash     string         `json:"lock_hash,omitempty"`   // MD5 of the full dvc.lock contents
}

type DVCDep struct {
	Path string `json:"path"`           // repo-relative dependency path
	MD5  string `json:"md5,omitempty"`  // hash from dvc.lock (empty if absent)
	Size int64  `json:"size,omitempty"` // size from dvc.lock (0 if absent)
}

type DVCOut struct {
	Path string `json:"path"`           // repo-relative output path
	MD5  string `json:"md5,omitempty"`
	Size int64  `json:"size,omitempty"`
}
```

## Deduplication block

The upload-level dedup summary, present when deduplication is enabled.

```go
type ManifestDeduplication struct {
	Enabled          bool                     `json:"enabled"`
	UniqueFiles      int64                    `json:"unique_files"`
	DuplicateFiles   int64                    `json:"duplicate_files"`
	BytesSaved       int64                    `json:"bytes_saved"`
	BytesProcessed   int64                    `json:"bytes_processed"`
	DeduplicationPct float64                  `json:"deduplication_pct"` // percent of bytes saved
	FileReferences   map[string]FileReference `json:"file_references"`   // content hash -> stored location
}

type FileReference struct {
	Hash     string `json:"hash"`      // SHA-256 hash
	ShardID  int    `json:"shard_id"`
	ChunkID  int    `json:"chunk_id"`
	S3Key    string `json:"s3_key"`
	Size     int64  `json:"size"`
	RefCount int32  `json:"ref_count"` // number of references to this file
}
```

## Encryption block

The `encryption` field is an `EncryptionMetadata` describing data (S3 SSE) and
manifest (envelope) encryption. It is documented in full on the
[Encryption](/reference/format/encryption) page.

## Example manifest

A minimal manifest with one file and one chunk (current `version`, only core
fields populated):

```json
{
  "version": "2.3",
  "upload_id": "20260721-a1b2c3d4e5f60718",
  "created_at": "2026-07-21T12:34:56Z",
  "completed_at": "2026-07-21T12:40:00Z",
  "source_path": "/data/uploads",
  "hostname": "upload-server-01",
  "bucket": "my-bucket",
  "prefix": "production",
  "region": "us-west-2",
  "total_files": 1,
  "total_bytes": 1024,
  "total_chunks": 1,
  "shard_count": 8,
  "compression_type": "zstd",
  "compression_level": 9,
  "compression_ratio": 0.42,
  "files": [
    {
      "path": "src/main.go",
      "size": 1024,
      "mod_time": "2026-07-21T10:00:00Z",
      "chunk_id": 0,
      "shard_id": 0,
      "s3_key": "production/uploads/20260721-a1b2c3d4e5f60718/shard-0/chunk-0.tar.zst",
      "checksum": "sha256:...",
      "content_hash": "9e107d9d372bb6826bd81d3542a419d6",
      "metadata": { "magika_type": "go" }
    }
  ],
  "chunks": [
    {
      "id": 0,
      "shard_id": 0,
      "s3_key": "production/uploads/20260721-a1b2c3d4e5f60718/shard-0/chunk-0.tar.zst",
      "file_count": 1,
      "file_paths": ["src/main.go"],
      "uncompressed_size": 1024,
      "compressed_size": 430,
      "created_at": "2026-07-21T12:35:00Z",
      "uploaded_at": "2026-07-21T12:36:00Z",
      "checksum": "sha256:..."
    }
  ],
  "shards": [
    {
      "id": 0,
      "prefix": "production/uploads/20260721-a1b2c3d4e5f60718/shard-0",
      "chunk_count": 1,
      "file_count": 1,
      "uncompressed_size": 1024,
      "compressed_size": 430,
      "chunk_keys": [
        "production/uploads/20260721-a1b2c3d4e5f60718/shard-0/chunk-0.tar.zst"
      ]
    }
  ]
}
```

## Consistency invariants

A well-formed manifest satisfies:

- `total_files == len(files)` (counting parts of split files as entries),
  `total_chunks == len(chunks)`, `shard_count == len(shards)`.
- Every `FileEntry.chunk_id` refers to a chunk in `chunks`; every
  `chunk.shard_id` of the manifest's own refers to a shard in `shards` (a
  compacted version's merged chunk is in a shard of the upload that stored
  it).
- Each `FileEntry.s3_key` equals the `s3_key` of its chunk, and each shard's
  `chunk_keys` lists exactly the manifest's own chunks with that `shard_id`.
- `compression_ratio` is at least `0.0`. It is the sum of the chunks'
  `compressed_size` over the sum of their `uncompressed_size` (`1.0` with no
  chunks), so it is at most about `1.0`: a little over when nothing compressed,
  from tar headers and padding. A manifest written before v0.51.0 records `1.0`
  with `compression_level` `3` whatever the chunks hold.

To consume all this from Go, see [Reading archives](/reference/format/library-api).
