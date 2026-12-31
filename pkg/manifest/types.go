package manifest

import (
	"fmt"
	"path"
	"path/filepath"
	"time"
)

// Manifest represents the complete metadata for an uploaded dataset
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
	// without. A dataset whose versions record false promises that a
	// file deleted locally stays in the backup, so `dataset prune` refuses to
	// remove the last version that holds one the kept versions don't. Nil on
	// an upload that isn't a sync and on every manifest written before
	// v0.52.0: not known. Omitempty and inert; a reader that doesn't know it
	// ignores it.
	TrackDeletes *bool `json:"track_deletes,omitempty"`

	// ReplacesManifestID is the version a full version written in place of
	// an incremental one continues (#1890 review rounds 3, 4). Such a version
	// builds on nothing, so this says which line of the dataset it continues:
	// `dataset prune` judges a file it would drop by the versions that build
	// on each copy (UnrecordedDrops), and a tombstone after this version says
	// nothing of another fork's copy. A sync records the HEAD it replaced
	// (`sync --force`, or a chain of two roots or of legacy chunks) only when
	// that is the dataset's only head (OnlyHead); a fleet cycle's full
	// version records the writer's own last version, as its manifest cache
	// names it, or, when the cycle read its versions from S3, the version it
	// replaced only when that is the dataset's only head. Empty on any other
	// version, when the version isn't known (a forked dataset, a cache entry
	// at an older schema), and on every manifest written before v0.52.0. A
	// full version that a sync wrote since v0.52.0 (TrackDeletes set) and
	// records none continues nothing. Omitempty and inert; a reader that
	// doesn't know it ignores it.
	ReplacesManifestID string `json:"replaces_manifest_id,omitempty"`

	// NotBefore is the earliest time a read by date (dataset --as-of) counts
	// this version as made, when that is later than its CreatedAt (#3005).
	// Such a read counts a version from the newest CreatedAt of it and of the
	// versions it continues (#1640, #2886), so a full version a writer whose
	// clock was behind recorded counts from the version it replaced. Once
	// `dataset prune`, or `delete`, removed that version, the full version's
	// own CreatedAt dated it again, and a date before the version it replaced
	// took it. Prune records it on a kept version it doesn't compact when it
	// removes the version that one continues, and delete on a full version
	// when it deletes the version that one records it replaced (#3053): the
	// time that version counted from, never earlier than CreatedAt, and never
	// lowered. A writer records it on a full version it stores
	// (Builder.SetNotBefore, #3053): the time a read counts the version it
	// replaced from, by EffectiveTimes over the dataset's members in the
	// listing a read reads, which the full version keeps once that version is
	// gone; none when it can't list and read them. Zero, and omitted, on every other manifest and on
	// every manifest written before v0.57.0. Omitempty and inert; a reader
	// that doesn't know it ignores it, and a
	// writer that doesn't know it drops it when it rewrites the manifest.
	NotBefore time.Time `json:"not_before,omitzero"`

	// RebalanceCheck records that a release that checks balanced files
	// checked this manifest's (#1940): see RebalanceCheck. nil on a manifest
	// no such check has marked, and on every manifest written before v0.52.0.
	// Omitempty; a reader that doesn't know it ignores it, and a writer that
	// doesn't know it drops it when it rewrites the manifest, which leaves the
	// manifest unmarked, as a manifest it may have changed must be.
	RebalanceCheck *RebalanceCheck `json:"rebalance_check,omitempty"`

	// Compaction records that dataset prune compacted this version: merged
	// the versions it built on into it, so it lists their entries, each with
	// the key its own upload wrote (EntryOwners). See CompactionRecord. nil
	// on a manifest no compaction stored, and on every compaction a release
	// before v0.55.0 stored, which only the backup prune keeps beside it
	// tells (NoteCompactionBackup). Omitempty; a reader that doesn't know it
	// ignores it, and a writer that doesn't know it drops it when it rewrites
	// the manifest, which leaves the backup the only record.
	Compaction *CompactionRecord `json:"compaction,omitempty"`

	// SourceFoldsCase records whether the filesystem the files were read
	// from opens a name under another case as the same file (#2297): true
	// on a source that ignores case, as macOS's APFS and NTFS do by
	// default, false on one that keeps it, as Linux's do. The upload looks
	// up a name of the source under its other case (ProbeSourceFoldsCase),
	// writing nothing, and records false when its scan finds a directory
	// that holds two names equal but for case or Unicode normalization, as
	// verify folds them (CasePairs, #2297 review): a filesystem can ignore
	// case at the root and keep it below, and NTFS keeps apart names APFS
	// folds together. A version whose only change is deletions records
	// what the merged view of the chain it builds on does. A newer
	// version's file hides an older version's entries at the places above
	// and below it (MergeChain, #2195), and on a source that ignores case
	// Dir/ and dir are one place, compared so by their ASCII letters, and
	// the newer version's record alone decides: it hides the older version's
	// entry at its own place under another case too, a file renamed only in
	// case (#2703, #2728 review), when the versions before it held one file
	// there and it records one (round 4), every entry counted, stored or not
	// (round 5), both names under its own root (round 6).
	// A merged view, which verify compares by, records the newest version's
	// answer, but false when a version it holds a file of records false
	// (rounds 3 and 4); one that records nothing defers. Nil when the source
	// holds no name to look up, and on every manifest written before
	// v0.54.0: places are compared with their case.
	// Omitempty and inert; a reader that doesn't know it ignores it.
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

	// UnstoredFiles is, in a view of a chain (MergeView) such as a
	// compaction or a manifest cache's entry, the entries with no S3Key of
	// the versions it merged that the rule for a file renamed only in case
	// still counts (#2703, #2747): only a version written before v0.42.0
	// (#902) records such an entry. And a record, with no S3Key, of each
	// path a type hide took out (#2195) that the rule counts too, as no
	// newer version renamed it: one for each such path (#2789,
	// typeHiddenRecords). They are kept apart from Files, so a reader that
	// lists, verifies or restores the view ignores them, as MergeChain
	// drops such an entry of a chain; only that rule reads them
	// (#2728 review round 7). Omitempty; a reader that doesn't know it
	// ignores it, and a writer that doesn't know it drops it when it
	// rewrites the manifest, which leaves the rule to count what the
	// versions it merged record of their files with a copy.
	UnstoredFiles []FileEntry `json:"unstored_files,omitempty"`

	// Chunks - array of all chunks with their metadata
	Chunks []ChunkEntry `json:"chunks"`

	// Shards - array of shard information
	Shards []ShardEntry `json:"shards"`

	// readUnrooted is whether the manifest records a rooted prefix "/p"
	// (IsRootedPrefix) and a listing found none of its objects under
	// /p/uploads/<id>/ (HeldRooted), so NewObjectKeys reads its keys under p,
	// as a release before #2132 did. MergeChain copies it from the newest
	// version, whose prefix the merged view records, only when every version
	// that records that prefix has it. Not serialized.
	readUnrooted bool

	// merged is whether MergeChain merged the manifest from a chain whose
	// older versions it holds an entry of, so it lists another upload's
	// entries (EntryOwners). Not serialized: a compaction stored of it is
	// told by the backup prune keeps beside it (compacted).
	merged bool

	// compacted is whether NoteCompactionBackup found the backup dataset
	// prune keeps beside a version it compacted, so the manifest may list
	// another upload's entries (EntryOwners). Not serialized.
	compacted bool
}

