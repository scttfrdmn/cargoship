package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/klauspost/compress/zstd"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/internal/zstdlimit"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// RebalanceConfig configures shard rebalancing
type RebalanceConfig struct {
	// ImbalanceThreshold is the size variance ratio to trigger rebalancing
	// A value of 2.0 means rebalance if largest shard is >2x the average
	ImbalanceThreshold float64

	// DryRun if true, only analyze and report without making changes
	DryRun bool

	// S3 configuration for execution (required if not DryRun)
	S3Client        *s3.Client // S3 client for downloading/uploading chunks
	Bucket          string     // S3 bucket name
	Prefix          string     // S3 prefix
	UploadID        string     // Upload ID
	CompressionType string     // Compression type (e.g., "zstd")
	TagChunks       bool       // #1077: write new chunks with the lifecycle tag (--tag-chunks)

	// Confirm, if set, is called on execution once the source chunks are
	// inspected and their class is known, before anything is read or written:
	// class is the one the new chunks are written in, sources the chunks they
	// come from. An error from it cancels the rebalance and is returned as is.
	Confirm func(class types.StorageClass, sources []SourceChunk) error

	// ReadElsewhere, if set, is called on execution for each source chunk
	// S3 holds at another key than its own, key, the one its manifest
	// records, resolved: found, one of its alternates
	// (manifest.ObjectKeys.Alternates), where the rebalance reads it, and
	// deletes it once it vacates it. It is called once the source chunks
	// are inspected, before Confirm, for each HeadObject found elsewhere,
	// and again as each is read, for each GetObject found elsewhere, before
	// anything is written. An error from it cancels the rebalance, with
	// nothing written: once inspected, it is returned as it is, and as read,
	// wrapped (#3010 review, round 3, 3). A caller that checked a chunk's
	// key before it planned learns of any other key S3 answers for it at.
	ReadElsewhere func(ctx context.Context, key, found string) error
}

// SourceChunk is a chunk a rebalance reads files from, as HeadObject found it
// before anything was written (#1531).
type SourceChunk struct {
	Key           string              // the object key it was found at
	Class         types.StorageClass  // its storage class; STANDARD when S3 reports none
	ArchiveStatus types.ArchiveStatus // the INTELLIGENT_TIERING archive tier it is in, if any
	Restored      bool                // a restored copy of it is ready to read
	Size          int64               // its size in bytes
	LastModified  time.Time           // when it was written: its minimum storage duration counts from here
	Vacated       bool                // no file references it after the moves, so it is deleted once the new manifest is stored
	// SSE and SSEKMSKeyID are how S3 reported it encrypted, and its KMS key
	// for SSE-KMS; Headed is set when HeadObject found it so
	// (InspectSourceChunks). balance judges by them, before it writes,
	// whether the files it moves out of it would leave a KMS key, with no
	// HEAD of its own (the #2641 review, round 7, 3). A SourceChunk built
	// otherwise isn't Headed.
	SSE         types.ServerSideEncryption
	SSEKMSKeyID string
	Headed      bool
	// Resolved is the key its manifest records, resolved
	// (manifest.ResolveObjectKey): Key differs when S3 held it at another
	// (InspectSourceChunks).
	Resolved string
}

// Archived reports whether c can't be read until it is restored: a GLACIER or
// DEEP_ARCHIVE chunk, or one in an INTELLIGENT_TIERING archive tier, with no
// restored copy ready.
func (c SourceChunk) Archived() bool {
	if c.Restored {
		return false
	}
	return c.Class == types.StorageClassGlacier || c.Class == types.StorageClassDeepArchive ||
		c.ArchiveStatus == types.ArchiveStatusArchiveAccess || c.ArchiveStatus == types.ArchiveStatusDeepArchiveAccess
}

// where names c's class, and its INTELLIGENT_TIERING tier when it is in an
// archive one.
func (c SourceChunk) where() string {
	switch c.ArchiveStatus {
	case types.ArchiveStatusArchiveAccess:
		return string(c.Class) + "'s Archive Access tier"
	case types.ArchiveStatusDeepArchiveAccess:
		return string(c.Class) + "'s Deep Archive Access tier"
	}
	return string(c.Class)
}

// ShardBalance represents the balance state of shards
type ShardBalance struct {
	TotalSize      int64        // Total size across all shards
	AverageSize    float64      // Average size per shard
	MaxSize        int64        // Size of largest shard
	MinSize        int64        // Size of smallest shard
	SizeVariance   float64      // Max/Avg ratio (imbalance factor)
	IsBalanced     bool         // True if within threshold; false with UnattributedEntries, which the counts leave out
	ShardStats     []ShardStats // Per-shard statistics
	ImbalanceRatio float64      // Actual imbalance ratio detected
	Recommendation string       // Human-readable recommendation

	// OtherUploadsFiles is how many of the manifest's files, not counting
	// duplicates, another upload stored (manifest.EntryOwners), as a
	// manifest dataset prune compacted lists those of each version it
	// merged. They are in that upload's shards, not the manifest's, so the
	// shards' statistics don't count them, and a balance leaves them where
	// they are (#2659). OtherUploads are the IDs of the uploads that stored
	// them, sorted.
	OtherUploadsFiles int
	OtherUploads      []string

	// NoGain is set when the shards aren't balanced, but no move of a whole
	// file lowers the imbalance, so a rebalance moves nothing (#2629): a
	// one-file upload over four shards, say. balance's misbalanced guard
	// doesn't check such a version, as a rebalance writes and deletes
	// nothing (#2658).
	NoGain bool

	// UnattributedEntries is how many of the manifest's file and chunk
	// entries name an object whose key names no upload under its prefix
	// (manifest.EntryOwners.Owner), in a manifest that may list another
	// upload's entries, as a version dataset prune compacted, and an
	// incremental version, can, so whether the manifest's own upload stored
	// it or another one did can't be told. The shards' statistics don't
	// count them, and a balance refuses the manifest (RebalanceShards): it
	// counts and moves only the manifest's own files, and deletes the chunks
	// it vacates (the review of #2665). Of a manifest that can list no other
	// upload's entry, every entry is its own, whatever its key (the review of
	// #2665, rounds 3 and 4).
	// UnattributedKeys are their keys, sorted, each once.
	UnattributedEntries int
	UnattributedKeys    []string
}

// ShardStats contains statistics for a single shard
type ShardStats struct {
	ShardID          int     // Shard identifier
	FileCount        int64   // Number of files
	UncompressedSize int64   // Total uncompressed size
	CompressedSize   int64   // Total compressed size
	ChunkCount       int     // Number of chunks
	SizeRatio        float64 // Size relative to average (1.0 = average)
	Status           string  // "underloaded", "balanced", "overloaded"
}

// RebalanceResult represents the outcome of a rebalancing operation
type RebalanceResult struct {
	Success         bool               // Whether rebalancing succeeded
	InitialBalance  ShardBalance       // Balance before rebalancing
	FinalBalance    ShardBalance       // Balance after rebalancing
	FilesReassigned int                // Number of files moved between shards
	ShardsAffected  []int              // Shard IDs that were modified
	NewManifest     *manifest.Manifest // Updated manifest
	Recommendation  string             // Human-readable recommendation
	Plan            *RebalancePlan     // Detailed rebalancing plan
	Error           error              // Error if rebalancing failed

	// Refusal is, of a dry run, the refusal execution of its plan would
	// make before reading or writing anything: of an encrypted upload (#903,
	// #2843). Nil for none, and always for an execution, which returns it.
	Refusal *RefusalError

	// ObsoleteChunkKeys are the object keys (resolved against the manifest's
	// prefix) of source chunks that no entry references after the moves. They are
	// NOT deleted by RebalanceShards: delete them with DeleteObsoleteChunks only
	// after the updated manifest is stored, or a failure in between would leave
	// the old manifest pointing at deleted objects (#903).
	ObsoleteChunkKeys []string

	// KeptPriorKeys are the keys of vacated source chunks that were read at
	// their prior key (#1637) and are not in ObsoleteChunkKeys, because an
	// upload is stored in that key's root and the object there may be its
	// (obsoleteAt). Nothing this upload stores references them once its
	// manifest is updated, so they stay, still billed, until whoever owns them
	// deletes them (#1691).
	KeptPriorKeys []string

	// NewChunkKeys are the object keys of the chunks the rebalance wrote,
	// and of one whose write failed, which S3 may have stored all the same
	// (#1781). Each is new: its chunk ID is above every one the manifest
	// records. Nothing names them until the updated manifest is stored, so a
	// caller whose later step fails before then deletes them
	// (RemoveNewChunks). RebalanceShards does so itself when it fails.
	NewChunkKeys []string

	// StorageClass is the class the new chunks were written in: the one every
	// source chunk is in (#1531). SourceChunks are those chunks. Both are set
	// on execution only.
	StorageClass types.StorageClass
	SourceChunks []SourceChunk
}

// RebalancePlan represents a plan for redistributing files between shards
type RebalancePlan struct {
	Moves          []FileMove   // Individual file movements
	TargetBalance  ShardBalance // Expected balance after rebalancing
	TotalBytes     int64        // Total bytes to be moved
	ChunksAffected int          // Number of chunks that will be modified
}

