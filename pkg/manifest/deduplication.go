package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scttfrdmn/cargoship/internal/changetime"
	"github.com/scttfrdmn/cargoship/internal/noatime"
)

// FileDeduplicationIndex provides cross-shard file deduplication for uploads.
// It maintains a global hash table to detect duplicate files across all shards,
// so a file whose content another file in the upload has is stored once.
//
// Issue #108: Cross-Shard Deduplication
type FileDeduplicationIndex struct {
	// contentHash maps SHA-256 hashes to file locations
	// This is the primary deduplication index
	contentHash map[string]*FileLocation

	// Statistics, as GetStats copies them (#2534: atomic.Int64, aligned for
	// its 64-bit operations on every platform, as an int64 field after a
	// map isn't on a 32-bit one)
	stats dedupCounters

	// changeTime gives the status change time of a hashed file's stat
	// (SetChangeTime); nil records none.
	changeTime func(os.FileInfo) time.Time

	// Thread safety
	mu sync.RWMutex
}

// FileLocation represents where a file is stored in the archive
type FileLocation struct {
	// File hash (SHA-256)
	Hash string

	// Location in archive
	ShardID int    // Which shard contains this file
	ChunkID int    // Which chunk within the shard
	Offset  int64  // Byte offset within the chunk (for extraction)
	S3Key   string // S3 key of the chunk

	// File metadata
	Path    string // Original file path
	Size    int64  // File size in bytes
	ModTime int64  // Modification time (Unix timestamp)

	// modTime is the file's modification time as it was hashed, at the file
	// system's precision, which ModTime truncates to the second (#2309).
	modTime time.Time
	// changeTime is its status change time as it was hashed, zero when the
	// index records none (SetChangeTime). laterChange says how the file
	// changed after it was hashed, as a stat after the upload showed
	// (RecheckOriginal); "" when none did, or none was taken. Both are read
	// under the index's lock.
	changeTime  time.Time
	laterChange string

	// Reference counting
	RefCount int32 // Number of times this file is referenced
}

// DeduplicationStats tracks deduplication metrics
type DeduplicationStats struct {
	TotalFiles       int64 // Total files processed
	DuplicateFiles   int64 // Files that were duplicates
	UniqueFiles      int64 // Files that were unique
	BytesSaved       int64 // Total bytes saved by deduplication
	BytesProcessed   int64 // Total bytes processed
	HashComputations int64 // Number of hash computations performed
}

// dedupCounters are a FileDeduplicationIndex's DeduplicationStats as it
// counts them.
type dedupCounters struct {
	TotalFiles, DuplicateFiles, UniqueFiles, BytesSaved, BytesProcessed, HashComputations atomic.Int64
}

// NewFileDeduplicationIndex creates a new file deduplication index
func NewFileDeduplicationIndex() *FileDeduplicationIndex {
	return &FileDeduplicationIndex{
		contentHash: make(map[string]*FileLocation),
	}
}

// AddFile attempts to add a file to the deduplication index.
// Returns:
//   - isDuplicate: true if file already exists in index
//   - location: existing location if duplicate, nil otherwise
//   - error: any error that occurred during hashing
func (d *FileDeduplicationIndex) AddFile(filePath string, shardID, chunkID int, s3Key string) (bool, *FileLocation, error) {
	// Compute file hash
	hash, info, err := d.computeFileHash(filePath)
	if err != nil {
		return false, nil, fmt.Errorf("failed to compute hash for %s: %w", filePath, err)
	}
	isDuplicate, location := d.add(hash, info, filePath, shardID, chunkID, s3Key)
	return isDuplicate, location, nil
}

// AddOpenedFile is AddFile for a file the caller has opened, recorded under
// filePath (#1755). AddFile opens filePath by path, which follows a link and
// blocks on a FIFO; the upload pipeline opens a source file as its archiver
// does instead, below the source root, following no link and refusing a FIFO,
// and only if it is the file the scan found. f is read from its current
// offset, and the caller closes it.
func (d *FileDeduplicationIndex) AddOpenedFile(f *os.File, filePath string, shardID, chunkID int, s3Key string) (bool, *FileLocation, error) {
	hash, info, err := hashOpenedFile(f)
	if err != nil {
		return false, nil, fmt.Errorf("failed to compute hash for %s: %w", filePath, err)
	}
	isDuplicate, location := d.add(hash, info, filePath, shardID, chunkID, s3Key)
	return isDuplicate, location, nil
}