// VersionInfo holds dataset version and experiment tracking metadata (Issue #172).
// All fields are optional; populate via --dvc-stage / --data-version CLI flags.
type VersionInfo struct {
	// DataVersion is a user-assigned semantic version or label for the dataset (e.g., "v1.2.0")
	DataVersion string `json:"data_version,omitempty"`

	// ExperimentID links this upload to a DVC experiment ID (dvc exp run output)
	ExperimentID string `json:"experiment_id,omitempty"`

	// Tag is a free-form label for grouping related uploads
	Tag string `json:"tag,omitempty"`
}

// GitMetadata captures the Git repository state at the time of upload (Issue #172).
// Populated by ExtractGitMetadata (pkg/manifest/git.go). All fields are omitempty
// so a manifest created outside a Git repo serializes cleanly.
type GitMetadata struct {
	// Commit is the HEAD commit SHA (full 40-character hex)
	Commit string `json:"commit,omitempty"`

	// Branch is the current branch name; empty in detached-HEAD state
	Branch string `json:"branch,omitempty"`

	// Tag is the nearest annotated tag reachable from HEAD (git describe --tags)
	Tag string `json:"tag,omitempty"`

	// Remote is the fetch URL of the "origin" remote
	Remote string `json:"remote,omitempty"`

	// Dirty is true when the working tree had uncommitted changes at upload time
	Dirty bool `json:"dirty,omitempty"`
}

// DVCCompatibility records DVC remote configuration for this manifest (Issue #172).
// When Enabled is true the manifest was produced in DVC-compatible mode and
// .dvc sidecar files may have been generated alongside the upload.
type DVCCompatibility struct {
	// Enabled indicates DVC compatibility mode was active during this upload
	Enabled bool `json:"enabled"`

	// DVCVersion is the DVC CLI version detected at upload time (e.g., "3.51.2")
	DVCVersion string `json:"dvc_version,omitempty"`

	// CacheDir is the resolved path to the DVC cache directory (typically .dvc/cache)
	CacheDir string `json:"cache_dir,omitempty"`

	// DVCFilesGenerated is true when .dvc sidecar files were written to the source tree
	DVCFilesGenerated bool `json:"dvc_files_generated,omitempty"`
}

// DVCMetadata holds DVC pipeline provenance for a single file entry (Issue #172).
// Populated when the source file is a tracked output of a DVC stage.
type DVCMetadata struct {
	// Stage is the DVC pipeline stage name that produced this file
	Stage string `json:"stage,omitempty"`

	// Pipeline is the DVC pipeline name as declared in dvc.yaml
	Pipeline string `json:"pipeline,omitempty"`

	// ExperimentID links this file to a specific DVC experiment run
	ExperimentID string `json:"experiment_id,omitempty"`
}