// FileMove represents moving a single file from one shard to another. The
// file is read from the chunk its entry's S3Key names (sourceChunkKey), not
// the one SourceChunk numbers (#1930).
type FileMove struct {
	File        manifest.FileEntry // File to move
	SourceShard int                // Current shard ID
	TargetShard int                // Destination shard ID
	SourceChunk int                // Current chunk ID, as recorded; not unique in a compacted manifest
	TargetChunk int                // New chunk ID (TBD during execution)
}

// sourceChunkKey is the key, as the manifest records it, of the chunk mv's
// file is read from: the one the file's entry names. #1930: a chunk's ID is
// unique only among the chunks of the upload that wrote it, and a manifest
// dataset prune compacted holds the chunks of every version it merged, each
// numbered from 0 (#1451), so its chunks 0 of shard 0 are several. Balance
// found a moved file's chunk by that ID, read the file from the first chunk
// with it, and stored those bytes as the file: another version's, where that
// chunk holds the file at the same size. A chunk's key is its own, and is how
// restore, verify --deep and the compaction itself (MergeChain) find it.
func (mv FileMove) sourceChunkKey() string { return mv.File.S3Key }

// chunksByKey indexes m's chunks by the key each records.
func chunksByKey(m *manifest.Manifest) map[string]*manifest.ChunkEntry {
	out := make(map[string]*manifest.ChunkEntry, len(m.Chunks))
	for i := range m.Chunks {
		if _, ok := out[m.Chunks[i].S3Key]; !ok {
			out[m.Chunks[i].S3Key] = &m.Chunks[i]
		}
	}
	return out
}

// checkRecordedChecksum returns an error when ef's bytes, read from the chunk
// at key, aren't the ones the checksum its entry records vouches for (#1930),
// as restore never writes a file that fails its checksum (#270). A balance
// stores the bytes it reads as the file, under a digest of the chunk it
// builds, which then vouches for them. An entry with no checksum, or one in
// an algorithm that can't be recomputed here, is not checked.
func checkRecordedChecksum(m *manifest.Manifest, key string, ef extractedFile) error {
	if ef.Entry.Checksum == "" || (m.ChecksumAlgorithm != "" && m.ChecksumAlgorithm != manifest.ChecksumAlgorithmSHA256) {
		return nil
	}
	sum := sha256.Sum256(ef.Data)
	if hex.EncodeToString(sum[:]) != ef.Entry.Checksum {
		return fmt.Errorf("file %s read from chunk %s doesn't match the checksum its manifest records, so it isn't "+
			"moved and nothing is written. A balance by a release from v0.31.0 to v0.51.1 of a version prune compacted "+
			"may have stored another version's bytes as the file: run `verify --deep` on the version, and don't run "+
			"`dataset prune` on its dataset or `delete` it until it is repaired "+
			"(https://github.com/scttfrdmn/cargoship/issues/1940)", ef.Entry.Path, key)
	}
	return nil
}

// extractedFile holds file data extracted from a chunk
type extractedFile struct {
	Entry manifest.FileEntry // File metadata
	Data  []byte             // File contents
	// Header is the file's tar header in the chunk it was read from (#1954),
	// whose mode, owner and group the new chunk records for it. nil writes
	// the defaults of rebalancedHeader.
	Header *tar.Header
}

// AnalyzeShardBalance analyzes the current shard distribution for imbalance.
// It counts only the manifest's own files (ShardBalance.OtherUploadsFiles,
// ShardBalance.UnattributedEntries).
func AnalyzeShardBalance(m *manifest.Manifest, threshold float64) (*ShardBalance, error) {
	if m == nil {
		return nil, fmt.Errorf("manifest cannot be nil")
	}

	if len(m.Shards) == 0 {
		return nil, fmt.Errorf("manifest has no shards")
	}

	// #2659: a manifest that lists an entry that isn't its own has its
	// shards counted from its own entries, as a balance leaves them
	// (manifest.RecomputeShardStats). A balance by a release before v0.55.0
	// stored statistics that counted the other uploads' entries with the same
	// shard IDs as the manifest's. The review of #2665, finding C: any such
	// entry, a duplicate file or a chunk entry too. Only a file that isn't a
	// duplicate decided it, so a compacted version whose merged files are all
	// duplicates, or that keeps only a merged version's chunk entry, was
	// judged, planned and called one nothing would be gained on by the
	// statistics it stored. The review of #2665, round 2, finding 2: or one
	// never stored (#902), which a recount before v0.55.0 counted in the
	// shard its entry records, and the plan never moves: the analysis judged
	// a shard by bytes no move takes out of it, and the plan moved what was
	// there. The analysis, the plan and the recount a balance stores count
	// from one basis, the files and chunks the upload stored. A manifest
	// that lists only its own stored entries keeps the statistics it stores,
	// which its upload wrote or a balance since recounted the same way.
	// Recounted, a direct upload's, which
	// count no file because a balance moves none of its files, would count
	// each of its files in shard 0, as files to move.
	shards := m.Shards
	own := ownershipOf(m)
	if own.notOwn {
		recounted := *m
		recounted.Shards = slices.Clone(m.Shards)
		recounted.RecomputeShardStats()
		shards = recounted.Shards
	}

	// Gather per-shard stats
	shardStats := make([]ShardStats, len(shards))
	for i, shard := range shards {
		shardStats[i] = ShardStats{
			ShardID:          shard.ID,
			FileCount:        shard.FileCount,
			UncompressedSize: shard.UncompressedSize,
			CompressedSize:   shard.CompressedSize,
			ChunkCount:       shard.ChunkCount,
		}
	}
	b := summarizeShardStats(shardStats, threshold)
	b.OtherUploadsFiles, b.OtherUploads = own.otherFiles, own.others
	b.UnattributedEntries, b.UnattributedKeys = own.unattributed, own.unattributedKeys
	if b.UnattributedEntries > 0 {
		// The review of #2665, round 8: counts that leave those entries out
		// can't say the shards are balanced. IsBalanced came from them, so
		// --format json said true while the table said UNKNOWN and a
		// balance refused the manifest.
		b.IsBalanced = false
		b.Recommendation = "A balance refuses this upload: it can't tell which upload stored some of the objects " +
			"its manifest names (below)"
		return b, nil
	}
	// #2629: an imbalance no move of a whole file lowers, such as a one-file
	// upload's over four shards, isn't one to rebalance: RebalanceShards
	// would move nothing.
	if !b.IsBalanced {
		if plan, err := createRebalancePlan(m, b, threshold); err == nil && !plan.lowers(b) {
			b.NoGain = true
			b.Recommendation = fmt.Sprintf("Largest shard is %.2fx average (threshold: %.2fx), but moving whole "+
				"files can't lower that, so a rebalance would move nothing", b.ImbalanceRatio, threshold)
		}
	}
	return b, nil
}

// entryOwnership is what manifest.EntryOwners tells of a manifest's
// entries. An entry never stored (#902) names no object, so it is no
// upload's, and not unattributed either.
type entryOwnership struct {
	// otherFiles counts the files, not counting duplicates, another upload
	// stored, and others are those uploads' IDs, sorted.
	otherFiles int
	others     []string
	// unattributed counts the file and chunk entries whose upload can't be
	// told, and unattributedKeys are their keys, sorted, each once.
	unattributed     int
	unattributedKeys []string
	// notOwn is whether any file or chunk entry, a duplicate too, is
	// another upload's, one whose upload can't be told, or one never stored
	// (#902): whether the manifest's statistics may count an entry its own
	// recount doesn't (manifest.RecomputeShardStats).
	notOwn bool
}

// ownershipOf returns the entryOwnership of m's entries. A direct upload's
// is none: it stores each file as its own object, which a balance never
// moves, and a release before v0.31.0 keyed those under no upload. Its
// unattributed entries are those manifest.UnattributedEntries tells.
func ownershipOf(m *manifest.Manifest) entryOwnership {
	var own entryOwnership
	if m.IsDirectUpload() {
		return own
	}
	own.unattributed, own.unattributedKeys = manifest.UnattributedEntries(m)
	own.notOwn = own.unattributed > 0
	owners := manifest.NewEntryOwners(m)
	ids := map[string]bool{}
	note := func(key string, file *manifest.FileEntry) {
		id, ok := owners.Owner(key)
		if ok && id == m.UploadID {
			return
		}
		// Another upload's, one whose upload can't be told, or, with no
		// key, one never stored (#902).
		own.notOwn = true
		if ok && file != nil && !file.IsDuplicate {
			own.otherFiles++
			ids[id] = true
		}
	}
	for i := range m.Files {
		note(m.Files[i].S3Key, &m.Files[i])
	}
	for i := range m.Chunks {
		note(m.Chunks[i].S3Key, nil)
	}
	own.others = slices.Sorted(maps.Keys(ids))
	return own
}

// UnattributedNote says, of a balance b with entries whose upload can't be
// told (UnattributedEntries), why a balance refuses it, naming up to five of
// their keys. It is "" for one with none.
func (b *ShardBalance) UnattributedNote() string {
	if b.UnattributedEntries == 0 {
		return ""
	}
	return manifest.DescribeUnattributed(b.UnattributedEntries, b.UnattributedKeys) + ". A balance counts and moves " +
		"only this upload's own files, and deletes the chunks it vacates, but can't tell whether this upload " +
		"stored those objects or another one did, as a version dataset prune compacted lists the entries of each " +
		"version it merged, so it doesn't guess"
}