// add records a file of content hash, stat'd as info as it was hashed, in the
// index, and returns whether an earlier file had that content, and that
// file's location if so.
func (d *FileDeduplicationIndex) add(hash string, info os.FileInfo, filePath string, shardID, chunkID int,
	s3Key string) (bool, *FileLocation) {
	size := info.Size()
	// Increment hash computation counter
	d.stats.HashComputations.Add(1)
	d.stats.TotalFiles.Add(1)
	d.stats.BytesProcessed.Add(size)

	d.mu.Lock()
	defer d.mu.Unlock()

	// Check if file already exists
	if existing, found := d.contentHash[hash]; found {
		// Duplicate found - increment reference count
		atomic.AddInt32(&existing.RefCount, 1)
		d.stats.DuplicateFiles.Add(1)
		d.stats.BytesSaved.Add(size)
		return true, existing
	}

	// New unique file - add to index
	location := &FileLocation{
		Hash:     hash,
		ShardID:  shardID,
		ChunkID:  chunkID,
		S3Key:    s3Key,
		Path:     filePath,
		Size:     size,
		ModTime:  info.ModTime().Unix(),
		modTime:  info.ModTime(),
		RefCount: 1,
	}
	if d.changeTime != nil {
		location.changeTime = d.changeTime(info)
	}

	d.contentHash[hash] = location
	d.stats.UniqueFiles.Add(1)

	return false, nil
}

// FindFile looks up a file by its SHA-256 hash
// Returns the file location if found, nil otherwise
func (d *FileDeduplicationIndex) FindFile(hash string) *FileLocation {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.contentHash[hash]
}

// GetStats returns a copy of the current deduplication statistics
func (d *FileDeduplicationIndex) GetStats() DeduplicationStats {
	return DeduplicationStats{
		TotalFiles:       d.stats.TotalFiles.Load(),
		DuplicateFiles:   d.stats.DuplicateFiles.Load(),
		UniqueFiles:      d.stats.UniqueFiles.Load(),
		BytesSaved:       d.stats.BytesSaved.Load(),
		BytesProcessed:   d.stats.BytesProcessed.Load(),
		HashComputations: d.stats.HashComputations.Load(),
	}
}

// DeduplicationRatio returns the percentage of bytes saved (0.0 to 1.0)
func (d *FileDeduplicationIndex) DeduplicationRatio() float64 {
	stats := d.GetStats()
	if stats.BytesProcessed == 0 {
		return 0.0
	}
	return float64(stats.BytesSaved) / float64(stats.BytesProcessed)
}

// Size returns the number of unique files in the index
func (d *FileDeduplicationIndex) Size() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.contentHash)
}

// Clear removes all entries from the index
func (d *FileDeduplicationIndex) Clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.contentHash = make(map[string]*FileLocation)
}

// UpdateFileLocation updates the location information for a file after upload (Issue #108 Phase 2c)
// This is called after a chunk is successfully uploaded to update placeholder locations with actual values.
func (d *FileDeduplicationIndex) UpdateFileLocation(hash string, shardID, chunkID int, s3Key string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	location, exists := d.contentHash[hash]
	if !exists {
		return fmt.Errorf("file with hash %s not found in deduplication index", hash)
	}

	// Update location with actual values
	location.ShardID = shardID
	location.ChunkID = chunkID
	location.S3Key = s3Key

	return nil
}

// computeFileHash computes the SHA-256 hash of a file
// Returns: hash (hex string), the file's stat, error
func (d *FileDeduplicationIndex) computeFileHash(filePath string) (string, os.FileInfo, error) {
	// Open file
	file, err := noatime.Open(filePath) // #1551: --auto-tier reads access times
	if err != nil {
		return "", nil, fmt.Errorf("failed to open file: %w", err)
	}
	defer func() { _ = file.Close() }()
	return hashOpenedFile(file)
}