// DVCDep is a single dependency entry from a DVC pipeline stage (Issue #185).
type DVCDep struct {
	// Path is the dependency's path relative to the repo root
	Path string `json:"path"`
	// MD5 is the content hash recorded in dvc.lock (empty when dvc.lock is absent)
	MD5 string `json:"md5,omitempty"`
	// Size is the byte size recorded in dvc.lock (0 when dvc.lock is absent)
	Size int64 `json:"size,omitempty"`
}

// DVCOut is a single output entry from a DVC pipeline stage (Issue #185).
type DVCOut struct {
	// Path is the output's path relative to the repo root
	Path string `json:"path"`
	// MD5 is the content hash recorded in dvc.lock (empty when dvc.lock is absent)
	MD5 string `json:"md5,omitempty"`
	// Size is the byte size recorded in dvc.lock (0 when dvc.lock is absent)
	Size int64 `json:"size,omitempty"`
}

// DVCPipeline holds pipeline provenance extracted from dvc.yaml and dvc.lock
// for a single named stage (Issue #185).
//
// ExtractDVCPipeline populates this struct; all fields except StageName are
// omitempty so manifests created without DVC stage info remain clean.
type DVCPipeline struct {
	// StageName is the DVC pipeline stage name (e.g. "preprocess", "train")
	StageName string `json:"stage_name"`

	// PipelineFile is the path to the dvc.yaml that defines the stage,
	// relative to the repo root (typically "dvc.yaml")
	PipelineFile string `json:"pipeline_file,omitempty"`

	// Command is the shell command declared for the stage in dvc.yaml
	Command string `json:"command,omitempty"`

	// Deps lists the stage's declared dependencies
	Deps []DVCDep `json:"deps,omitempty"`

	// Outputs lists the stage's declared outputs
	Outputs []DVCOut `json:"outputs,omitempty"`

	// Params holds the resolved parameter values from dvc.lock (key → value)
	Params map[string]any `json:"params,omitempty"`

	// ExecutedAt is the modification time of dvc.lock, used as a proxy for
	// when the stage was last run
	ExecutedAt time.Time `json:"executed_at,omitempty"`

	// LockHash is the MD5 hex digest of the entire dvc.lock file contents,
	// providing a stable fingerprint for the locked pipeline state
	LockHash string `json:"lock_hash,omitempty"`
}

// EncryptionMetadata represents encryption configuration for the manifest and data (Issue #163)
type EncryptionMetadata struct {
	// Enabled indicates if encryption is active
	Enabled bool `json:"enabled"`

	// Data encryption (S3 server-side encryption)
	DataKMSKeyID string `json:"data_kms_key_id,omitempty"` // KMS key ID/ARN for data chunks

	// Manifest encryption (envelope encryption)
	ManifestEncrypted bool   `json:"manifest_encrypted"`            // Whether manifest itself is encrypted
	ManifestKMSKeyID  string `json:"manifest_kms_key_id,omitempty"` // KMS key ID/ARN for manifest
	Algorithm         string `json:"algorithm,omitempty"`           // Encryption algorithm (e.g., "AES-256-GCM")
	EncryptedDEK      string `json:"encrypted_dek,omitempty"`       // Base64-encoded encrypted data encryption key
}