// OtherUploadsNote says, of a balance b with files of other uploads
// (OtherUploadsFiles), that it leaves them where they are. It is "" for one
// with none.
func (b *ShardBalance) OtherUploadsNote() string {
	if b.OtherUploadsFiles == 0 {
		return ""
	}
	ids := b.OtherUploads
	more := ""
	if len(ids) > 5 {
		ids, more = ids[:5], fmt.Sprintf(" and %d more", len(ids)-5)
	}
	files, uploads := "files", "uploads"
	if b.OtherUploadsFiles == 1 {
		files = "file"
	}
	if len(b.OtherUploads) == 1 {
		uploads = "upload"
	}
	return fmt.Sprintf("%d %s of other %s (%s%s) left where they are: a balance counts and moves only this upload's "+
		"own files. A version dataset prune compacted lists those of the versions it merged, which stay in the shards "+
		"of the uploads that stored them (#2659)", b.OtherUploadsFiles, files, uploads, strings.Join(ids, ", "), more)
}

// summarizeShardStats is the balance of shards whose stats are shardStats
// (their sizes and counts; the ratios and statuses are set here) at
// threshold. AnalyzeShardBalance summarizes a manifest's shards, and a plan
// the sizes its moves leave (#1571).
func summarizeShardStats(shardStats []ShardStats, threshold float64) *ShardBalance {
	var totalSize int64
	var minSize, maxSize int64 = math.MaxInt64, 0
	for _, s := range shardStats {
		totalSize += s.UncompressedSize
		if s.UncompressedSize < minSize {
			minSize = s.UncompressedSize
		}
		if s.UncompressedSize > maxSize {
			maxSize = s.UncompressedSize
		}
	}

	// Calculate average size
	avgSize := float64(totalSize) / float64(len(shardStats))

	// Calculate size ratios and status for each shard
	for i := range shardStats {
		if avgSize > 0 {
			shardStats[i].SizeRatio = float64(shardStats[i].UncompressedSize) / avgSize
		} else {
			shardStats[i].SizeRatio = 0
		}

		// Determine status based on threshold
		if shardStats[i].SizeRatio > threshold {
			shardStats[i].Status = "overloaded"
		} else if shardStats[i].SizeRatio < (1.0 / threshold) {
			shardStats[i].Status = "underloaded"
		} else {
			shardStats[i].Status = "balanced"
		}
	}

	// Calculate imbalance ratio (max/avg)
	var imbalanceRatio float64
	if avgSize > 0 {
		imbalanceRatio = float64(maxSize) / avgSize
	}

	// Determine if balanced
	isBalanced := imbalanceRatio <= threshold

	// Generate recommendation
	var recommendation string
	if isBalanced {
		recommendation = fmt.Sprintf("Shards are well-balanced (%.2fx max/avg ratio)", imbalanceRatio)
	} else {
		recommendation = fmt.Sprintf("Rebalancing recommended: largest shard is %.2fx average (threshold: %.2fx)",
			imbalanceRatio, threshold)
	}

	// Sort shard stats by size (descending) for display
	sort.Slice(shardStats, func(i, j int) bool {
		return shardStats[i].UncompressedSize > shardStats[j].UncompressedSize
	})

	return &ShardBalance{
		TotalSize:      totalSize,
		AverageSize:    avgSize,
		MaxSize:        maxSize,
		MinSize:        minSize,
		SizeVariance:   imbalanceRatio,
		IsBalanced:     isBalanced,
		ShardStats:     shardStats,
		ImbalanceRatio: imbalanceRatio,
		Recommendation: recommendation,
	}
}

// DefaultRebalanceConfig returns default rebalancing configuration
func DefaultRebalanceConfig() *RebalanceConfig {
	return &RebalanceConfig{
		ImbalanceThreshold: 2.0, // Rebalance if max > 2x average
		DryRun:             false,
	}
}

// createRebalancePlan generates a plan for redistributing files between
// shards. Its TargetBalance is the balance its moves leave, at threshold.
func createRebalancePlan(m *manifest.Manifest, balance *ShardBalance, threshold float64) (*RebalancePlan, error) {
	avgSize := balance.AverageSize

	// Build shard info map for quick lookups, from the analysis (#2659): of a
	// manifest that lists other uploads' files, it counts its own.
	shardSizes := make(map[int]int64)
	for _, stat := range balance.ShardStats {
		shardSizes[stat.ShardID] = stat.UncompressedSize
	}

	// Create file-to-shard mapping. #2659: of the manifest's own files only.
	// A file another upload stored, as a compacted manifest lists for each
	// version it merged, is in that upload's shard: its shard ID numbers
	// that upload's shards, not this one's. It was taken to be in this
	// upload's shard with its ID, and moved out of it, rewriting the other
	// upload's bytes under this one's root and deleting that upload's chunk
	// once it was vacated; one with an ID past this upload's shard count was
	// never counted or moved, and nothing said so. It stays where it is, and
	// the analysis says how many there are (ShardBalance.OtherUploadsFiles).
	// Nor is a file moved that was never stored (#902), or whose upload
	// can't be told, which RebalanceShards refuses (the review of #2665).
	owners := manifest.NewEntryOwners(m)
	filesByShard := make(map[int][]manifest.FileEntry)
	for _, file := range m.Files {
		// Skip duplicate files (they don't take up space)
		if file.IsDuplicate || !owners.Own(file.S3Key) {
			continue
		}
		filesByShard[file.ShardID] = append(filesByShard[file.ShardID], file)
	}

	// Sort files within each shard by size (ascending) for greedy selection
	for shardID := range filesByShard {
		files := filesByShard[shardID]
		sort.Slice(files, func(i, j int) bool {
			return files[i].Size < files[j].Size
		})
	}

	// Identify overloaded and underloaded shards
	var overloaded, underloaded []int
	for _, stat := range balance.ShardStats {
		switch stat.Status {
		case "overloaded":
			overloaded = append(overloaded, stat.ShardID)
		case "underloaded":
			underloaded = append(underloaded, stat.ShardID)
		}
	}

	// Sort overloaded shards by size (descending - tackle worst first)
	sort.Slice(overloaded, func(i, j int) bool {
		return shardSizes[overloaded[i]] > shardSizes[overloaded[j]]
	})

	// Sort underloaded shards by size (ascending - fill smallest first)
	sort.Slice(underloaded, func(i, j int) bool {
		return shardSizes[underloaded[i]] < shardSizes[underloaded[j]]
	})

	// Greedy redistribution algorithm
	var moves []FileMove
	var totalBytes int64
	chunksAffected := make(map[string]bool)

	// refs counts the entries that reference each chunk, duplicates included,
	// as the executor counts them when it works out which chunks a balance
	// vacates. takenFrom holds the chunks an earlier move of this plan took a
	// file from. Together they say which move finishes emptying a chunk
	// (#2629).
	refs := make(map[string]int, len(m.Files))
	for _, file := range m.Files {
		refs[manifest.ResolveObjectKey(m.Prefix, m.Bucket, file.S3Key)]++
	}
	takenFrom := make(map[string]bool)

	for _, srcShard := range overloaded {
		// Calculate how much to move from this shard
		excessSize := shardSizes[srcShard] - int64(avgSize)
		if excessSize <= 0 {
			continue
		}

		// Select files to move (smallest first for easier distribution)
		files := filesByShard[srcShard]
		var moved int64

		for _, file := range files {
			if moved >= excessSize {
				break // Moved enough from this shard
			}

			// Find best target shard (most underloaded)
			targetShard := -1
			for _, tgtShard := range underloaded {
				deficit := int64(avgSize) - shardSizes[tgtShard]
				if deficit > 0 && file.Size <= deficit {
					targetShard = tgtShard
					break
				}
			}

			chunk := manifest.ResolveObjectKey(m.Prefix, m.Bucket, file.S3Key)
			if targetShard == -1 {
				// No deficit fits the file, so it goes to the first
				// underloaded shard it leaves smaller than its source is now
				// (#2629), which never makes the largest shard larger. Any
				// underloaded shard smaller than the source took it, which
				// could leave the target larger than the source had been:
				// "2.50x → 2.75x".
				//
				// A move that leaves the target exactly as large as the
				// source was only swaps the two shards, so it gains nothing,
				// and under --execute it rewrites the file's bytes and may
				// delete a chunk early. It is taken only when it finishes
				// emptying a chunk an earlier move of this plan took from:
				// that frees the chunk, so the bytes moved out of it stop
				// being stored twice. A plan that runs must still lower the
				// imbalance as a whole (lowers).
				empties := takenFrom[chunk] && refs[chunk] == 1
				for _, tgtShard := range underloaded {
					after := shardSizes[tgtShard] + file.Size
					if after < shardSizes[srcShard] || (after == shardSizes[srcShard] && empties) {
						targetShard = tgtShard
						break
					}
				}
			}

			if targetShard == -1 {
				// Still no target - skip this file
				continue
			}

			// Create move
			moves = append(moves, FileMove{
				File:        file,
				SourceShard: srcShard,
				TargetShard: targetShard,
				SourceChunk: file.ChunkID,
				TargetChunk: -1, // Will be assigned during execution
			})

			// Update virtual sizes
			shardSizes[srcShard] -= file.Size
			shardSizes[targetShard] += file.Size
			moved += file.Size
			totalBytes += file.Size

			// Track affected chunks, by key (#1930)
			chunksAffected[file.S3Key] = true
			refs[chunk]--
			takenFrom[chunk] = true
		}
	}

	// The balance the moves leave. #1571: this copied the initial balance and
	// replaced only the per-shard stats, so the projected imbalance ratio,
	// sizes and verdict were the initial ones whatever the plan did. Shard
	// sizes and file counts follow the moves; compressed sizes and chunk
	// counts stay as they are, since the new chunks aren't written yet.
	filesMoved := make(map[int]int64)
	for _, mv := range moves {
		filesMoved[mv.SourceShard]--
		filesMoved[mv.TargetShard]++
	}
	projectedStats := make([]ShardStats, len(balance.ShardStats))
	copy(projectedStats, balance.ShardStats)
	for i := range projectedStats {
		projectedStats[i].UncompressedSize = shardSizes[projectedStats[i].ShardID]
		projectedStats[i].FileCount += filesMoved[projectedStats[i].ShardID]
	}

	plan := &RebalancePlan{
		Moves:          moves,
		TargetBalance:  *summarizeShardStats(projectedStats, threshold),
		TotalBytes:     totalBytes,
		ChunksAffected: len(chunksAffected),
	}

	return plan, nil
}