// hashOpenedFile returns the SHA-256 hash of f's content from its current
// offset, and its stat, which carries its status change time on Windows too
// (changetime.Stat, #2418).
func hashOpenedFile(f *os.File) (string, os.FileInfo, error) {
	fi, err := changetime.Stat(f)
	if err != nil {
		return "", nil, fmt.Errorf("failed to stat file: %w", err)
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return "", nil, fmt.Errorf("failed to hash file: %w", err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), fi, nil
}

// storedChange says how entry, the manifest's entry for the file loc
// records, describes other content than the file had when it was hashed
// (#2309). It is "" when entry records the file as it was hashed.
//
// The scan hashes a file and records each later file of the same content as
// a duplicate of it, which isn't stored: its entry points at the original's
// object. The original is read again to be stored, and a change in between
// is stored, so the object holds other bytes than the duplicate's.
//
// The size is always compared. A checksum, the SHA-256 of the bytes stored,
// decides when entry has one. Without one, the modification time is compared
// when entry records one, and then any change a stat after the upload showed
// (RecheckOriginal): a writer can set the modification time back, but not
// the status change time (#2309 review).
func (d *FileDeduplicationIndex) storedChange(loc *FileLocation, entry *FileEntry) string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.storedChangeLocked(loc, entry)
}

// storedChangeLocked is storedChange for a caller that holds d.mu.
func (d *FileDeduplicationIndex) storedChangeLocked(loc *FileLocation, entry *FileEntry) string {
	switch {
	case entry.Size != loc.Size:
		return fmt.Sprintf("it was %d bytes when it was hashed and %d when it was stored", loc.Size, entry.Size)
	case entry.Checksum != "":
		if entry.Checksum != loc.Hash {
			return fmt.Sprintf("its SHA-256 was %s when it was hashed and %s when it was stored", loc.Hash, entry.Checksum)
		}
		return ""
	case !entry.ModTime.IsZero() && !loc.modTime.IsZero() && !entry.ModTime.Equal(loc.modTime):
		return fmt.Sprintf("it was modified at %s when it was hashed and at %s when it was stored",
			loc.modTime.UTC().Format(time.RFC3339Nano), entry.ModTime.UTC().Format(time.RFC3339Nano))
	}
	return loc.laterChange
}

// SetChangeTime makes the index record the status change time fn gives of
// the stat of each file it hashes from then on (#2309 review), which
// RecheckOriginal compares a later stat's with. The upload pipeline sets the
// file's ctime, which a writer can't set back as it can the modification
// time; on Windows its ChangeTime, which a stat changetime.Stat took carries
// (#2418). Without it, the index records none.
func (d *FileDeduplicationIndex) SetChangeTime(fn func(os.FileInfo) time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.changeTime = fn
}

// RecheckOriginal compares info, a stat of the file loc records taken once
// the upload stored it, with its stat as it was hashed, and records any
// change, which it returns (#2309 review). statErr is the error of a stat
// that failed, which is a change: the file can't be shown unchanged. It is
// "" when the size, the modification time and the status change time (when
// both stats give one: SetChangeTime) are the same.
//
// It is for an original stored without a checksum (Builder.UncheckedOriginals),
// whose entry shows the size and modification time it was stored with but not
// its bytes: a writer that rewrote it in place after it was hashed and set
// its modification time back had the new bytes stored, and its copies pointed
// at them. A change after it was stored is recorded too, which leaves its
// copies out when their bytes were stored: a stat can't tell when it changed.
// storedChange, so PatchDuplicateLocations and Builder.UnheldDuplicates,
// reads what it records.
func (d *FileDeduplicationIndex) RecheckOriginal(loc *FileLocation, info os.FileInfo, statErr error) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var change string
	switch {
	case statErr != nil:
		change = fmt.Sprintf("it couldn't be checked once it was stored: %v", statErr)
	case info.Size() != loc.Size:
		change = fmt.Sprintf("it was %d bytes when it was hashed and %d once it was stored", loc.Size, info.Size())
	case !loc.modTime.IsZero() && !info.ModTime().Equal(loc.modTime):
		change = fmt.Sprintf("it was modified at %s when it was hashed and at %s once it was stored",
			loc.modTime.UTC().Format(time.RFC3339Nano), info.ModTime().UTC().Format(time.RFC3339Nano))
	case d.changeTime != nil && !loc.changeTime.IsZero():
		if c := d.changeTime(info); !c.IsZero() && !c.Equal(loc.changeTime) {
			change = fmt.Sprintf("its status changed at %s when it was hashed and at %s once it was stored, "+
				"though its size and modification time are the same", loc.changeTime.UTC().Format(time.RFC3339Nano),
				c.UTC().Format(time.RFC3339Nano))
		}
	}
	if change != "" {
		loc.laterChange = change + "; with no checksum of it (--no-file-checksums), the bytes stored can't be told from the new ones"
	}
	return loc.laterChange
}