// FileEntry represents a single file in the manifest
type FileEntry struct {
	// File information
	//
	// Path is the file's absolute source path in slash form, as the scanner
	// records it ("/home/alice/data/a.txt", or "C:/src/a.txt" from Windows;
	// #1047), and also its tar member name in a chunk (a split file's parts add
	// ".partN"). Restore makes it relative to Manifest.SourcePath. A plaintext
	// manifest therefore shows the uploader's directory names; see the privacy
	// note in docs/intro/data-safety.md (#1256).
	Path    string    `json:"path"`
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

	// ArchiveOffset is the byte offset of this file's data within the chunk's
	// uncompressed tar stream (format 2.1, #436). It is the position right after
	// the tar header (the first data byte), so a random-access reader can locate
	// the file without a tar walk. The archiver records it for each file it
	// writes into a chunk, framed or plain .tar (#492). A file of any size may
	// span several frames (#3140): the archiver cuts a frame wherever it fills,
	// mid-file too (#502).
	//
	// A frame read is a shortcut. Take it only when all of these hold, and
	// otherwise walk the tar (the #3148 review, round 3):
	//
	//  1. Let len be the part's Length for a split part (TotalParts > 1) that
	//     records one, and the file's Size otherwise (recordedMemberSize).
	//  2. The frames of ChunkEntry.Frames fully cover [ArchiveOffset-512,
	//     ArchiveOffset+len), the file's tar header and its data: those that
	//     overlap it follow one another with no gap, the first starts at or
	//     before ArchiveOffset-512, and the last ends at or after
	//     ArchiveOffset+len.
	//  3. The 512-byte header that ends at ArchiveOffset names the file: its
	//     Path, or for a split part "{path}.part{N}", N its PartIndex.
	//  4. The header's size field isn't 0, unless len is 0: a 0 for a file
	//     that isn't empty may be a size in a PAX record, which the 512
	//     bytes don't hold, so the walk reads it (writeFrameFile, the #3148
	//     review, rounds 4 and 5).
	//
	// The read decodes each frame that overlaps the range, in order, joins
	// them, checks 3 and 4, and slices at ArchiveOffset minus the first frame's
	// UncompressedOffset for len bytes. A header that names the file with a
	// size that is neither len nor 0 means the archive holds other bytes than
	// the manifest records: fail the file, as SelectiveExtractor.writeFrameFile
	// fails it, as an integrity error (#910, #2646). The walk goes to the
	// member by the name in 3, and fails the file when there is none
	// (missingEntriesError), and when the member's size isn't len. With
	// verification on, BatchRestore's walk fails more than the file there:
	// checkMemberSize's error stops it (extractChunk returns it), and
	// noteGroupFailure counts every file the walk was to restore and hasn't,
	// that one, those after it, and those held for the chunk's checksum
	// before it, as failed with that error. BatchRestore takes the shortcut
	// more narrowly: never for a split part or a duplicate, and only when one
	// frame holds all of the file's data and the header too (#1427).
	//
	// 0, or absent, is no usable offset: a tar header always comes first, so a
	// real data start is never 0, and 2 fails. A duplicate (IsDuplicate, #970)
	// has none: it has no member of its own. Builder.PatchDuplicateLocations
	// sets its S3Key, ChunkID and ShardID to its original's, as OriginalS3Key,
	// OriginalChunkID and OriginalShardID record too, only when it records a
	// DuplicateOfHash, since v0.24.3 (#481), and only when it finds the
	// original stored; otherwise it keeps the scan's empty S3Key, which names
	// no chunk, so a reader fails that file. Its bytes are a member of the
	// chunk its S3Key names: the regular member of its Size whose SHA-256 is
	// its DuplicateOfHash, or its Checksum when DuplicateOfHash is empty
	// (duplicateHash). A balance sets a file it moves to 0
	// (pkg/pipeline rebalance.go, since v0.42.0), and Builder.BindChunkFiles
	// clears it when it rebinds a file, until the new chunk's offset is set. A
	// direct upload's file has none, having no enclosing tar. A nonzero offset
	// need not be the file's: a balance before v0.42.0 kept a moved file's
	// offset into the tar of the chunk it left (#903), which 2 or 3 catches.
	ArchiveOffset int64 `json:"archive_offset,omitempty"`

	// Mode is the source file's Unix mode bits, as a tar header records them:
	// the permission bits plus setuid (0o4000), setgid (0o2000) and sticky
	// (0o1000). Direct uploads record it since v0.47.0 (#1241), since their
	// objects carry no tar header; a chunked file's mode is in its tar header.
	// nil (no "mode" key) means not recorded. A recorded 0 is a file that was
	// mode 0000, written as "mode": 0 since v0.48.0 (#1342); v0.47.x dropped
	// it, so such an entry reads as not recorded. Restore applies the
	// permission bits only. Read it with RecordedMode.
	Mode *uint32 `json:"mode,omitempty"`

	// ObjectETag is the ETag S3 returned for the PUT that stored a direct
	// upload's object, as S3 gives it, quotes included (#2700, since
	// v0.55.0). A resume skips sending the file again only while S3 lists
	// the object at this ETag: one stored over since, at the same size,
	// holds other bytes. Omitted on a chunked file, and where the store
	// returned none.
	ObjectETag string `json:"object_etag,omitempty"`

	// Optional metadata
	Checksum    string            `json:"checksum,omitempty"`     // SHA256 checksum (optional)
	ContentHash string            `json:"content_hash,omitempty"` // MD5 hex digest for DVC compatibility (Issue #172)
	Metadata    map[string]string `json:"metadata,omitempty"`     // Additional metadata

	// DVC provenance (Issue #172)
	DVCMetadata *DVCMetadata `json:"dvc_metadata,omitempty"` // DVC pipeline provenance for this file

	// Deduplication (Issue #108)
	IsDuplicate       bool   `json:"is_duplicate,omitempty"`       // True if this file is a duplicate
	DuplicateOfHash   string `json:"duplicate_of_hash,omitempty"`  // Hash of the original file
	OriginalChunkID   int    `json:"original_chunk_id,omitempty"`  // Chunk ID of the original file
	OriginalShardID   int    `json:"original_shard_id,omitempty"`  // Shard ID of the original file
	OriginalS3Key     string `json:"original_s3_key,omitempty"`    // S3 key of the original file
	DeduplicationRefs int32  `json:"deduplication_refs,omitempty"` // Number of duplicates referencing this file

	// RebalancedFrom is the key, as manifests record keys, of the chunk this
	// file's bytes were stored in before a balance moved them into a
	// chunk-rebalance-* chunk (#1940, since v0.52.0): the chunk the upload or
	// the compaction named for it, however many balances moved it since. A
	// balance of a release before v0.52.0 recorded none, and could read a
	// moved file of a compacted version from another version's chunk (#1930),
	// so an entry that names a rebalance chunk (IsRebalanceChunkKey) and
	// records none is one such a balance moved. A balance records none for a
	// file it moves out of such a chunk, so it stays one; a check of it
	// (RebalanceCheck) records the original it matched. Omitempty; a reader
	// that doesn't know it ignores it, and a writer that doesn't know it drops
	// it, which leaves the entry unrecorded.
	RebalancedFrom string `json:"rebalanced_from,omitempty"`

	// chainDepth is how many versions older than the newest one of a merged
	// chain the version that supplied this entry is (#1043): 0 for the newest,
	// and for an entry read from its own manifest. MergeChain sets it, so a
	// restore can tell names from different versions from names in one.
	// Not serialized.
	chainDepth int

	// fullKey is whether S3Key is the object's full key, as a direct upload
	// before v0.31.0 recorded it (ObjectKeys). MergeChain sets it, because the
	// merged view carries the newest manifest's Version while holding older
	// versions' files. Not serialized.
	fullKey bool

	// cleanedKey is whether S3Key is where a direct upload before #2052
	// stored the file, under its prefix as path.Join cleaned it, as the
	// version that recorded it says (cleanedFileKey). MergeChain sets it, as
	// it sets fullKey: the merged view carries the newest version's upload ID
	// while holding older versions' files. Not serialized.
	cleanedKey bool

	// ancestorKey is whether S3Key is where a direct upload before #2052
	// stored a file of an upload a dataset prune before v0.52.0 merged into
	// the version it compacted, the dataset's root or a version between,
	// which that version names with its SHA-256, and the read that loaded
	// that version found no dataset at the prefix as path.Join cleaned it
	// that could own the key (markCompactedAncestors, #2689). Every reader
	// checks such a file against its SHA-256, with verification off too
	// (#2689 review round 5). ancestorErr, with ancestorKey
	// false, is why such a read couldn't tell, or (#2689 review round 10)
	// found such a dataset: the key is read under the prefix as typed, and
	// the readers refuse it with ancestorErr. MergeChain keeps both, as it keeps the version's other
	// fields of the entry. Not serialized.
	//
	// Both are one listing's verdict. ancestorOf is what the verdict is of:
	// the compacted version and the root whose file the entry is, set for
	// each entry markCompactedAncestors judges. A view read back from a
	// manifest cache keeps it, and is judged again (MarkCachedView), never
	// read by the verdict it was saved with (the #2704 review, 1 and 2).
	ancestorKey bool
	ancestorErr error
	ancestorOf  ancestorRoot

	// dupKey is whether S3Key is the key a direct upload before #2052 stored
	// another file of the entry's own upload at, under its prefix as
	// path.Join cleaned it, which a --enable-dedup duplicate records with
	// its SHA-256, as the version that recorded it says (ownDuplicateKey,
	// #2745). Every reader checks such a file against its SHA-256, with
	// verification off too. MergeChain sets it, as it sets cleanedKey. Not
	// serialized, but kept in a view's state (MarshalViewState, the #2775
	// review, round 3): a view read back judged by its newest version's ID
	// and format, which aren't the ones that wrote the duplicate.
	dupKey bool
	// dupOf is the upload and format of the version that recorded the entry
	// when dupKey is set, kept in a view's state with it, which holds the
	// binding to them (stateDupKey, the #2775 review, round 5).
	dupOf dupRecord

	// recordedIn is the prefix and bucket the version that recorded this
	// entry records, when they aren't those of the manifest the entry is read
	// through (#2151). MergeChain sets it, as it sets fullKey: the merged
	// view carries the newest version's prefix and bucket while holding older
	// versions' files. Not serialized.
	recordedIn entryPrefix

	// unordered is whether this entry is one of two copies of a file that
	// one version holds under two spellings of its root, which nothing
	// orders (#1982). placeFiles sets it on the entry it keeps at the place.
	// Not serialized.
	unordered bool
}