// lowers reports whether p's moves leave a lower imbalance than initial, the
// balance it was planned from (#2629). A plan with no moves leaves it as it
// is.
func (p *RebalancePlan) lowers(initial *ShardBalance) bool {
	return len(p.Moves) > 0 && p.TargetBalance.ImbalanceRatio < initial.ImbalanceRatio
}

// RebalanceShards analyzes and rebalances shard distribution
// Returns a RebalanceResult with before/after state and modified manifest.
// It returns an error whenever the result isn't a success: a nil error means
// result.Success.
func RebalanceShards(ctx context.Context, m *manifest.Manifest, config *RebalanceConfig) (*RebalanceResult, error) {
	if config == nil {
		config = DefaultRebalanceConfig()
	}

	// Analyze initial balance
	initialBalance, err := AnalyzeShardBalance(m, config.ImbalanceThreshold)
	if err != nil {
		return nil, fmt.Errorf("failed to analyze shard balance: %w", err)
	}

	// The review of #2665, finding A: an entry whose upload can't be told,
	// of a manifest that may list another upload's entries, was counted and
	// moved as the manifest's own, and the chunk it vacated deleted, which
	// can be another upload's. Refused before anything is read or written,
	// as a dry run too: whether the shards are balanced depends on whose
	// those entries are. A manifest that can list no other upload's entry
	// has none (rounds 3 and 4).
	if note := initialBalance.UnattributedNote(); note != "" {
		return nil, &RefusalError{Reason: note + "; nothing was read or written"}
	}

	result := &RebalanceResult{
		InitialBalance: *initialBalance,
	}

	// Check if rebalancing is needed
	if initialBalance.IsBalanced {
		result.Success = true
		result.FinalBalance = *initialBalance
		result.Recommendation = "No rebalancing needed - shards are already balanced"
		return result, nil
	}

	// Create rebalancing plan
	plan, err := createRebalancePlan(m, initialBalance, config.ImbalanceThreshold)
	if err != nil {
		return nil, fmt.Errorf("failed to create rebalance plan: %w", err)
	}

	// #2629: a plan that doesn't lower the imbalance is nothing to move, and
	// nothing is read or written, as for a balanced upload. One was carried
	// out whatever it did: a one-file upload's chunk was rewritten into
	// another shard, "4.00x → 4.00x", and the vacated one deleted, on every
	// run.
	if !plan.lowers(initialBalance) {
		result.Success = true
		result.FinalBalance = *initialBalance
		result.Recommendation = fmt.Sprintf(
			"No rebalancing possible - moving whole files can't lower the imbalance (%.2fx max/avg), so nothing is moved",
			initialBalance.ImbalanceRatio)
		return result, nil
	}

	result.Plan = plan
	result.FilesReassigned = len(plan.Moves)

	// Track which shards are affected
	shardsAffected := make(map[int]bool)
	srcShards, dstShards := make(map[int]bool), make(map[int]bool)
	for _, move := range plan.Moves {
		shardsAffected[move.SourceShard] = true
		shardsAffected[move.TargetShard] = true
		srcShards[move.SourceShard] = true
		dstShards[move.TargetShard] = true
	}
	for shardID := range shardsAffected {
		result.ShardsAffected = append(result.ShardsAffected, shardID)
	}

	// #2516 review, nit 2: the new chunks' IDs are checked against the
	// highest offset a run may draw and a new chunk for each shard files move
	// to, before a dry run returns and before the run reads anything. Checked
	// only at step 3, the run refused after it had downloaded the source
	// chunks, which S3 bills, and a dry run passed what the run then refused.
	if _, err := newChunkIDs(m.Chunks, rebalanceIDSpace-1, len(dstShards), "a random offset of up to %d"); err != nil {
		return nil, &RefusalError{Reason: err.Error() + "; nothing was read or written"}
	}

	// #903: rebalancing re-uploads chunks without the upload's KMS settings and the
	// caller rewrites the manifest in plaintext, so an encrypted upload would be
	// silently downgraded (and an encrypted manifest left pointing at the old keys).
	// #2843: a dry run still plans the moves, as v0.54.0 documented, and says
	// execution refuses them (Refusal). It said nothing of it, so balance
	// --dry-run exited 0 where --execute refused.
	var encrypted *RefusalError
	if e := m.Encryption; e != nil && (e.Enabled || e.ManifestEncrypted || e.DataKMSKeyID != "") {
		encrypted = &RefusalError{Reason: "rebalancing an encrypted upload is not supported: the new chunks and " +
			"manifest would not carry its encryption; nothing was read or written"}
		if !config.DryRun {
			return nil, encrypted
		}
	}

	// If dry run, return plan without executing. #1571: the shard counts were
	// both half the shards the moves touch.
	if config.DryRun {
		result.Success = true
		result.Refusal = encrypted
		result.FinalBalance = plan.TargetBalance
		result.Recommendation = fmt.Sprintf(
			"DRY RUN: Would rebalance %d files (%.2f GB) from %d overloaded shard(s) to %d underloaded shard(s). "+
				"Projected imbalance: %.2fx → %.2fx",
			len(plan.Moves),
			float64(plan.TotalBytes)/(1024*1024*1024),
			len(srcShards),
			len(dstShards),
			initialBalance.ImbalanceRatio,
			plan.TargetBalance.ImbalanceRatio)
		return result, nil
	}

	// #1531: the new chunks are written in the class of the chunks they come
	// from, which is found before anything is read or written. Every chunk
	// used to be rewritten as STANDARD, and an archived one failed GetObject
	// partway through.
	if config.S3Client == nil {
		return nil, fmt.Errorf("S3 client required for rebalancing execution")
	}
	sources, err := InspectSourceChunks(ctx, config.S3Client, config.Bucket, m, plan)
	if err != nil {
		return nil, err
	}
	if err := readElsewhere(ctx, config, sources); err != nil {
		return nil, err
	}
	class, err := RebalanceStorageClass(sources)
	if err != nil {
		return nil, err
	}
	result.StorageClass, result.SourceChunks = class, sources
	if config.Confirm != nil {
		if err := config.Confirm(class, sources); err != nil {
			return nil, err
		}
	}

	// Execute rebalancing. #1781: a failure deletes the chunks it wrote; they
	// were left, billed, with nothing naming them.
	err = executeRebalancing(ctx, m, plan, result, config, class)
	if err != nil {
		result.Error = err
		return result, RemoveNewChunks(ctx, config.S3Client, config.Bucket, result.NewChunkKeys,
			fmt.Errorf("rebalancing execution failed: %w", err))
	}

	finalBalance, err := analyzeFinalBalance(ctx, m, result, config)
	if err != nil {
		return result, err
	}

	result.Success = true
	result.FinalBalance = *finalBalance
	result.Recommendation = fmt.Sprintf(
		"Rebalancing complete: moved %d files (%.2f GB). Imbalance: %.2fx → %.2fx",
		len(plan.Moves),
		float64(plan.TotalBytes)/(1024*1024*1024),
		result.InitialBalance.ImbalanceRatio,
		finalBalance.ImbalanceRatio)

	return result, nil
}

// movedWithOrigin reports whether a balance that moves f, an entry of m,
// records where its bytes came from (#1940): the entry records an origin
// already, or names a chunk that isn't a rebalance chunk, which is then its
// origin. One that names a rebalance chunk and records none was moved by a
// balance of a release before v0.52.0, which could read it from another
// version's chunk (#1930). Its new entry records no origin, and the chunk
// it is moved into isn't marked (#1995 review, F1).
func movedWithOrigin(m *manifest.Manifest, f *manifest.FileEntry) bool {
	return f.RebalancedFrom != "" || !manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, f.S3Key)
}

// analyzeFinalBalance analyzes the balance of m once the rebalance has moved
// its files. When that fails, RebalanceShards fails, so the caller stores no
// manifest naming the new chunks, and they are deleted (#1781).
func analyzeFinalBalance(ctx context.Context, m *manifest.Manifest, result *RebalanceResult, config *RebalanceConfig) (*ShardBalance, error) {
	b, err := AnalyzeShardBalance(m, config.ImbalanceThreshold)
	if err != nil {
		return nil, RemoveNewChunks(ctx, config.S3Client, config.Bucket, result.NewChunkKeys,
			fmt.Errorf("failed to analyze final balance: %w", err))
	}
	return b, nil
}

