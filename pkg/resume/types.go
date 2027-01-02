package resume

import (
	"time"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// UploadState represents the persistent state of an upload session
// Saved locally to ~/.cargoship/state/{upload-id}.json for fast resume
// The commands whose cycles a state records (UploadSettings.Cycle).
const (
	CycleSync      = "sync"
	CycleGhostship = "ghostship"
)

type UploadState struct {
	// Floor is the format floor's marker (#3166): SaveState writes
	// floor.Mark, and LoadState refuses a state without it, which a release
	// before v0.58.0 saved.
	Floor string `json:"format_floor"`

	// Upload identification
	UploadID  string    `json:"upload_id"`
	StartTime time.Time `json:"start_time"`
	LastSave  time.Time `json:"last_save_time"`

	// Source and destination
	SourceDir string `json:"source_dir"`
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix"`
	Region    string `json:"region,omitempty"`

	// Upload configuration
	StorageClass    string `json:"storage_class,omitempty"`
	KMSKeyID        string `json:"kms_key_id,omitempty"`
	EncryptManifest bool   `json:"encrypt_manifest"`
	// ChunkSizeMB is the fixed size, in MB, the upload's chunks were sized
	// to, 0 for adaptive sizes (#1492). #3170: a state saved before v0.51.0
	// recorded create upload's --chunk-size-mb, which nothing applied, and a
	// mark, chunk_size_fixed, told the two apart.
	ChunkSizeMB int `json:"chunk_size_mb,omitempty"`
	ShardCount  int `json:"shard_count,omitempty"`

	// Settings are the rest of the upload's options, which a resume must
	// reproduce (#1011). Every state records them, and LoadState refuses
	// one that doesn't (#3170).
	Settings *UploadSettings `json:"settings,omitempty"`

	// Progress tracking. TotalFiles and TotalBytes are what the scan found;
	// CompletedFiles and CompletedBytes are the files, and their bytes, in
	// chunks stored so far (#1438). A state saved before #1438 has zero totals.
	TotalFiles     int64 `json:"total_files"`
	TotalBytes     int64 `json:"total_bytes"`
	CompletedFiles int64 `json:"completed_files"`
	CompletedBytes int64 `json:"completed_bytes"`

	// Completed is set once the upload's final manifest is written (#1438).
	// Every file stored is not enough: until the manifest is written, the
	// upload is one `cargoship resume` must finish.
	Completed bool `json:"completed,omitempty"`

	// ManifestMayLandAt is when a run ended whose final manifest's write S3
	// may yet store (the #3177 review, round 2): one that got no answer, or
	// that a signal stopped. A ghostship agent times its retirement of the
	// state, and the record of the upload as unfinished, from it, as well as
	// from LastSave, which comes before that write. Zero for none.
	ManifestMayLandAt time.Time `json:"manifest_may_land_at,omitzero"`

	// RefusedParent is set on the state of an upload whose run's check of the
	// version it builds on, this upload, refused the version the run stored,
	// and left what it stored (#2055): a ghostship cycle's, or a resume of
	// one's, and a resume whose delete of what it stored failed (#2060
	// review round 1). The budget counts what the run left, and a resume
	// refuses the state before it writes anything, with a snapshot of that
	// version or without one: completed, the upload was counted twice. A
	// build before v0.52.0 ignores it.
	RefusedParent string `json:"refused_parent,omitempty"`
	// RefusedWhat is what the check found of RefusedParent, as it said it:
	// "was rewritten (as a dataset prune compacts a version)", "was
	// deleted", or "couldn't be checked", with RefusedErr (#2060 review
	// round 1), so a resume's refusal gives the reason the run was refused.
	RefusedWhat string `json:"refused_what,omitempty"`
	// RefusedErr is why the check couldn't run, a 503 SlowDown or a timeout,
	// when it couldn't. Nothing then showed that RefusedParent changed.
	RefusedErr string `json:"refused_err,omitempty"`

	// Shard-level state
	Shards []ShardState `json:"shards,omitempty"`

	// File-level hashing for change detection (optional, can be large)
	FileHashes map[string]string `json:"file_hashes,omitempty"`

	// notPrivateWarned is set once a save of this state warned that it
	// couldn't make the state private (#1440), so a run, which saves its
	// state every 30 s, warns once. It isn't saved.
	notPrivateWarned bool

	// lastWrite is what this process's last save of this state wrote (#3170
	// review, round 3, item 5), so a save over a file that still holds those
	// bytes reads no state before it writes over it. It isn't saved.
	lastWrite writtenState
}

// UploadSettings records the upload options that decide what a resumed upload
// stores and how (#1011). `cargoship resume <id>` rebuilt its pipeline without
// them, so a resumed upload lost its per-file checksums, frame size and
// compression and shard settings, uploaded files its exclusions skip, dropped
// its incremental change set and dataset chain identity, and lost its writer,
// project and dedup settings.
//
// Every field is written as recorded; FileChecksums and FrameSize are written
// even when zero, so an explicit --no-file-checksums or --frame-size 0 survives.
type UploadSettings struct {
	FileChecksums    bool   `json:"file_checksums"`
	FrameSize        int64  `json:"frame_size"`
	CompressionLevel int    `json:"compression_level,omitempty"`
	ShardStrategy    string `json:"shard_strategy,omitempty"`

	ExcludePatterns  []string `json:"exclude_patterns,omitempty"`
	IncludeOnlyFiles []string `json:"include_only_files,omitempty"`

	// Incremental and dataset chain identity, needed whenever IncludeOnlyFiles
	// is: a resumed change set without them would be a "full" version holding
	// only the changed files.
	SyncType         string   `json:"sync_type,omitempty"`
	PreviousUploadID string   `json:"previous_upload_id,omitempty"`
	DeletedPaths     []string `json:"deleted_paths,omitempty"`
	DatasetID        string   `json:"dataset_id,omitempty"`
	VersionOrdinal   int      `json:"version_ordinal,omitempty"`
	// TrackDeletes: whether the sync records deletions (#1757), so the
	// resumed version's manifest records it too. False for an upload. A
	// state that records deletions records it true (#3170).
	TrackDeletes bool `json:"track_deletes"`
	// AllowEmptySource and MaxDeletePercent: the deletion guard the sync was
	// run with (#1450), so a resume that works the version's deletions out
	// again (#1959 review round 2) holds them to the same guard. Zero in a
	// state saved before v0.52.0, which is the default guard: no empty source,
	// and manifest.DefaultMaxDeletePercent.
	AllowEmptySource bool `json:"allow_empty_source,omitempty"`
	MaxDeletePercent int  `json:"max_delete_percent,omitempty"`
	// Replaces: the upload a full version written in place of an
	// incremental one replaced as HEAD (#1890 review round 3), so the resumed
	// version's manifest records it too. "" for any other upload, and in a
	// state saved before v0.52.0.
	Replaces string `json:"replaces,omitempty"`
	// NotBefore: the time a read by date counts the version Replaces names
	// from (#3053), so the resumed full version's manifest records it too.
	// Zero for any other upload, and in a state saved before v0.57.0.
	NotBefore time.Time `json:"not_before,omitzero"`
	// AllowMixedRoots: whether `upload --incremental` was run with
	// --allow-mixed-roots (#1827), so a resume builds on a version of another
	// source root, or on a chain that already has two, only when the upload
	// was allowed to. Nil for an upload that builds on no version, for a
	// cycle (Cycle), which takes no --allow-mixed-roots, and in a state saved
	// before v0.52.0. A resume of such a chain then warns rather than refuses,
	// and says which of these it is (#1863 review round 2).
	AllowMixedRoots *bool `json:"allow_mixed_roots,omitempty"`
	// Cycle is the command whose cycle the upload is (#1625 review):
	// CycleSync for `cargoship sync`, CycleGhostship for a `cargoship
	// ghostship run` agent's, "" for an upload. A cycle saves its snapshot of
	// the version it builds on as an upload does (#1773). The way on from a
	// resume that can't complete is the command's next cycle: an `upload --incremental` records
	// none of the files the cycle found deleted.
	Cycle string `json:"cycle,omitempty"`

	// SourceLink: the upload followed this symbolic link to SourceDir (#1359),
	// so the resumed upload's manifest records it too.
	SourceLink string `json:"source_link,omitempty"`

	WriterID            string            `json:"writer_id,omitempty"`
	ProjectID           string            `json:"project_id,omitempty"`
	Tags                map[string]string `json:"tags,omitempty"`
	EnableDeduplication bool              `json:"enable_deduplication,omitempty"`

	// TagChunks: the upload was run with --tag-chunks (#1077), so the chunks a
	// resume writes carry the lifecycle tag too.
	TagChunks bool `json:"tag_chunks,omitempty"`

	// GitMetadata and DVCPipeline: the provenance `upload --git-metadata`
	// and `--dvc-stage` extracted when the upload started (#2202), which its
	// manifest records. The pipeline embeds them only as it finalizes the
	// manifest, so the partial manifest has neither, and a resume that
	// didn't restore them wrote a manifest with neither. Nil for an upload
	// run without them, and in a state saved before v0.53.0.
	GitMetadata *manifest.GitMetadata `json:"git_metadata,omitempty"`
	DVCPipeline *manifest.DVCPipeline `json:"dvc_pipeline,omitempty"`

	// --auto-tier: the tier selector (nil when off) and the chunking strategy.
	TierChunkingStrategy string        `json:"tier_chunking_strategy,omitempty"`
	Tier                 *TierSettings `json:"tier,omitempty"`

	// TransferMode is how the upload stores its files: TransferModeDirect (one
	// object per file) or TransferModeChunked (packed into chunks). A resume keeps
	// it (#1282). Re-choosing it on resume switched an upload half way: a chunked
	// one went direct and left its stored chunks referenced by no file, and a
	// direct one was packed and orphaned the objects it had stored. Empty in a
	// state saved before it was recorded; the resume then chooses as before.
	TransferMode string `json:"transfer_mode,omitempty"`
}

// The values of UploadSettings.TransferMode.
const (
	TransferModeDirect  = "direct"
	TransferModeChunked = "chunked"
)

// TierSettings records an --auto-tier upload's tier selector.
type TierSettings struct {
	HotDays         int    `json:"hot_days"`
	ColdDays        int    `json:"cold_days"`
	ArchiveDays     int    `json:"archive_days"`
	MaxTier         string `json:"max_tier,omitempty"`
	DefaultClass    string `json:"default_class,omitempty"`
	FallbackToMtime bool   `json:"fallback_to_mtime"`

	// AccessRecords are the access times the upload's runs tiered its files
	// by, keyed by each file's slash-separated path relative to SourceDir
	// (#1825), each with the file the run read (#1835 review). A read between
	// the interrupted run and the resume (Spotlight, a backup tool, an
	// antivirus scan) can refresh a file's access time, and a resume that
	// tiered the files it hadn't stored by their access times then stored
	// cold files as STANDARD, which the first run's tier plan didn't.
	//
	// They are of the files scanned that no saved partial manifest records as
	// stored yet (#1851): a record goes once one does. A resumed run keeps the
	// records of the files its scan hasn't reached, and its own replace the
	// rest (#1729 review F1). A stored file that a resume uploads again, once
	// a change to the source breaks its stored chunk, is tiered in the class
	// it was stored in (#1955 review round 2).
	//
	// Each is "ATIME MTIME SIZE ID": the access time in Unix seconds, the
	// modification time in Unix nanoseconds and the size in bytes, in
	// decimal, and then the scan's identity of the file (its device and inode
	// number, and its birth time where the file system keeps one that no call
	// changes). One string per file keeps the state, which is compact JSON
	// (#1851), small. A resume tiers a file by its recorded access time only
	// while its modification time, size and identity are the recorded ones,
	// and any other file by its own. Nil in a state saved before they were
	// recorded, before the scan reached any file, or once every file recorded
	// is stored.
	AccessRecords map[string]string `json:"access_records,omitempty"`
}

// ShardState tracks the state of a single shard during upload
type ShardState struct {
	ShardID         int   `json:"shard_id"`
	CompletedFiles  int64 `json:"completed_files"`
	CompletedBytes  int64 `json:"completed_bytes"`
	CompletedChunks int   `json:"completed_chunks,omitempty"`

	// Track in-progress multipart uploads for resume
	MultipartUploads []MultipartState `json:"multipart_uploads,omitempty"`
}

// MultipartState tracks an S3 multipart upload for resume capability
type MultipartState struct {
	S3Key          string         `json:"s3_key"`
	UploadID       string         `json:"upload_id"`
	CompletedParts []int          `json:"completed_parts,omitempty"`
	PartETags      map[int]string `json:"part_etags,omitempty"`
}

// Progress returns the upload progress as a percentage (0-100)
func (s *UploadState) Progress() float64 {
	if s.TotalBytes == 0 {
		return 0
	}
	return (float64(s.CompletedBytes) / float64(s.TotalBytes)) * 100
}

// IsComplete reports whether the upload completed: its final manifest is
// written (Completed). It used to compare the file counts, which were never
// set (#1438). Counting is the wrong test anyway: an upload that stored every
// file but was interrupted before its final manifest is still to be resumed.
func (s *UploadState) IsComplete() bool {
	return s.Completed
}

// AllFilesStored reports whether every file the scan found is in a stored
// chunk. The upload may still lack its final manifest; see IsComplete.
func (s *UploadState) AllFilesStored() bool {
	return s.TotalFiles > 0 && s.CompletedFiles >= s.TotalFiles
}

// Age returns how long ago the upload started
func (s *UploadState) Age() time.Duration {
	return time.Since(s.StartTime)
}

// TimeSinceLastSave returns how long since the last state save
func (s *UploadState) TimeSinceLastSave() time.Duration {
	return time.Since(s.LastSave)
}