// RebalanceCheck is the mark a check of a manifest's balanced files leaves
// on it (#1940): every entry that names a rebalance chunk and records no
// RebalancedFrom, as a balance of a release before v0.52.0 left it, was
// vouched for by release CargoshipVersion at CheckedAt, or is in Unresolved.
// A check of the manifest itself checked each against its original chunk:
// each was repaired, or found to hold its original's bytes (and then records
// RebalancedFrom), or is in Unresolved. A compaction marks the merged
// manifest it stores (CompactionRebalanceCheck, #1940 design §6): each such
// entry it keeps was cleared, in its version as stored, by the order of its
// balance and that version's compaction or by its chunk's mark, or came from
// a version marked checked, whose Unresolved paths the merge keeps are
// listed again. MergeChain itself drops a version's mark, which vouches only
// for the manifest it is in.
//
// The mark vouches for those entries as they are: a writer that adds an
// entry that names a rebalance chunk and records no RebalancedFrom, or
// changes the bytes such an entry names, must drop it. A balance that moves
// one by key into a chunk of its own copies the same bytes, and keeps it
// (#2432 re-review).
type RebalanceCheck struct {
	// CheckedAt is when the check ran.
	CheckedAt time.Time `json:"checked_at"`
	// CargoshipVersion is the release that ran the check, such as "0.52.0".
	CargoshipVersion string `json:"cargoship_version"`
	// Unresolved lists the paths of the moved files the check could neither
	// vouch for nor repair, as no stored chunk holds the file as its entry
	// records it, or two do, and that the operator accepted as they are.
	Unresolved []string `json:"unresolved,omitempty"`
}