// PrintShardBalance prints a human-readable summary of shard balance
func PrintShardBalance(balance *ShardBalance) {
	termsafe.Printf("\n📊 Shard Balance Analysis\n")
	termsafe.Printf("═════════════════════════════════════════════\n\n")

	termsafe.Printf("Total Size:     %.2f GB\n", float64(balance.TotalSize)/(1024*1024*1024))
	termsafe.Printf("Average Size:   %.2f GB per shard\n", balance.AverageSize/(1024*1024*1024))
	termsafe.Printf("Max Size:       %.2f GB\n", float64(balance.MaxSize)/(1024*1024*1024))
	termsafe.Printf("Min Size:       %.2f GB\n", float64(balance.MinSize)/(1024*1024*1024))
	termsafe.Printf("Imbalance:      %.2fx (max/avg ratio)\n", balance.ImbalanceRatio)
	termsafe.Printf("Status:         ")

	// The review of #2665, round 6, nit: the counts leave out the entries
	// whose upload can't be told, so they can't say whether the shards are
	// balanced.
	switch {
	case balance.UnattributedEntries > 0:
		termsafe.Printf("❔ UNKNOWN: the counts leave out %d entries whose upload can't be told (below)\n",
			balance.UnattributedEntries)
	case balance.IsBalanced:
		termsafe.Printf("✅ BALANCED\n")
	default:
		termsafe.Printf("⚠️  IMBALANCED\n")
	}

	termsafe.Printf("\n💡 %s\n\n", balance.Recommendation)
	if note := balance.OtherUploadsNote(); note != "" {
		termsafe.Printf("🔗 %s\n\n", note)
	}
	if note := balance.UnattributedNote(); note != "" {
		termsafe.Printf("⛔ %s\n\n", note)
	}

	termsafe.Printf("Per-Shard Breakdown:\n")
	termsafe.Printf("─────────────────────────────────────────────\n")
	termsafe.Printf("%-8s %-12s %-10s %-8s %s\n", "Shard", "Size (GB)", "Files", "Ratio", "Status")
	termsafe.Printf("─────────────────────────────────────────────\n")

	for _, stat := range balance.ShardStats {
		var statusIcon string
		switch stat.Status {
		case "overloaded":
			statusIcon = "⚠️ "
		case "underloaded":
			statusIcon = "📥"
		default:
			statusIcon = "✓ "
		}

		termsafe.Printf("%-8d %-12.2f %-10d %-8.2fx %s%s\n",
			stat.ShardID,
			float64(stat.UncompressedSize)/(1024*1024*1024),
			stat.FileCount,
			stat.SizeRatio,
			statusIcon,
			stat.Status,
		)
	}

	termsafe.Printf("─────────────────────────────────────────────\n\n")
}

// chunkKeys returns where m's chunks are (manifest.ObjectKeys), as restore
// reads them: an archive synced to "s3://b/p/" before #1012 stored its chunks
// at "p//uploads/…" (#1121), and a balance before #1637 under a prefix or in a
// bucket named "uploads" stored the chunks it made where that release's
// resolution named them. A rebalance reads an archive where its manifest
// records it (refuseRelocatedRebalance), so the recorded prefix is the read one.
func chunkKeys(m *manifest.Manifest) *manifest.ObjectKeys {
	return manifest.NewObjectKeys(m, m.Prefix)
}

// getChunkObject fetches the chunk object at key or, when it misses there, at
// the first of alts that holds it (chunkKeys, manifest.ReadAtAlternates), and
// returns the key it was found at.
func getChunkObject(ctx context.Context, s3Client *s3.Client, bucket, key string, alts []string) (*s3.GetObjectOutput, string, error) {
	out, found, err := manifest.ReadAtAlternates(key, alts, func(k string) (*s3.GetObjectOutput, error) {
		return s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
	})
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", key, err)
	}
	return out, found, nil
}

// readElsewhere calls config.ReadElsewhere for each of sources that S3 held
// at another key than its own (SourceChunk.Resolved), and returns its first
// error.
func readElsewhere(ctx context.Context, config *RebalanceConfig, sources []SourceChunk) error {
	if config.ReadElsewhere == nil {
		return nil
	}
	for _, s := range sources {
		if s.Resolved != "" && s.Key != s.Resolved {
			if err := config.ReadElsewhere(ctx, s.Resolved, s.Key); err != nil {
				return err
			}
		}
	}
	return nil
}

// InspectSourceChunks returns the chunks plan reads files from, in the order
// of the keys they record, as HeadObject finds them (#1531): each the chunk
// a moved file's entry names (sourceChunkKey, #1930). Each is marked Vacated
// when no file references it once the moves are made, which is how
// executeRebalancing decides what to delete. A chunk missing at its key is looked for at its
// other keys (chunkKeys), as getChunkObject does.
func InspectSourceChunks(ctx context.Context, client *s3.Client, bucket string, m *manifest.Manifest, plan *RebalancePlan) ([]SourceChunk, error) {
	if plan == nil || len(plan.Moves) == 0 {
		return nil, nil
	}
	// A move takes the first entry with its path, as in executeRebalancing.
	first := make(map[string]int, len(m.Files))
	for i := range m.Files {
		if _, ok := first[m.Files[i].Path]; !ok {
			first[m.Files[i].Path] = i
		}
	}
	moved := make(map[int]bool, len(plan.Moves))
	sourceKeys := make(map[string]bool)
	for _, mv := range plan.Moves {
		if i, ok := first[mv.File.Path]; ok {
			moved[i] = true
		}
		sourceKeys[mv.sourceChunkKey()] = true
	}
	referenced := make(map[string]bool, len(m.Files))
	for i, f := range m.Files {
		if !moved[i] {
			referenced[manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key)] = true
		}
	}
	chunks := chunksByKey(m)
	sorted := slices.Sorted(maps.Keys(sourceKeys))
	at := chunkKeys(m)
	out := make([]SourceChunk, 0, len(sorted))
	for _, recorded := range sorted {
		c := chunks[recorded]
		if c == nil {
			return nil, fmt.Errorf("chunk %s not found in manifest", recorded)
		}
		key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
		head, found, err := headChunkObject(ctx, client, bucket, key, at.Alternates(key))
		if err != nil {
			return nil, fmt.Errorf("inspect source chunk %s: %w", key, err)
		}
		sc := SourceChunk{
			Key:           found,
			Class:         head.StorageClass,
			ArchiveStatus: head.ArchiveStatus,
			Restored:      strings.Contains(aws.ToString(head.Restore), `ongoing-request="false"`),
			Size:          aws.ToInt64(head.ContentLength),
			LastModified:  aws.ToTime(head.LastModified),
			Vacated:       !referenced[key],
			SSE:           head.ServerSideEncryption,
			SSEKMSKeyID:   aws.ToString(head.SSEKMSKeyId),
			Headed:        true,
			Resolved:      key,
		}
		if sc.Class == "" {
			sc.Class = types.StorageClassStandard // S3 reports no class for STANDARD
		}
		out = append(out, sc)
	}
	return out, nil
}

// headChunkObject is HeadObject of the chunk at key or, when it misses there,
// at the first of alts that holds it (manifest.ObjectKeys.Alternates,
// manifest.ReadAtAlternates), and the key it was found at.
func headChunkObject(ctx context.Context, client *s3.Client, bucket, key string, alts []string) (*s3.HeadObjectOutput, string, error) {
	out, found, err := manifest.ReadAtAlternates(key, alts, func(k string) (*s3.HeadObjectOutput, error) {
		return client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
	})
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", key, err)
	}
	return out, found, nil
}

// RefusalError is a rebalance refused before anything was read or written
// (#1531). Reason says why.
type RefusalError struct {
	Reason string
}

// Error implements error.
func (e *RefusalError) Error() string { return "refusing to rebalance: " + e.Reason }

// RebalanceStorageClass returns the class a rebalance writes its new chunks
// in: the one every source chunk is in (#1531). It refuses, with a
// *RefusalError, source chunks that can't be read until they are restored,
// which GetObject failed on partway through, and source chunks in more than
// one class (an --auto-tier upload's), since a new chunk mixes files from
// several. With no source chunks nothing is written, and the class is
// STANDARD.
func RebalanceStorageClass(sources []SourceChunk) (types.StorageClass, error) {
	var archived []SourceChunk
	counts := make(map[types.StorageClass]int)
	for _, c := range sources {
		if c.Archived() {
			archived = append(archived, c)
		}
		counts[c.Class]++
	}
	if len(archived) > 0 {
		return "", &RefusalError{Reason: fmt.Sprintf("%d of the %d chunk(s) the rebalance reads can't be read until "+
			"they are restored (%s is in %s); restore them first (`cargoship restore --all` without --wait requests "+
			"the retrieval), then run balance --execute again while the restored copies last",
			len(archived), len(sources), archived[0].Key, archived[0].where())}
	}
	if len(counts) > 1 {
		names := make([]string, 0, len(counts))
		for class, n := range counts {
			names = append(names, fmt.Sprintf("%s: %d", class, n))
		}
		sort.Strings(names)
		return "", &RefusalError{Reason: fmt.Sprintf("the chunks the rebalance reads are in more than one storage "+
			"class (%s), as an --auto-tier upload's are, and a new chunk mixes files from several; "+
			"balance can't yet keep a class per file", strings.Join(names, ", "))}
	}
	for class := range counts {
		return class, nil
	}
	return types.StorageClassStandard, nil
}