// ExportListed is ExportToManifest for files, the entries of the manifest
// the upload stores (#2309 review). It counts the copies files lists, and
// records the originals files lists as stored as they were hashed
// (storedChange), each with the copies of it files lists: a copy the upload
// left out, an original it left out, and one stored with other bytes than it
// hashed are neither counted nor recorded. BytesProcessed is the bytes of
// those, as they were hashed.
func (d *FileDeduplicationIndex) ExportListed(files []FileEntry) *ManifestDeduplication {
	d.mu.RLock()
	defer d.mu.RUnlock()

	originals := make(map[string]*FileEntry, len(files))
	for i := range files {
		if !files[i].IsDuplicate {
			originals[files[i].Path] = &files[i]
		}
	}
	out := &ManifestDeduplication{Enabled: true, FileReferences: make(map[string]FileReference, len(d.contentHash))}
	for hash, loc := range d.contentHash {
		orig := originals[loc.Path]
		if orig == nil || d.storedChangeLocked(loc, orig) != "" {
			continue
		}
		out.FileReferences[hash] = FileReference{Hash: hash, ShardID: loc.ShardID, ChunkID: loc.ChunkID,
			S3Key: loc.S3Key, Size: loc.Size, RefCount: 1}
		out.UniqueFiles++
		out.BytesProcessed += loc.Size
	}
	for _, f := range files {
		ref, ok := out.FileReferences[f.DuplicateOfHash]
		if !f.IsDuplicate || !ok {
			continue
		}
		ref.RefCount++
		out.FileReferences[f.DuplicateOfHash] = ref
		out.DuplicateFiles++
		out.BytesSaved += f.Size
		out.BytesProcessed += f.Size
	}
	if out.BytesProcessed > 0 {
		out.DeduplicationPct = float64(out.BytesSaved) / float64(out.BytesProcessed) * 100
	}
	return out
}

// ExportToManifest converts the deduplication index to manifest deduplication metadata
// This is called after upload completes to include dedup info in the manifest
func (d *FileDeduplicationIndex) ExportToManifest() *ManifestDeduplication {
	d.mu.RLock()
	defer d.mu.RUnlock()

	stats := d.GetStats()

	// Convert file locations to manifest format
	fileRefs := make(map[string]FileReference, len(d.contentHash))
	for hash, loc := range d.contentHash {
		fileRefs[hash] = FileReference{
			Hash:     hash,
			ShardID:  loc.ShardID,
			ChunkID:  loc.ChunkID,
			S3Key:    loc.S3Key,
			Size:     loc.Size,
			RefCount: atomic.LoadInt32(&loc.RefCount),
		}
	}

	return &ManifestDeduplication{
		Enabled:          true,
		UniqueFiles:      stats.UniqueFiles,
		DuplicateFiles:   stats.DuplicateFiles,
		BytesSaved:       stats.BytesSaved,
		BytesProcessed:   stats.BytesProcessed,
		DeduplicationPct: d.DeduplicationRatio() * 100,
		FileReferences:   fileRefs,
	}
}

// ManifestDeduplication represents deduplication metadata stored in the manifest
type ManifestDeduplication struct {
	Enabled          bool                     `json:"enabled"`
	UniqueFiles      int64                    `json:"unique_files"`
	DuplicateFiles   int64                    `json:"duplicate_files"`
	BytesSaved       int64                    `json:"bytes_saved"`
	BytesProcessed   int64                    `json:"bytes_processed"`
	DeduplicationPct float64                  `json:"deduplication_pct"` // Percentage of bytes saved
	FileReferences   map[string]FileReference `json:"file_references"`   // Hash -> location mapping
}

// FileReference represents a file reference in the manifest deduplication metadata
type FileReference struct {
	Hash     string `json:"hash"`      // SHA-256 hash
	ShardID  int    `json:"shard_id"`  // Shard containing the file
	ChunkID  int    `json:"chunk_id"`  // Chunk containing the file
	S3Key    string `json:"s3_key"`    // S3 key of the chunk
	Size     int64  `json:"size"`      // File size in bytes
	RefCount int32  `json:"ref_count"` // Number of references to this file
}