// CompactionRecord is what a compaction records of itself in the manifest
// it stores (Manifest.Compaction). The review of #2665, round 6: a
// compaction was told only by the backup prune keeps beside it, and prune's
// own recovery advice said to delete that backup; once it was gone, a
// compaction whose merged entries are in a layout EntryOwners doesn't
// recognize was taken for wholly its upload's own, and a balance moved those
// files and deleted the chunks it vacated, which may be the merged versions'.
// What else a compaction records of the versions it merged belongs here too.
type CompactionRecord struct {
	// CompactedAt is when prune built the compaction.
	CompactedAt time.Time `json:"compacted_at"`
	// CargoshipVersion is the release that built it, such as "0.55.0".
	CargoshipVersion string `json:"cargoship_version"`
	// NewestCreatedAt is the newest CreatedAt of the versions it merged, its
	// own included, and of what a compaction among them recorded here
	// (#2706). A read by date (dataset --as-of) counts a version from the
	// newest CreatedAt of it and its ancestors (#1640), and a compaction
	// keeps its own CreatedAt but has no ancestors: after a writer's clock
	// stepped back, it was counted from before a change it merged, so a
	// date between them took it. Zero, and omitted, on a compaction a
	// release before v0.55.0 stored, which is counted from its CreatedAt.
	NewestCreatedAt time.Time `json:"newest_created_at,omitzero"`
}

// NewestCreatedAt is the newest time m records a change of: its CreatedAt,
// or, in a compaction that records a later one, the newest CreatedAt of the
// versions it merged (CompactionRecord.NewestCreatedAt, #2706), or the time
// a prune recorded it counts from (NotBefore, #3005), whichever is latest.
func (m *Manifest) NewestCreatedAt() time.Time {
	at := m.CreatedAt
	if m.Compaction != nil && m.Compaction.NewestCreatedAt.After(at) {
		at = m.Compaction.NewestCreatedAt
	}
	if m.NotBefore.After(at) {
		at = m.NotBefore
	}
	return at
}

// ChunkEntry represents a single chunk (tar.zst archive) in the manifest
type ChunkEntry struct {
	// Chunk identification
	ID      int    `json:"id"`       // Chunk ID
	ShardID int    `json:"shard_id"` // Which shard this chunk belongs to
	S3Key   string `json:"s3_key"`   // Full S3 key (e.g., "uploads/20251206-abc123/shard-0/chunk-0.tar.zst")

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

	// WrittenBy is the CargoShip release whose upload wrote the chunk, such
	// as "0.55.0" (the pipeline's uploader), or whose balance did (#2725).
	// Such a chunk's UncompressedSize is the file bytes archived (#1820), and
	// its files' entries record the sizes they were archived at (#910), so a
	// restore and a deep verify bound its decode by them (#2701). It is
	// absent from a chunk an earlier release wrote, a balance's included,
	// whose decode isn't bounded: no manifest records which release wrote
	// one before it, and before #910 (v0.42.0) a file that grew after the
	// scan could be stored whole, past every size its manifest records (the
	// #2716 review, round 2). It is absent from a chunk holding an archive
	// padding member too, which UncompressedSize doesn't count (round 3). A
	// compaction keeps the field as its chunks record it, where it records
	// its own format Version over theirs (ChunkEntry.WriterVersion).
	WrittenBy string `json:"written_by,omitempty"`

	// Frames is the random-access frame index for this chunk (format 2.1, #436).
	// When the chunk's zstd stream was written as multiple independent frames
	// (one per --frame-size boundary), each FrameEntry maps a byte range of the
	// compressed object to its uncompressed tar span. Absent/nil means the chunk
	// is a single continuous frame (the pre-2.1 layout) and must be read whole.
	Frames []FrameEntry `json:"frames,omitempty"`

	// writerVersion is the format version of the manifest that wrote this chunk.
	// MergeChain sets it, because the merged view carries the newest manifest's
	// Version while still holding older versions' chunks, and what a chunk's
	// fields mean depends on its writer (#971). Empty means the chunk was read
	// from the manifest it is used through. Not serialized.
	writerVersion string

	// recordedIn is the prefix and bucket the manifest that wrote this chunk
	// records, when they aren't those of the manifest c is read through
	// (#2151). MergeChain sets it, as it sets writerVersion. Not serialized.
	recordedIn entryPrefix
}

// entryPrefix is the prefix and bucket (Manifest.Prefix, Manifest.Bucket)
// the manifest that recorded an entry records, where the entry is read
// through a manifest that records another: a merged chain (MergeChain),
// which takes the newest version's, holds older versions' entries, whose
// keys are resolved against their own version's prefix and bucket
// (ObjectKeys). Not set means the entry's own manifest's (#2151). A version
// copied or moved to another prefix records the one it was written under,
// and one copied to another bucket the bucket: a key an uploader before
// v0.16.0 recorded qualified with it, or as a path-style URL, is stripped of
// that bucket. #2141 needs the same for a prefix recorded with a leading
// slash.
type entryPrefix struct {
	prefix, bucket string
	set            bool
}