// downloadAndExtractFiles downloads a chunk from S3 and extracts specific files.
// The chunk is read at chunkKey, resolved under the manifest's prefix, or at
// the first of alts that holds it (getChunkObject), and the key it was read at
// is returned with the files. Its decode is bounded by bound (#2725).
func downloadAndExtractFiles(ctx context.Context, s3Client *s3.Client, bucket, chunkKey string, alts []string, filesToExtract []manifest.FileEntry, compressionType string, bound manifest.ChunkDecodeBound) ([]extractedFile, string, error) {
	// Build file lookup map
	fileMap := make(map[string]manifest.FileEntry)
	for _, file := range filesToExtract {
		fileMap[file.Path] = file
	}

	// Download chunk from S3
	result, found, err := getChunkObject(ctx, s3Client, bucket, chunkKey, alts)
	if err != nil {
		return nil, "", fmt.Errorf("failed to download chunk %s: %w", chunkKey, err)
	}
	defer func() {
		_ = result.Body.Close()
	}()

	// Decompress by the chunk's KEY EXTENSION, not the manifest's single
	// top-level compression_type (#452/#482): a mixed upload holds both .tar.zst
	// and plain .tar chunks under one "zstd" type, so decoding by that type wraps
	// a zstd reader around a plain tar and extracts nothing.
	var decompressor io.Reader
	switch manifest.ChunkCompression(chunkKey, compressionType) {
	case "zstd":
		decoder, err := zstdlimit.NewReader(result.Body) // #2303: bounded to the window CargoShip writes
		if err != nil {
			return nil, "", fmt.Errorf("failed to create zstd decoder: %w", err)
		}
		defer decoder.Close()
		decompressor = decoder
	case "gzip":
		return nil, "", fmt.Errorf("gzip compression not yet supported for rebalancing")
	case "none":
		decompressor = result.Body
	default:
		return nil, "", fmt.Errorf("unsupported compression type: %s", compressionType)
	}

	// Extract files from tar archive. #2725: every member is decoded, those
	// not moved included, so the decode is bounded by what the manifest
	// records the chunk holds, as restore's is (#2701): a chunk of zstd RLE
	// blocks decoded to terabytes. One that decodes past it isn't the chunk
	// recorded, and fails the balance before anything is written.
	tarReader := tar.NewReader(bound.Reader(decompressor))
	var extracted []extractedFile

	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break // End of archive
		}
		if err != nil {
			return nil, "", fmt.Errorf("failed to read tar header: %w", err)
		}

		// Check if this file should be extracted
		fileEntry, shouldExtract := fileMap[header.Name]
		if !shouldExtract {
			continue // Skip files not in our list
		}

		// Only extract regular files
		if header.Typeflag != tar.TypeReg {
			continue
		}

		// #1430: the member is held in memory, so it is read only to the size
		// the manifest records for it. A member whose header claims more (a
		// few KB of zstd can declare gigabytes) is refused before any of it is
		// read, as restore refuses a size mismatch (#1040).
		if header.Size != fileEntry.Size {
			return nil, "", fmt.Errorf("file %s: the archive holds %d bytes but the manifest records %d", header.Name, header.Size, fileEntry.Size)
		}
		data, err := io.ReadAll(io.LimitReader(tarReader, fileEntry.Size))
		if err != nil {
			return nil, "", fmt.Errorf("failed to read file %s: %w", header.Name, err)
		}
		if int64(len(data)) != fileEntry.Size {
			return nil, "", fmt.Errorf("file %s: the archive holds %d bytes but the manifest records %d", header.Name, len(data), fileEntry.Size)
		}

		extracted = append(extracted, extractedFile{
			Entry:  fileEntry,
			Data:   data,
			Header: header,
		})

		// Remove from map to track what's been found
		delete(fileMap, header.Name)
	}

	// Check if all files were found
	if len(fileMap) > 0 {
		missingFiles := make([]string, 0, len(fileMap))
		for path := range fileMap {
			missingFiles = append(missingFiles, path)
		}
		return nil, "", fmt.Errorf("failed to find %d files in chunk: %v", len(fileMap), missingFiles)
	}

	return extracted, found, nil
}

// createAndUploadChunk creates a tar.zst archive from extracted files and uploads to S3
func createAndUploadChunk(ctx context.Context, s3Client *s3.Client, bucket string, s3Key string, files []extractedFile, compressionType string, storageClass types.StorageClass, tagChunks, mark bool) (*manifest.ChunkEntry, error) {
	// Create buffer for compressed archive
	var buf bytes.Buffer

	// Create compressor
	var compressor io.WriteCloser
	switch compressionType {
	case "zstd":
		encoder, err := zstd.NewWriter(&buf)
		if err != nil {
			return nil, fmt.Errorf("failed to create zstd encoder: %w", err)
		}
		compressor = encoder
	case "gzip", "gz":
		return nil, fmt.Errorf("gzip compression not yet supported for rebalancing")
	case "none", "":
		compressor = nopWriteCloser{&buf}
	default:
		return nil, fmt.Errorf("unsupported compression type: %s", compressionType)
	}

	// Create tar writer
	tarWriter := tar.NewWriter(compressor)
	// #921: close each writer exactly once (#397). Deferred closes on top of the
	// explicit ones below closed both twice; a second zstd Close can emit a second
	// end-of-frame marker. The defer now only releases them on an error path.
	closed := false
	defer func() {
		if !closed {
			_ = tarWriter.Close()
			_ = compressor.Close()
		}
	}()

	var uncompressedSize int64
	filePaths := make([]string, 0, len(files))

	// Add files to archive
	for _, file := range files {
		header := rebalancedHeader(file)
		if err := tarWriter.WriteHeader(header); err != nil {
			return nil, fmt.Errorf("failed to write tar header for %s: %w", file.Entry.Path, err)
		}

		// Write file data
		if _, err := tarWriter.Write(file.Data); err != nil {
			return nil, fmt.Errorf("failed to write file %s: %w", file.Entry.Path, err)
		}

		uncompressedSize += int64(len(file.Data))
		filePaths = append(filePaths, file.Entry.Path)
	}

	// Close tar writer, then the compressor, to flush; each exactly once.
	closed = true
	if err := tarWriter.Close(); err != nil {
		_ = compressor.Close()
		return nil, fmt.Errorf("failed to close tar writer: %w", err)
	}
	if err := compressor.Close(); err != nil {
		return nil, fmt.Errorf("failed to close compressor: %w", err)
	}

	// Get compressed data
	compressedData := buf.Bytes()
	compressedSize := int64(len(compressedData))
	sum := sha256.Sum256(compressedData)

	// #1940: the mark says this balance read each file from the chunk its
	// entry's key names (#1938), and that each records where its bytes came
	// from (movedWithOrigin), which an older compaction can't erase from the
	// chunk object as it can from the manifest. A chunk holding a file moved
	// out of a rebalance chunk with no recorded origin isn't marked (#1995
	// review, F1): that file may hold another version's bytes (#1930), and
	// only a content check can vouch for it.
	var metadata map[string]string
	if mark {
		metadata = map[string]string{manifest.RebalanceChunkMetaKey: manifest.RebalanceChunkByKey}
	}

	// Upload to S3
	_, err := s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:       aws.String(bucket),
		Key:          aws.String(s3Key),
		Body:         bytes.NewReader(compressedData),
		ContentType:  aws.String("application/x-tar"),
		StorageClass: storageClass,
		Tagging:      chunkTagging(tagChunks), // #1077: opt-in lifecycle tag
		Metadata:     metadata,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to upload chunk to S3: %w", err)
	}

	// Create chunk entry
	now := time.Now()
	chunk := &manifest.ChunkEntry{
		S3Key:            s3Key,
		FileCount:        len(files),
		FilePaths:        filePaths,
		UncompressedSize: uncompressedSize,
		CompressedSize:   compressedSize,
		CreatedAt:        now,
		UploadedAt:       now,
		// Whole-object SHA-256, as the uploader records for unframed chunks, so
		// verify --deep and restore's size check can trust this chunk too.
		Checksum: hex.EncodeToString(sum[:]),
		// #2725: the release that wrote it, as Builder.AddChunk records an
		// upload's, so its decode is bounded by the sizes above (#2701).
		WrittenBy: version.Version,
	}

	return chunk, nil
}

// nopWriteCloser wraps a Writer with a no-op Close method
type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }

// executeRebalancing performs the actual file redistribution
func executeRebalancing(ctx context.Context, m *manifest.Manifest, plan *RebalancePlan, result *RebalanceResult, config *RebalanceConfig, class types.StorageClass) error {
	if config.S3Client == nil {
		return fmt.Errorf("S3 client required for rebalancing execution")
	}

	// Step 1: Group moves by source chunk (download each chunk once), by its
	// key (#1930)
	movesBySourceChunk := make(map[string][]FileMove)
	for _, move := range plan.Moves {
		movesBySourceChunk[move.sourceChunkKey()] = append(movesBySourceChunk[move.sourceChunkKey()], move)
	}
	chunks := chunksByKey(m)

	// Step 2: Download and extract files from source chunks
	extractedFilesByTarget := make(map[int][]extractedFile)
	// sourceChunkKeys maps each source chunk's recorded key to where it was
	// read.
	sourceChunkKeys := make(map[string]sourceRead)
	at := chunkKeys(m)
	stored := manifest.NewStoredUploads(config.S3Client, config.Bucket)
	bounds := manifest.NewChunkDecodeBounds(m) // #2725

	for _, recorded := range slices.Sorted(maps.Keys(movesBySourceChunk)) {
		moves := movesBySourceChunk[recorded]
		chunk := chunks[recorded]
		if chunk == nil {
			return fmt.Errorf("chunk %s not found in manifest", recorded)
		}

		// Build list of files to extract
		filesToExtract := make([]manifest.FileEntry, len(moves))
		for i, move := range moves {
			filesToExtract[i] = move.File
		}

		// Download and extract files
		// #903: S3Key is relative to the manifest's prefix; fetching it raw 404'd
		// under any prefix.
		// #1121: a pre-#1012 slashed-prefix chunk is found at its legacy key,
		// and #1637: one an earlier balance wrote under a prefix or in a
		// bucket named "uploads" where that release's resolution named it.
		key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, chunk.S3Key)
		extracted, found, err := downloadAndExtractFiles(ctx, config.S3Client, config.Bucket,
			key, at.Alternates(key), filesToExtract, config.CompressionType, bounds.Of(chunk.S3Key))
		if err != nil {
			return fmt.Errorf("failed to extract files from chunk %s: %w", key, err)
		}
		// #3010 review, round 3, 3: S3 can answer the GET at another key
		// than the HEAD did.
		if found != key && config.ReadElsewhere != nil {
			if err := config.ReadElsewhere(ctx, key, found); err != nil {
				return err
			}
		}
		for _, ef := range extracted {
			if err := checkRecordedChecksum(m, found, ef); err != nil {
				return err
			}
		}
		// #1637: whether the chunk may be deleted where it was read is known
		// before anything is written, so a check that fails stops the balance
		// with nothing changed.
		read := sourceRead{key: found, deletable: true}
		if legacy, ok := manifest.LegacySlashedKey(m.Prefix, key); found != key && (!ok || found != legacy) {
			if read.deletable, err = obsoleteAt(ctx, stored, found); err != nil {
				return fmt.Errorf("chunk %s was read at %s, not at its key: %w", key, found, err)
			}
		}

		// Group extracted files by target shard
		for _, ef := range extracted {
			// Find the move for this file
			var targetShard int
			for _, move := range moves {
				if move.File.Path == ef.Entry.Path {
					targetShard = move.TargetShard
					break
				}
			}
			extractedFilesByTarget[targetShard] = append(extractedFilesByTarget[targetShard], ef)
		}

		// A candidate for deletion only: whether it can go is decided after the
		// moves, by whether anything still references it (#903).
		sourceChunkKeys[chunk.S3Key] = read
	}

	// Step 3: Create and upload new chunks for each target shard
	newChunks := make(map[int]*manifest.ChunkEntry)

	// #903: number new chunks above every existing ID (len(m.Chunks) could reuse
	// one), and store their keys relative to the manifest's prefix like every
	// other chunk. Building them from config.Prefix put a leading "/" on every key
	// of an upload at the bucket root.
	// #1791 review: and a random offset above them, so each run's keys are its
	// own. Two balances of one upload (overlapping cron runs, a retry while the
	// first is still going) numbered their chunks alike and wrote the same
	// keys, so one run's cleanup deleted chunks the other's stored manifest
	// names. Chunk IDs need only be unique, not contiguous, and #1758's check
	// of a balanced version asks only that they be above the version's.
	offset, err := rebalanceIDOffset()
	if err != nil {
		return err
	}
	nextID, err := firstNewChunkID(m.Chunks, offset, len(extractedFilesByTarget))
	if err != nil {
		// RebalanceShards checked the plan against the highest offset, so
		// only a target no move names gets here.
		return fmt.Errorf("rebalance refused, nothing was written: %w", err)
	}
	ext := ".tar.zst"
	if config.CompressionType == "none" || config.CompressionType == "" {
		ext = ".tar" // restore decodes by key extension (#452)
	}
	for _, targetShardID := range sortedShardIDs(extractedFilesByTarget) {
		files := extractedFilesByTarget[targetShardID]
		chunkID := nextID
		nextID++
		relKey := fmt.Sprintf("uploads/%s/shard-%d/chunk-rebalance-%d%s", m.UploadID, targetShardID, chunkID, ext)
		key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, relKey)
		// #1781: noted before the write, so a failure deletes this chunk too:
		// S3 can store a write whose response is lost.
		result.NewChunkKeys = append(result.NewChunkKeys, key)

		// #1995 review, F1: marked only when every file moved into it
		// records its origin.
		mark := true
		for _, ef := range files {
			if !movedWithOrigin(m, &ef.Entry) {
				mark = false
				break
			}
		}

		// Create chunk with extracted files
		chunk, err := createAndUploadChunk(ctx, config.S3Client, config.Bucket,
			key, files, config.CompressionType, class, config.TagChunks, mark)
		if err != nil {
			return fmt.Errorf("failed to create chunk for shard %d: %w", targetShardID, err)
		}

		chunk.ID = chunkID
		chunk.S3Key = relKey
		chunk.ShardID = targetShardID
		newChunks[targetShardID] = chunk

		// Add to manifest
		m.Chunks = append(m.Chunks, *chunk)
	}

	// Step 4: Update file entries in manifest with new chunk/shard assignments
	for _, move := range plan.Moves {
		for i := range m.Files {
			if m.Files[i].Path == move.File.Path {
				// #1940: the chunk the file was in before any balance moved
				// it, as recorded, and kept through later balances. A file
				// in a rebalance chunk with no record, as a balance before
				// v0.52.0 left it, may hold another version's bytes
				// (#1930), so the chunk read now isn't recorded as its
				// origin: only a check of it can vouch for it.
				if m.Files[i].RebalancedFrom == "" && movedWithOrigin(m, &m.Files[i]) {
					m.Files[i].RebalancedFrom = m.Files[i].S3Key
				}
				m.Files[i].ShardID = move.TargetShard
				m.Files[i].ChunkID = newChunks[move.TargetShard].ID
				m.Files[i].S3Key = newChunks[move.TargetShard].S3Key
				m.Files[i].ArchiveOffset = 0 // the offset was into the source chunk's tar
				break
			}
		}
	}

	// Step 5: drop only the source chunks nothing references any more (#903). The
	// moves extract just the moved files, so a source chunk usually still holds
	// files that stayed. Deleting every affected source chunk, as this used to,
	// left those entries pointing at deleted objects: 3000 of 3000 files became
	// unrestorable in the audit's reproduction. A chunk that is still referenced
	// stays in place, moved files and all.
	referenced := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		referenced[manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key)] = true
	}
	// #1121: a chunk of a pre-#1012 slashed-prefix archive is stored at its
	// legacy twin ("p//uploads/…"), so that key goes on the list too; deleting
	// the one of the two that doesn't exist is a no-op.
	// #1637: so does the key the chunk was read at, when that was another
	// (chunkKeys), unless it may be another upload's (obsoleteAt).
	legacyPrefix := m.Prefix != manifest.NormalizePrefix(m.Prefix)
	kept := m.Chunks[:0]
	for _, c := range m.Chunks {
		key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
		if read, ok := sourceChunkKeys[c.S3Key]; ok && !referenced[key] {
			obsolete := []string{key}
			legacy, slashed := manifest.LegacySlashedKey(m.Prefix, key)
			if slashed && legacyPrefix {
				obsolete = append(obsolete, legacy)
			}
			if !slices.Contains(obsolete, read.key) {
				if read.deletable {
					obsolete = append(obsolete, read.key)
				} else {
					result.KeptPriorKeys = append(result.KeptPriorKeys, read.key)
				}
			}
			result.ObsoleteChunkKeys = append(result.ObsoleteChunkKeys, obsolete...)
			continue
		}
		kept = append(kept, c)
	}
	m.Chunks = kept
	m.TotalChunks = len(m.Chunks)

	// Step 6: Update shard statistics
	m.RecomputeShardStats()

	return nil
}

// sourceRead is where a rebalance read a source chunk: the key, and whether
// the chunk may be deleted there once nothing references it (obsoleteAt).
type sourceRead struct {
	key       string
	deletable bool
}

// obsoleteAt reports whether a rebalance may delete the source chunk it read
// at found, its prior key (#1637), once nothing references it. It may not when
// found is in the root of an upload stored there, such as the same upload's
// copy at the bucket root: the object there may be that upload's, and it
// stays. A root that can't be listed is an error, so the rebalance stops
// rather than guess.
func obsoleteAt(ctx context.Context, stored *manifest.StoredUploads, found string) (bool, error) {
	root, err := stored.Holding(ctx, found)
	if err != nil {
		return false, fmt.Errorf("check whether another upload stores %s: %w", found, err)
	}
	return root == "", nil
}

// rebalancedHeader is the tar header f is written with in the chunk a
// rebalance moves it to: its entry's path, size and modification time, and
// the mode, owner and group its source chunk records for it (#1954). Restore
// applies a chunked file's mode from its tar header, and balance wrote every
// file it moved with 0644: a 0600 file came back readable by every user, and
// an executable lost its execute bits. A recorded mode of 0 is kept, as
// restore keeps it (#1342). PAX records aren't carried: a split file's part,
// the only member the archiver writes them for, isn't moved.
func rebalancedHeader(f extractedFile) *tar.Header {
	h := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     f.Entry.Path,
		Mode:     0o644,
		Size:     int64(len(f.Data)),
		ModTime:  f.Entry.ModTime,
	}
	if src := f.Header; src != nil {
		h.Mode, h.Uid, h.Gid, h.Uname, h.Gname = src.Mode, src.Uid, src.Gid, src.Uname, src.Gname
	}
	return h
}