// recordedUnder returns p, or, when p isn't set and m, the entry's own
// manifest, records another prefix or bucket than merged, the merged view,
// m's.
func (p entryPrefix) recordedUnder(m, merged *Manifest) entryPrefix {
	if p.set || (m.Prefix == merged.Prefix && m.Bucket == merged.Bucket) {
		return p
	}
	return entryPrefix{prefix: m.Prefix, bucket: m.Bucket, set: true}
}

// WriterVersion returns the format version of the manifest that wrote c: the
// one MergeChain recorded, or manifestVersion (the version of the manifest c is
// read through) when c wasn't merged from another (#971).
func (c *ChunkEntry) WriterVersion(manifestVersion string) string {
	if c.writerVersion != "" {
		return c.writerVersion
	}
	return manifestVersion
}

// FrameEntry maps one independent zstd frame within a chunk object to the tar
// bytes it decodes to (format 2.1, #436). Frames tile the chunk object: they are
// contiguous in the compressed stream (CompressedOffset ascending, no gaps) and
// in the uncompressed tar stream. A frame ends at a file boundary, or mid-file
// once it fills (#502), so a file may span several frames, and a reader
// assembles its decoded range across the frames that cover it (#3140; see
// FileEntry.ArchiveOffset).
type FrameEntry struct {
	// CompressedOffset is the byte offset of this frame within the compressed
	// chunk object (the start of the zstd frame magic). A random-access reader
	// issues a ranged GET of [CompressedOffset, CompressedOffset+CompressedSize).
	CompressedOffset int64 `json:"compressed_offset"`
	// CompressedSize is the frame's length in compressed bytes.
	CompressedSize int64 `json:"compressed_size"`
	// UncompressedOffset is the byte offset of this frame's first byte within the
	// chunk's uncompressed tar stream.
	UncompressedOffset int64 `json:"uncompressed_offset"`
	// UncompressedSize is the frame's length after decompression.
	UncompressedSize int64 `json:"uncompressed_size"`
	// Checksum is the SHA-256 (hex) of the frame's *compressed* bytes — exactly
	// the bytes a ranged GET of [CompressedOffset, CompressedOffset+CompressedSize)
	// returns (#439). It lets a reader verify a single frame it fetched, before
	// decoding, without downloading the whole object — the strong per-range
	// content witness the mount/random-access path needs (an S3 ETag is not one).
	// Empty when checksums were disabled at upload; the algorithm is the
	// manifest's ChecksumAlgorithm.
	Checksum string `json:"checksum,omitempty"`
}

// ShardEntry represents a shard (S3 prefix) in the manifest
type ShardEntry struct {
	// Shard identification
	ID     int    `json:"id"`     // Shard ID (0-7 for default 8 shards)
	Prefix string `json:"prefix"` // S3 prefix path (e.g., "uploads/20251206-abc123/shard-0")

	// Statistics
	ChunkCount       int   `json:"chunk_count"`       // Number of chunks in this shard
	FileCount        int64 `json:"file_count"`        // Total files across all chunks
	UncompressedSize int64 `json:"uncompressed_size"` // Total uncompressed size
	CompressedSize   int64 `json:"compressed_size"`   // Total compressed size

	// S3 keys
	ChunkKeys []string `json:"chunk_keys"` // All chunk S3 keys in this shard
}

// ManifestQuery provides query capabilities for the manifest
type ManifestQuery struct {
	manifest    *Manifest
	fileIndex   map[string]*FileEntry   // O(1) lookup by path
	hashIndex   map[string]*FileEntry   // O(1) lookup by ContentHash (Issue #188)
	commitIndex map[string][]*FileEntry // lookup by git commit SHA (Issue #188)
	stageIndex  map[string][]*FileEntry // lookup by DVC stage name (Issue #188)
}

// NewManifestQuery creates a new query interface for a manifest
func NewManifestQuery(m *Manifest) *ManifestQuery {
	mq := &ManifestQuery{manifest: m}
	mq.buildIndices()
	return mq
}

// buildIndices (re)builds all lookup indices from the manifest's file list.
func (mq *ManifestQuery) buildIndices() {
	n := len(mq.manifest.Files)
	mq.fileIndex = make(map[string]*FileEntry, n)
	mq.hashIndex = make(map[string]*FileEntry, n)
	mq.commitIndex = make(map[string][]*FileEntry)
	mq.stageIndex = make(map[string][]*FileEntry)

	// Manifest-level git commit: all files share the same commit when set.
	// Pre-allocate the commit slice to eliminate reallocation on append.
	gitCommit := ""
	if mq.manifest.GitMetadata != nil {
		gitCommit = mq.manifest.GitMetadata.Commit
	}
	if gitCommit != "" {
		mq.commitIndex[gitCommit] = make([]*FileEntry, 0, n)
	}

	for i := range mq.manifest.Files {
		f := &mq.manifest.Files[i]

		mq.fileIndex[f.Path] = f

		if f.ContentHash != "" {
			mq.hashIndex[f.ContentHash] = f
		}

		if gitCommit != "" {
			mq.commitIndex[gitCommit] = append(mq.commitIndex[gitCommit], f)
		}

		if f.DVCMetadata != nil && f.DVCMetadata.Stage != "" {
			mq.stageIndex[f.DVCMetadata.Stage] = append(mq.stageIndex[f.DVCMetadata.Stage], f)
		}
	}
}