// sortedShardIDs returns the keys of byShard in ascending order, so new chunk IDs
// are assigned deterministically.
func sortedShardIDs(byShard map[int][]extractedFile) []int {
	ids := make([]int, 0, len(byShard))
	for id := range byShard {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

// DeleteObsoleteChunks deletes the chunk objects a rebalance left unreferenced
// (RebalanceResult.ObsoleteChunkKeys). Call it only after the updated manifest has
// been stored (#903). It returns how many were deleted and the failures, which
// leave an unreferenced object behind but lose no data. Each failure is a
// *ChunkDeleteError, which names its key.
func DeleteObsoleteChunks(ctx context.Context, s3Client *s3.Client, bucket string, keys []string) (int, []error) {
	var deleted int
	var errs []error
	for _, key := range keys {
		if _, err := s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(key),
		}); err != nil {
			errs = append(errs, &ChunkDeleteError{Key: key, Err: err})
			continue
		}
		deleted++
	}
	return deleted, errs
}

// ChunkDeleteError is DeleteObsoleteChunks failing to delete the chunk at
// Key, so a caller can tell which keys S3 confirmed deleted (#1473).
type ChunkDeleteError struct {
	Key string
	Err error
}

// Error names the chunk and why its delete failed.
func (e *ChunkDeleteError) Error() string {
	return fmt.Sprintf("delete obsolete chunk %s: %v", e.Key, e.Err)
}

// Unwrap is the delete's error.
func (e *ChunkDeleteError) Unwrap() error { return e.Err }

// newChunkCleanupTimeout bounds the work of a rebalance that is settling a
// failure (SettleContext): reading its manifest back and deleting its new
// chunks.
const newChunkCleanupTimeout = time.Minute

// SettleContext returns the context a failed rebalance settles on: one that
// cancelling ctx doesn't reach, bounded at a minute (#1781). An interrupted
// rebalance still reads its manifest back and deletes its new chunks.
func SettleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), newChunkCleanupTimeout)
}

// GraceContext returns the context a rebalance finishes on once its updated
// manifest is stored (#1852 review, nit 2): it is ctx until ctx is
// cancelled, and lasts newChunkCleanupTimeout longer then. The stored
// manifest no longer names the chunks the rebalance vacated, so an interrupt
// there left them billed, named by nothing, with the removal of a pre-#1012
// copy of the manifest failing on the cancelled context. Unlike
// SettleContext, it doesn't bound a run that isn't interrupted.
func GraceContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return graceContext(ctx, newChunkCleanupTimeout)
}

// graceContext is GraceContext with a grace of d.
func graceContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	g, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		timer := time.AfterFunc(d, cancel)
		context.AfterFunc(g, func() { timer.Stop() })
	})
	return g, func() {
		stop()
		cancel()
	}
}

// rebalanceIDSpace is the size of the space each run's first new chunk ID is
// offset by (#1791 review): 2^40, or 2^20 in a 32-bit build. Two runs of one
// upload draw the same offset with odds of 1 in that. A 32-bit int can't hold
// 2^40, and the offset was truncated there, to a negative ID as often as not
// (#2500). Each run numbers its chunks above the last's, so an int holds at
// least 2^23 runs' worth of IDs (2^11 in a 32-bit build), and a run past that
// is refused (firstNewChunkID).
const rebalanceIDSpace = 1 << (bits.UintSize / 32 * 20)

// firstNewChunkID returns the ID of the first of n new chunks, numbered
// above every ID in chunks and offset by offset (rebalanceIDOffset). It
// refuses IDs an int doesn't hold (#2516 review): each run numbers its
// chunks above the last's, so the IDs only climb, and past the top of an
// int they wrapped, negative and silent, to chunk-rebalance--N keys that
// IsRebalanceChunkKey doesn't take for a balance's, and that accrual
// refuses. A 32-bit build gets there after about 2^11 to 2^12 runs of one
// upload; a 64-bit one after 2^23 or more, or at once for a manifest with a
// chunk at the int's highest ID, which only a corrupt one has. The ID after
// the run's last, which the next run numbers above, must fit too, so no run
// writes a chunk at the highest ID. RebalanceShards checks a plan with the
// highest offset a run may draw, and its caller says what was done.
func firstNewChunkID(chunks []manifest.ChunkEntry, offset, n int) (int, error) {
	return newChunkIDs(chunks, offset, n, "the random offset this run drew, %d,")
}

// newChunkIDs is firstNewChunkID, its refusal naming offset as what is, a
// format for it (#2551 review): the offset the run drew, or, for a plan,
// the highest one a run may draw.
func newChunkIDs(chunks []manifest.ChunkEntry, offset, n int, what string) (int, error) {
	next := 0
	for _, c := range chunks {
		if c.ID == math.MaxInt {
			return 0, fmt.Errorf("chunk %d has the highest ID an int holds, which leaves none above it for a new "+
				"chunk; only a corrupt manifest has such an ID", c.ID)
		}
		if c.ID >= next {
			next = c.ID + 1
		}
	}
	if next > math.MaxInt-offset-n {
		ids, fit := "IDs", "don't"
		if n == 1 {
			ids, fit = "ID", "doesn't"
		}
		why := "only a manifest whose chunk IDs are near the top of an int gets there"
		if bits.UintSize == 32 {
			why = "a 32-bit build numbers each run's chunks above the last run's, up to 2^20 higher, so one upload's " +
				"IDs run out after about 2^11 runs. A 64-bit build can still balance it, but it numbers the new " +
				"chunks past what a 32-bit int holds, so after that balance no 32-bit build can read this upload"
		}
		return 0, fmt.Errorf("this run's %d new chunk %s, numbered above the manifest's highest, %d, and %s above "+
			"that, %s fit below the highest ID an int holds, %d; %s", n, ids, next-1, fmt.Sprintf(what, offset), fit,
			math.MaxInt, why)
	}
	return next + offset, nil
}

// rebalanceIDOffset returns a random offset in [1, rebalanceIDSpace).
func rebalanceIDOffset() (int, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, fmt.Errorf("draw an offset for the new chunk IDs: %w", err)
	}
	return int(binary.BigEndian.Uint64(b[:])%(rebalanceIDSpace-1)) + 1, nil
}

// RemoveNewChunks deletes the chunks a rebalance wrote, at keys
// (RebalanceResult.NewChunkKeys), after a step before its updated manifest
// was stored failed with cause (#1781). Nothing names them: each key is new,
// and the manifest that would name it wasn't stored. They used to be left,
// billed, with nothing to restore them by. Pass only keys the stored manifest
// doesn't name: a caller whose manifest write failed reads it back first,
// since S3 can store a write whose response is lost.
//
// It returns cause, saying the new chunks were deleted, or, when a delete
// fails, cause and a *NewChunksLeftError naming each chunk left in place. It
// returns cause as it is when keys is empty. The deletes run on SettleContext,
// so a rebalance interrupted while it writes chunks cleans up too. (One
// interrupted while it writes the manifest keeps them, as balance does after
// any write that may have been stored.)
//
// Each run's keys are its own (#1791 review): its chunk IDs start a random
// offset above every ID the manifest records, so no other run of the same
// upload writes them, and deleting them can't take a chunk another run's
// stored manifest names.
func RemoveNewChunks(ctx context.Context, s3Client *s3.Client, bucket string, keys []string, cause error) error {
	if len(keys) == 0 {
		return cause
	}
	dctx, cancel := SettleContext(ctx)
	defer cancel()
	left := &NewChunksLeftError{Bucket: bucket}
	for _, key := range keys {
		if _, err := s3Client.DeleteObject(dctx, &s3.DeleteObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(key),
		}); err != nil {
			left.Keys = append(left.Keys, key)
			left.Errs = append(left.Errs, err)
		}
	}
	if len(left.Keys) == 0 {
		return fmt.Errorf("%w (the new chunks it wrote are deleted)", cause)
	}
	return fmt.Errorf("%w; %w", cause, left)
}

// NewChunksLeftError names the keys of the new chunks a failed rebalance wrote,
// or tried to, that it couldn't delete (#1781). Nothing names them, so an
// object at one stays, billed, until deleted by hand.
type NewChunksLeftError struct {
	Bucket string
	Keys   []string // the keys left as they are
	Errs   []error  // Errs[i] is why Keys[i] couldn't be deleted
}

// Error says how many new chunks' keys are left, and lists each with why.
func (e *NewChunksLeftError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "couldn't delete the new chunks at %d key(s) it wrote to; nothing names them, so a chunk "+
		"there stays, billed, until you delete it:", len(e.Keys))
	for i, key := range e.Keys {
		sep := ";"
		if i == len(e.Keys)-1 {
			sep = ""
		}
		fmt.Fprintf(&b, " s3://%s/%s (%v)%s", e.Bucket, key, e.Errs[i], sep)
	}
	return b.String()
}

// Unwrap returns why each delete failed.
func (e *NewChunksLeftError) Unwrap() []error { return e.Errs }