// FindFile finds a file by exact path using O(1) hash map lookup
func (mq *ManifestQuery) FindFile(path string) *FileEntry {
	return mq.fileIndex[path]
}

// ListFiles returns all files, optionally filtered by glob pattern
// Pattern matching uses filepath.Match syntax:
//   - "*" matches any sequence of non-separator characters
//   - "?" matches any single non-separator character
//   - "[...]" matches any character in the set
//
// A file matches when the pattern matches its path as recorded, its base name,
// or its path relative to the upload's SourcePath, in slash form (#1433).
// Recorded paths are absolute, so without the last, the documented
// "data/*.csv" matched nothing.
//
// Examples:
//   - "*.log" matches all files ending in .log
//   - "data/*.csv" matches all CSV files in data directory
//   - "**/*.json" would require custom implementation (not supported by filepath.Match)
//
// A malformed pattern matches nothing; check it first with ValidatePattern.
func (mq *ManifestQuery) ListFiles(pattern string) []FileEntry {
	if pattern == "" {
		return mq.manifest.Files
	}

	var matches []FileEntry
	rd := readingOf(mq.manifest.SourcePath, mq.manifest.Files)
	for _, file := range mq.manifest.Files {
		if mq.matchesPattern(rd, pattern, file.Path) {
			matches = append(matches, file)
		}
	}
	return matches
}

// matchesPattern reports whether p, a recorded path, matches pattern as
// ListFiles matches it. rd is how the manifest's paths are read (readingOf).
func (mq *ManifestQuery) matchesPattern(rd pathReading, pattern, p string) bool {
	if ok, err := filepath.Match(pattern, p); err == nil && ok {
		return true
	}
	// The base name, so "*.log" matches "dir/file.log".
	if ok, err := filepath.Match(pattern, filepath.Base(p)); err == nil && ok {
		return true
	}
	// The path relative to the source, in slash form, as restore lays it out
	// (pathReading.relative): a Windows source's paths are slashed first
	// (#1047), judged as restore judges them (#1836), and its root's case is
	// folded (#1826).
	rel := rd.relative(p)
	slashPattern := filepath.ToSlash(pattern)
	if ok, err := path.Match(slashPattern, rel); err == nil && ok {
		return true
	}
	ok, err := path.Match(slashPattern, path.Base(rel))
	return err == nil && ok
}

// ValidatePattern returns an error when pattern is not a valid ListFiles glob,
// which would match nothing (#1433).
func ValidatePattern(pattern string) error {
	if _, err := filepath.Match(pattern, ""); err != nil {
		return fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
	}
	if _, err := path.Match(filepath.ToSlash(pattern), ""); err != nil {
		return fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
	}
	return nil
}

// FilesInShard returns all files in a specific shard
func (mq *ManifestQuery) FilesInShard(shardID int) []FileEntry {
	var files []FileEntry
	for _, file := range mq.manifest.Files {
		if file.ShardID == shardID {
			files = append(files, file)
		}
	}
	return files
}

// FilesInChunk returns all files whose entry records chunkID. A chunk ID is
// unique only among the chunks of the upload that wrote them: a manifest
// dataset prune compacted holds the chunks of every version it merged, each
// numbered from 0 (#1451), and for it this returns the files of every chunk
// with that ID. A file's chunk is the one its S3Key names (#1930).
func (mq *ManifestQuery) FilesInChunk(chunkID int) []FileEntry {
	var files []FileEntry
	for _, file := range mq.manifest.Files {
		if file.ChunkID == chunkID {
			files = append(files, file)
		}
	}
	return files
}

// GetSummary returns a summary of the manifest
func (mq *ManifestQuery) GetSummary() ManifestSummary {
	return ManifestSummary{
		TotalFiles:       mq.manifest.TotalFiles,
		TotalBytes:       mq.manifest.TotalBytes,
		TotalChunks:      mq.manifest.TotalChunks,
		ShardCount:       mq.manifest.ShardCount,
		CompressionRatio: mq.manifest.CompressionRatio,
		UploadID:         mq.manifest.UploadID,
		CreatedAt:        mq.manifest.CreatedAt,
		CompletedAt:      mq.manifest.CompletedAt,
	}
}

// ManifestSummary provides a high-level summary
type ManifestSummary struct {
	TotalFiles       int64
	TotalBytes       int64
	TotalChunks      int
	ShardCount       int
	CompressionRatio float64
	UploadID         string
	CreatedAt        time.Time
	CompletedAt      time.Time
}

// GetShard returns shard metadata for the specified shard ID (Issue #90)
// Returns nil if shard ID is invalid
func (mq *ManifestQuery) GetShard(shardID int) *ShardEntry {
	for i := range mq.manifest.Shards {
		if mq.manifest.Shards[i].ID == shardID {
			return &mq.manifest.Shards[i]
		}
	}
	return nil
}

// CountFiles returns the total number of files in the manifest (Issue #90)
func (mq *ManifestQuery) CountFiles() int64 {
	return mq.manifest.TotalFiles
}

// TotalSize returns the total uncompressed size of all files in bytes (Issue #90)
func (mq *ManifestQuery) TotalSize() int64 {
	return mq.manifest.TotalBytes
}
