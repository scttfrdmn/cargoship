package manifest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

const (
	// ManifestVersion is the current manifest format version. 2.3 adds
	// Manifest.RequiredFeatures, the features a reader must understand (#1504).
	// 2.2 added dataset versioning (Manifest.DatasetID, VersionOrdinal; #521).
	// 2.1 added the optional random-access frame index (ChunkEntry.Frames,
	// FileEntry.ArchiveOffset, Manifest.FormatFeatures; #436). The schema is
	// additive, but a manifest a release before v0.58.0 wrote, of whatever
	// version, lacks FormatFeatureFloor and is refused (#3166).
	ManifestVersion = "2.3"

	// FormatFeatureFloor is the format floor's marker (#3166): every manifest
	// this release writes lists it in Manifest.RequiredFeatures, and a reader
	// refuses one that doesn't, as a release before v0.58.0 wrote it
	// (floor.ManifestRefusal). A release from v0.51.0 to v0.57.x refuses a manifest
	// that lists it, as a feature it doesn't know.
	FormatFeatureFloor = floor.Feature

	// ChecksumAlgorithmSHA256 is the hash algorithm recorded in
	// Manifest.ChecksumAlgorithm for chunk (and per-file) checksums. It matches
	// the SHA-256 (hex) used by the deduplication index. (#271)
	ChecksumAlgorithmSHA256 = "sha256"

	// FormatFeatureFrames is the Manifest.FormatFeatures marker set when at least
	// one chunk carries a random-access frame index (#436). A reader must
	// understand it (Manifest.RequiredFeatures, #1504).
	FormatFeatureFrames = "frames"

	// FormatFeatureDirect is the Manifest.FormatFeatures marker of a direct
	// upload: each file is its own object and the manifest records no chunks
	// (#166). A reader must understand it (#1504).
	FormatFeatureDirect = "direct"

	// FormatFeatureEncryptedManifest is the Manifest.FormatFeatures marker of a
	// manifest stored KMS-envelope-encrypted (--encrypt-manifest, #163). A
	// reader must understand it (#1504).
	FormatFeatureEncryptedManifest = "encrypted-manifest"

	// FormatFeatureVersioning is the Manifest.FormatFeatures marker set when the
	// manifest carries dataset-versioning identity (DatasetID/VersionOrdinal; #521).
	// A reader may ignore it.
	FormatFeatureVersioning = "versioning"

	// FormatFeatureWriters is the Manifest.FormatFeatures marker set when the upload
	// is writer-isolated (Manifest.WriterID set; objects under writers/<id>/; #520).
	// A reader may ignore it.
	FormatFeatureWriters = "writers"

	// ManifestFileName is the standard manifest filename
	ManifestFileName = "manifest.json"

	// ManifestFileNameGZ is the compressed manifest filename
	ManifestFileNameGZ = "manifest.json.gz"
)

// canRecomputeChecksum reports whether algo names a hash this build can
// actually recompute to verify content: sha256, which every manifest this
// build reads records (the format floor, #3166). Any other value, "" included,
// is a hash we do not implement — a future format we cannot yet read, or a
// tampered manifest.
//
// Callers on the restore/verify paths use this to fail CLOSED (CSH-SEC-005): a
// recorded checksum we cannot recompute is treated as unverifiable, never as a
// silent pass, so a manifest declaring an unknown algorithm can no longer switch
// off integrity checking while still presenting legitimate-looking checksums.
func canRecomputeChecksum(algo string) bool {
	return algo == ChecksumAlgorithmSHA256
}

// Builder helps construct a manifest incrementally during upload
// All methods are thread-safe for concurrent use (Issue #88)
type Builder struct {
	mu       sync.RWMutex
	manifest *Manifest

	// Hostname for upload source tracking
	hostname string

	// #447: keys of files already recorded, so a resumed run (which preloads the
	// prior manifest's Files) does not re-append them when the scanner rediscovers
	// the same corpus and doubles TotalFiles. Keyed by fileEntryKey.
	seen map[string]bool

	// #1959: the keys (fileEntryKey) of the entries NewBuilderFromExisting
	// preloaded, and of those a scan of this run recorded again (AddFile,
	// AddFileBatch). Unscanned is the difference. Both are nil for a builder
	// that preloaded nothing.
	preloaded map[string]bool
	rescanned map[string]bool

	// replaced is the entries ReplaceFile replaced that named an object of
	// their own (#2310): a stored file's, which no entry may name now.
	replaced []FileEntry

	// byPath indexes manifest.Files by Path: the position of the first entry
	// recorded for each path. A direct upload updates one entry per stored file
	// (RecordDirect), and finding it by a scan made an upload of n files O(n²)
	// under the lock (#1342). Entries are
	// only ever appended, so a position never moves.
	byPath map[string]int

	// chunkLevels counts the compressed chunks by the zstd level they were
	// compressed at (RecordChunkLevel, #1447).
	chunkLevels map[int]int
}

// fileEntryKey is a FileEntry's unique identity for dedup — its path, plus the
// part index for a split file (so each part of a split file is distinct).
func fileEntryKey(e FileEntry) string {
	return e.Path + "#" + strconv.Itoa(e.PartIndex)
}

// NewBuilder creates a new manifest builder
func NewBuilder(uploadID, sourcePath, bucket, prefix, region string) (*Builder, error) {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}

	return &Builder{
		manifest: &Manifest{
			Version:           ManifestVersion,
			UploadID:          uploadID,
			CreatedAt:         time.Now(),
			SourcePath:        sourcePath,
			Hostname:          hostname,
			Bucket:            bucket,
			Prefix:            prefix,
			Region:            region,
			ChecksumAlgorithm: ChecksumAlgorithmSHA256,
			SyncType:          SyncTypeFull, // SetSyncInfo records an incremental one
			Files:             make([]FileEntry, 0),
			Chunks:            make([]ChunkEntry, 0),
			Shards:            make([]ShardEntry, 0),
		},
		hostname: hostname,
		seen:     make(map[string]bool),
		byPath:   make(map[string]int),
	}, nil
}

// NewBuilderFromExisting creates a builder from an existing manifest for resume (Issue #157)
func NewBuilderFromExisting(existing *Manifest) (*Builder, error) {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}

	// Clone the existing manifest to avoid modifying the original
	cloned := &Manifest{
		Version:           existing.Version,
		UploadID:          existing.UploadID,
		CreatedAt:         existing.CreatedAt,
		CompletedAt:       existing.CompletedAt,
		SourcePath:        existing.SourcePath,
		Hostname:          hostname, // Use current hostname for resumed portion
		Bucket:            existing.Bucket,
		Prefix:            existing.Prefix,
		Region:            existing.Region,
		TotalFiles:        existing.TotalFiles,
		TotalBytes:        existing.TotalBytes,
		TotalChunks:       existing.TotalChunks,
		ShardCount:        existing.ShardCount,
		CompressionType:   existing.CompressionType,
		CompressionLevel:  existing.CompressionLevel,
		CompressionRatio:  existing.CompressionRatio,
		ChecksumAlgorithm: existing.ChecksumAlgorithm,
		FormatFeatures:    append([]string(nil), existing.FormatFeatures...),
		RequiredFeatures:  append([]string(nil), existing.RequiredFeatures...), // #1504
		Files:             storedFiles(existing.Files),
		Chunks:            append([]ChunkEntry(nil), existing.Chunks...),
		Shards:            append([]ShardEntry(nil), existing.Shards...),
		VersionInfo:       existing.VersionInfo,
		GitMetadata:       existing.GitMetadata,
		DVCPipeline:       existing.DVCPipeline,
		// #913: these were dropped, so a resumed upload lost its encryption
		// settings (and wrote a plaintext manifest for an --encrypt-manifest
		// upload) and could detach from its dataset chain.
		PreviousManifestID: existing.PreviousManifestID,
		SyncType:           existing.SyncType,
		DatasetID:          existing.DatasetID,
		VersionOrdinal:     existing.VersionOrdinal,
		WriterID:           existing.WriterID,
		SourceLink:         existing.SourceLink, // #1359
		DeletedPaths:       append([]string(nil), existing.DeletedPaths...),
		TrackDeletes:       cloneBool(existing.TrackDeletes), // #1757
		ReplacesManifestID: existing.ReplacesManifestID,      // #1890 review round 3
		NotBefore:          existing.NotBefore,               // #3053
		Encryption:         cloneEncryption(existing.Encryption),
		Deduplication:      existing.Deduplication,
		// #2297: so a resumed run records how its source compares names.
		SourceFoldsCase: cloneBool(existing.SourceFoldsCase),
	}

	// #447: seed the dedup set from the preloaded files so a resumed run that
	// re-scans the same corpus doesn't append them again (which doubled TotalFiles).
	seen := make(map[string]bool, len(cloned.Files))
	preloaded := make(map[string]bool, len(cloned.Files))
	cloned.TotalFiles, cloned.TotalBytes = 0, 0
	for _, f := range cloned.Files {
		seen[fileEntryKey(f)] = true
		preloaded[fileEntryKey(f)] = true
		cloned.TotalFiles++
		cloned.TotalBytes += f.Size
	}

	b := &Builder{
		manifest:  cloned,
		hostname:  hostname,
		seen:      seen,
		preloaded: preloaded,
	}
	b.reindexFiles()
	// #1447: the interrupted run's compressed chunks count at the level its
	// manifest records.
	if existing.CompressionLevel > 0 {
		n := 0
		for _, c := range cloned.Chunks {
			if strings.HasSuffix(c.S3Key, ".tar.zst") {
				n++
			}
		}
		if n > 0 {
			b.chunkLevels = map[int]int{existing.CompressionLevel: n}
		}
	}
	return b, nil
}

// cloneBool copies p, so a resumed builder can't alias the source manifest.
func cloneBool(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// cloneEncryption copies e so a resumed builder can't alias the source manifest.
func cloneEncryption(e *EncryptionMetadata) *EncryptionMetadata {
	if e == nil {
		return nil
	}
	c := *e
	return &c
}

// storedFiles returns the entries that reached S3 (non-empty S3Key). A partial
// manifest also lists files whose chunk had not been uploaded yet, bound to that
// run's chunk IDs. Those IDs mean nothing to the resumed run, whose scan assigns new
// ones (#904), so the entries are dropped and the re-scan records them afresh.
func storedFiles(files []FileEntry) []FileEntry {
	out := make([]FileEntry, 0, len(files))
	for _, f := range files {
		if f.S3Key != "" {
			out = append(out, f)
		}
	}
	return out
}

// ChunkFile identifies one file, or one part of a split file, packed into a chunk,
// with the size and modification time the scan recorded for it.
type ChunkFile struct {
	Path      string
	PartIndex int
	Size      int64
	ModTime   time.Time
}

// BindChunkFiles points the entries for files at the chunk that now holds them,
// matching by path and part rather than by chunk ID, and records the new chunk ID,
// shard, S3 key, size and modification time (thread-safe).
//
// Binding by chunk ID was wrong on resume (#904). The scan skips a file already
// preloaded from the partial manifest, so its entry keeps the PREVIOUS run's chunk
// ID. Chunk IDs are not stable between runs, so that old ID could belong to an
// unrelated new chunk, and binding by ID pointed entries at objects that do not
// hold them. Binding by path is right in both cases, and on a fresh run it is the
// same as binding by ID.
func (b *Builder) BindChunkFiles(chunkID, shardID int, s3Key string, files []ChunkFile) {
	if len(files) == 0 {
		return
	}
	want := make(map[string]ChunkFile, len(files))
	for _, f := range files {
		want[f.Path+"#"+strconv.Itoa(f.PartIndex)] = f
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.manifest.Files {
		e := &b.manifest.Files[i]
		f, ok := want[fileEntryKey(*e)]
		if !ok {
			continue
		}
		b.manifest.TotalBytes += f.Size - e.Size
		e.ChunkID = chunkID
		e.ShardID = shardID
		e.S3Key = s3Key
		e.Size = f.Size
		e.ModTime = f.ModTime
		// A rebound entry's checksum and tar offset described the old chunk's copy.
		// The caller sets this chunk's values next; clear them so a stale value
		// can't survive when checksums or framing are off.
		e.Checksum = ""
		e.ContentHash = ""
		e.ArchiveOffset = 0
	}
}

// AddFile adds a file to the manifest (thread-safe)
func (b *Builder) AddFile(entry FileEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()

	key := fileEntryKey(entry)
	if b.seen[key] { // #447: already recorded (e.g. preloaded on resume) — don't duplicate
		b.noteRescanned(key)
		return
	}
	b.seen[key] = true
	b.appendFile(entry)
}

// ReplaceFile records entry, in place of the entry the builder holds for its
// key, its path and part, if it holds one (thread-safe). AddFile keeps that
// entry instead, which is right for a file a resumed run stores again: the
// uploader binds the entry to the object that holds it (BindChunkFiles,
// RecordDirect).
//
// #2310: a file a resumed --enable-dedup run finds is a copy of another
// isn't stored again, so nothing rebinds the entry the interrupted run
// stored. It kept its old bytes, modification time and object, which a
// restore returned and `verify --deep` passed. The copy's entry replaces it.
// The replaced entry's object, when it named one of its own, is listed by
// Replaced.
func (b *Builder) ReplaceFile(entry FileEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()

	key := fileEntryKey(entry)
	if !b.seen[key] {
		b.seen[key] = true
		b.appendFile(entry)
		return
	}
	b.noteRescanned(key)
	old := b.entryOf(key, entry.Path)
	if old == nil {
		// Recorded, but no longer in the files Build hands out.
		b.appendFile(entry)
		return
	}
	if old.S3Key != "" && !old.IsDuplicate { // a duplicate's object is its original's
		b.replaced = append(b.replaced, *old)
	}
	b.manifest.TotalBytes += entry.Size - old.Size
	*old = entry
}

// ReplaceDuplicate is ReplaceFile for a file that isn't a duplicate: it
// replaces the entry the builder holds for entry's key only when that is a
// duplicate's (FileEntry.IsDuplicate), and reports whether it did
// (thread-safe). Otherwise it changes nothing, and the scan records the file
// as before (AddFileBatch).
//
// #2310: a resumed upload preloads the entries its interrupted run recorded,
// a duplicate's among them when that run's final manifest write was refused
// after PatchDuplicateLocations had pointed it at its original's object
// (#1899). A file that isn't a copy now is stored again, and the uploader
// bound that entry to the new object (BindChunkFiles, RecordDirect), but the
// entry still said it was a duplicate, so PatchDuplicateLocations pointed it
// at its old original's object again, and a restore of it failed.
func (b *Builder) ReplaceDuplicate(entry FileEntry) bool {
	key := fileEntryKey(entry)
	// Only a preloaded entry can be a duplicate's when the scan reaches its
	// file, so a run that preloaded nothing, or not this file, takes no write
	// lock for each file it finds isn't a copy.
	b.mu.RLock()
	preloaded := b.preloaded[key]
	b.mu.RUnlock()
	if !preloaded {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.seen[key] {
		return false
	}
	old := b.entryOf(key, entry.Path)
	if old == nil || !old.IsDuplicate {
		return false
	}
	b.noteRescanned(key)
	b.manifest.TotalBytes += entry.Size - old.Size
	*old = entry
	return true
}

// entryOf returns the entry the builder holds for key, an entry key
// (fileEntryKey) of path, or nil when it holds none. The caller holds b.mu.
func (b *Builder) entryOf(key, path string) *FileEntry {
	if e := b.fileByPath(path); e != nil && fileEntryKey(*e) == key {
		return e
	}
	for i := range b.manifest.Files {
		if fileEntryKey(b.manifest.Files[i]) == key {
			return &b.manifest.Files[i]
		}
	}
	return nil
}

// Replaced returns the entries ReplaceFile replaced that named an object of
// their own (#2310): a file the interrupted run of a resumed upload stored,
// which this run recorded as a copy of another. An object no entry names now
// isn't one the manifest holds.
func (b *Builder) Replaced() []FileEntry {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return slices.Clone(b.replaced)
}

// noteRescanned records that this run's scan found the file, or the part of a
// split file, of entry key again, if the builder preloaded it (#1959). The
// caller holds b.mu.
func (b *Builder) noteRescanned(key string) {
	if !b.preloaded[key] {
		return
	}
	if b.rescanned == nil {
		b.rescanned = make(map[string]bool, len(b.preloaded))
	}
	b.rescanned[key] = true
}

// Unscanned returns the keys of the entries the builder preloaded from a
// partial manifest (NewBuilderFromExisting) that this run's scan didn't
// record again (#1959): the files, and the parts of split files, that the
// interrupted run stored and the source no longer has. It is nil when there
// are none. Read it once the scan is complete, as WithoutEntries takes it.
func (b *Builder) Unscanned() map[string]bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var out map[string]bool
	for key := range b.preloaded {
		if !b.rescanned[key] {
			if out == nil {
				out = make(map[string]bool)
			}
			out[key] = true
		}
	}
	return out
}

// WithoutEntries returns m without the file entries whose key, their path and
// part (fileEntryKey), is in keys, with TotalFiles and TotalBytes taken down
// by them, and the entries it left out (#1959). With none to leave out it
// returns m itself. Otherwise the result is a copy of m with files of its own,
// and m is unchanged.
//
// A resumed run's scan finds a file the interrupted run stored only if the
// source still has it. The entry stayed in the final manifest, bound to the
// stored chunk, so the chunk stayed too, and its other files, which the
// resume packs into new chunks, were stored twice. Without the entry, the
// stored chunk is bound to no file (WithoutUnboundChunks).
func (m *Manifest) WithoutEntries(keys map[string]bool) (*Manifest, []FileEntry) {
	if len(keys) == 0 {
		return m, nil
	}
	var dropped []FileEntry
	kept := make([]FileEntry, 0, len(m.Files))
	for _, f := range m.Files {
		if keys[fileEntryKey(f)] {
			dropped = append(dropped, f)
			continue
		}
		kept = append(kept, f)
	}
	if len(dropped) == 0 {
		return m, nil
	}
	out := *m
	out.Files = kept
	for _, f := range dropped {
		out.TotalFiles = max(out.TotalFiles-1, 0)
		out.TotalBytes = max(out.TotalBytes-f.Size, 0)
	}
	return &out, dropped
}

// WithTombstones returns m with the paths of dropped, entries WithoutEntries
// left out, recorded deleted (DeletedPaths), when m is a version a sync that
// tracks deletes builds on another (PreviousManifestID, TrackDeletes) (#1959).
// Without a tombstone the version it builds on shows its copy of the file
// again, though the source no longer has it, as a sync that tracks deletes
// records. A path that an entry of m still stores, as a split file that lost
// parts does, isn't one, nor is one m already records. Otherwise, or with no
// path to add, it returns m itself; the result is a copy, and m is unchanged.
//
// A file the version builds on doesn't have, which the interrupted run
// stored as a new one, gets a tombstone a sync of the source as it is now
// wouldn't write. Since no version before m has the file, the tombstone
// changes nothing a restore sees (MergeChain).
func (m *Manifest) WithTombstones(dropped []FileEntry) *Manifest {
	if len(dropped) == 0 || m.PreviousManifestID == "" || m.TrackDeletes == nil || !*m.TrackDeletes {
		return m
	}
	skip := make(map[string]bool, len(m.Files)+len(m.DeletedPaths))
	for _, f := range m.Files {
		skip[f.Path] = true
	}
	for _, d := range m.DeletedPaths {
		skip[d] = true
	}
	var add []string
	for _, f := range dropped {
		if !skip[f.Path] {
			skip[f.Path] = true
			add = append(add, f.Path)
		}
	}
	if len(add) == 0 {
		return m
	}
	out := *m
	out.DeletedPaths = append(append(make([]string, 0, len(m.DeletedPaths)+len(add)), m.DeletedPaths...), add...)
	return &out
}

// appendFile appends entry to the manifest's files, indexing it by path, and
// counts it. The caller holds b.mu.
func (b *Builder) appendFile(entry FileEntry) {
	if _, ok := b.byPath[entry.Path]; !ok {
		b.byPath[entry.Path] = len(b.manifest.Files)
	}
	b.manifest.Files = append(b.manifest.Files, entry)
	b.manifest.TotalFiles++
	b.manifest.TotalBytes += entry.Size
}

// fileByPath returns the first entry recorded for path, or nil when there is
// none. The caller holds b.mu.
func (b *Builder) fileByPath(path string) *FileEntry {
	i, ok := b.byPath[path]
	if !ok {
		return nil
	}
	if i >= len(b.manifest.Files) || b.manifest.Files[i].Path != path {
		// Build hands out the live manifest, so a caller could have reordered
		// its files. Re-index rather than update the wrong entry.
		b.reindexFiles()
		if i, ok = b.byPath[path]; !ok {
			return nil
		}
	}
	return &b.manifest.Files[i]
}

// reindexFiles rebuilds byPath from the manifest's files. The caller holds
// b.mu.
func (b *Builder) reindexFiles() {
	b.byPath = make(map[string]int, len(b.manifest.Files))
	for i := range b.manifest.Files {
		if _, ok := b.byPath[b.manifest.Files[i].Path]; !ok {
			b.byPath[b.manifest.Files[i].Path] = i
		}
	}
}

// AddFileBatch adds multiple files to the manifest in a single lock (Issue #34 Phase 1.4)
// More efficient than calling AddFile repeatedly when adding many files at once
func (b *Builder) AddFileBatch(entries []FileEntry) {
	if len(entries) == 0 {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	// #447: skip entries already recorded (resume preloads the prior Files), so a
	// re-scan of the same corpus can't double TotalFiles.
	for _, entry := range entries {
		key := fileEntryKey(entry)
		if b.seen[key] {
			b.noteRescanned(key) // #1959
			continue
		}
		b.seen[key] = true
		b.appendFile(entry)
	}
}

// AddChunk adds a chunk to the manifest (thread-safe)
func (b *Builder) AddChunk(entry ChunkEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.Chunks = append(b.manifest.Chunks, entry)
	b.manifest.TotalChunks++
}

// SetCompression sets compression information (thread-safe). Finalize
// replaces level and ratio with what the chunks recorded (#1447).
func (b *Builder) SetCompression(compressionType string, level int, ratio float64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.CompressionType = compressionType
	b.manifest.CompressionLevel = level
	b.manifest.CompressionRatio = ratio
}

// RecordChunkLevel counts a chunk compressed at zstd level level, and sets the
// manifest's compression_level to the level most chunks used, so a partial
// manifest carries it too (thread-safe, #1447). Level 0, a plain tar chunk, is
// not counted.
func (b *Builder) RecordChunkLevel(level int) {
	if level <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.chunkLevels == nil {
		b.chunkLevels = make(map[int]int)
	}
	b.chunkLevels[level]++
	b.manifest.CompressionLevel = mostCommonLevel(b.chunkLevels)
}

// mostCommonLevel returns the level with the most chunks; on a tie, the lowest
// of those levels. It returns 0 for no chunks.
func mostCommonLevel(counts map[int]int) int {
	best, bestN := 0, 0
	for level, n := range counts {
		if n > bestN || (n == bestN && level < best) {
			best, bestN = level, n
		}
	}
	return best
}

// recordAchievedCompression sets m's compression_ratio to its chunks' stored
// bytes over their files' bytes, and, with levels, compression_level to the
// level most compressed chunks used (#1447). Both were placeholders before
// v0.51.0: 1.0 and 3. An upload with no chunks (direct, or empty) stores its
// files as they are, ratio 1.0, at level 0. With no levels counted, the level
// m already records stays: a resume that compressed no chunk keeps the level
// its partial manifest records.
func (m *Manifest) recordAchievedCompression(levels map[int]int) {
	var stored, original int64
	for _, c := range m.Chunks {
		stored += c.CompressedSize
		original += c.UncompressedSize
	}
	switch {
	case len(m.Chunks) == 0:
		m.CompressionRatio, m.CompressionLevel = 1.0, 0
		return
	case original > 0:
		m.CompressionRatio = float64(stored) / float64(original)
	default: // chunks of empty files only
		m.CompressionRatio = 1.0
	}
	if len(levels) > 0 {
		m.CompressionLevel = mostCommonLevel(levels)
	}
}

// SetShardCount sets the number of shards (thread-safe)
func (b *Builder) SetShardCount(count int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.ShardCount = count
	// Initialize shard entries
	b.manifest.Shards = make([]ShardEntry, count)
	for i := 0; i < count; i++ {
		b.manifest.Shards[i] = ShardEntry{
			ID:        i,
			Prefix:    UploadKey(b.manifest.Prefix, b.manifest.UploadID, fmt.Sprintf("shard-%d", i)),
			ChunkKeys: make([]string, 0),
		}
	}
}

// SetSyncInfo sets sync-related fields for incremental sync (Issue #148, thread-safe)
func (b *Builder) SetSyncInfo(syncType string, previousUploadID string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.SyncType = syncType
	b.manifest.PreviousManifestID = previousUploadID
}

// SetDeletedPaths records the paths removed in this incremental version relative
// to its predecessor (Issue #555). Called only when delete tracking is enabled.
func (b *Builder) SetDeletedPaths(paths []string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.DeletedPaths = paths
}

// SetTrackDeletes records whether the sync writing this version records the
// files deleted from its source (#1757, Manifest.TrackDeletes).
func (b *Builder) SetTrackDeletes(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.TrackDeletes = &on
}

// SetSourceFoldsCase records whether the source opens a name under another
// case as the same file (#2297, Manifest.SourceFoldsCase), as
// ProbeSourceFoldsCase answers; nil records nothing. Thread-safe.
func (b *Builder) SetSourceFoldsCase(folds *bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.SourceFoldsCase = cloneBool(folds)
}

// SourceFoldsCase reports whether the manifest records that its source
// ignores case (SetSourceFoldsCase). Thread-safe.
func (b *Builder) SourceFoldsCase() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return foldsCase(b.manifest)
}

// SetReplaces records the upload a full version written in place of an
// incremental one replaced as HEAD (#1890 review round 3,
// Manifest.ReplacesManifestID). "" records none. Thread-safe.
func (b *Builder) SetReplaces(uploadID string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.ReplacesManifestID = uploadID
}

// SetNotBefore records at as the earliest time a read by date counts the
// version from (Manifest.NotBefore, #3053), when it is later than the
// version's CreatedAt and than what it records. A full version records the
// time a read counts the version it replaced from, by EffectiveTimes over
// the dataset's members in the listing a read reads. A read counts
// it from that time only while that version is stored, so a full version
// that a writer whose clock was behind stored would otherwise count from
// its own time once that version is deleted or pruned. Thread-safe.
func (b *Builder) SetNotBefore(at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if at.After(b.manifest.CreatedAt) && at.After(b.manifest.NotBefore) {
		b.manifest.NotBefore = at.UTC()
	}
}

// SetDatasetInfo records the dataset-versioning identity (Issue #521): the
// DatasetID this upload belongs to (the version chain's stable name — the chain
// root's UploadID, or a user slug) and its 1-based VersionOrdinal. It also marks
// the manifest with the "versioning" format feature. A datasetID of "" leaves
// the manifest un-versioned (legacy behavior). Thread-safe.
func (b *Builder) SetDatasetInfo(datasetID string, ordinal int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if datasetID == "" {
		return
	}
	b.manifest.DatasetID = datasetID
	b.manifest.VersionOrdinal = ordinal
	for _, f := range b.manifest.FormatFeatures {
		if f == FormatFeatureVersioning {
			return
		}
	}
	b.manifest.FormatFeatures = append(b.manifest.FormatFeatures, FormatFeatureVersioning)
}

// SetWriterID records the writer/agent identity that produced this upload
// (Issue #520) and marks the manifest with the "writers" format feature. An empty
// writerID leaves the manifest single-writer (legacy behavior). The value is
// advisory attribution; the writers/<id>/ key segment (folded into the S3 prefix,
// see pipeline.WriterPrefix) is authoritative for location. Thread-safe.
func (b *Builder) SetWriterID(writerID string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if writerID == "" {
		return
	}
	b.manifest.WriterID = writerID
	for _, f := range b.manifest.FormatFeatures {
		if f == FormatFeatureWriters {
			return
		}
	}
	b.manifest.FormatFeatures = append(b.manifest.FormatFeatures, FormatFeatureWriters)
}

// SetSourceLink records the symbolic link the source was given as, when the
// upload followed one to the directory in SourcePath (#1359). An empty link
// leaves the field out. Thread-safe.
func (b *Builder) SetSourceLink(link string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.manifest.SourceLink = link
}

// SetEncryption sets encryption metadata (Issue #163, thread-safe)
func (b *Builder) SetEncryption(kmsKeyID string, manifestEncrypted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if kmsKeyID == "" && !manifestEncrypted {
		b.manifest.Encryption = nil
		return
	}

	b.manifest.Encryption = &EncryptionMetadata{
		Enabled:           kmsKeyID != "",
		DataKMSKeyID:      kmsKeyID,
		ManifestEncrypted: manifestEncrypted,
	}
}

// SetDeduplication sets deduplication metadata (Issue #108, thread-safe)
func (b *Builder) SetDeduplication(dedup *ManifestDeduplication) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.Deduplication = dedup
}

// SetGitMetadata stores Git repository state in the manifest (Issue #185, thread-safe).
// Pass nil to clear a previously set value.
func (b *Builder) SetGitMetadata(meta *GitMetadata) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.GitMetadata = meta
}

// SetDVCPipeline stores DVC pipeline provenance in the manifest (Issue #185, thread-safe).
// Pass nil to clear a previously set value.
func (b *Builder) SetDVCPipeline(pipeline *DVCPipeline) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.DVCPipeline = pipeline
}

// UpdateShardStats updates statistics for a shard (thread-safe)
func (b *Builder) UpdateShardStats(shardID int, chunkKey string, fileCount int64, uncompressed, compressed int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if shardID < 0 || shardID >= len(b.manifest.Shards) {
		return
	}

	shard := &b.manifest.Shards[shardID]
	shard.ChunkCount++
	shard.FileCount += fileCount
	shard.UncompressedSize += uncompressed
	shard.CompressedSize += compressed
	shard.ChunkKeys = append(shard.ChunkKeys, chunkKey)
}

// WithoutUnboundChunks returns m without the chunks whose S3 key is in keys
// and that no file entry is bound to, each also taken out of its shard's
// statistics, and the chunks it left out (#1440). With none to leave out it
// returns m itself. Otherwise the result is a copy of m that shares its files,
// with compression_ratio over the chunks it keeps (#1447), and m is unchanged.
//
// A resume can't skip a stored chunk when one of its files changed, so it
// uploads all of that chunk's files again and binds them to new chunks
// (Builder.BindChunkFiles). The stored chunk then holds no file the manifest
// restores, and it stayed listed. keys limits this to the chunks the resume
// preloaded: a chunk added by this run always has its files bound to it.
func (m *Manifest) WithoutUnboundChunks(keys map[string]bool) (*Manifest, []ChunkEntry) {
	if len(keys) == 0 {
		return m, nil
	}
	bound := make(map[string]bool, len(m.Chunks))
	for _, f := range m.Files {
		for _, k := range []string{f.S3Key, f.OriginalS3Key} {
			if k != "" {
				bound[k] = true
			}
		}
	}
	var dropped []ChunkEntry
	kept := make([]ChunkEntry, 0, len(m.Chunks))
	for _, c := range m.Chunks {
		if keys[c.S3Key] && !bound[c.S3Key] {
			dropped = append(dropped, c)
			continue
		}
		kept = append(kept, c)
	}
	if len(dropped) == 0 {
		return m, nil
	}
	out := *m
	out.Chunks = kept
	out.TotalChunks = max(m.TotalChunks-len(dropped), 0)
	out.Shards = append([]ShardEntry(nil), m.Shards...)
	for _, c := range dropped {
		if c.ShardID < 0 || c.ShardID >= len(out.Shards) {
			continue
		}
		s := &out.Shards[c.ShardID]
		rest := make([]string, 0, len(s.ChunkKeys))
		removed := false
		for _, k := range s.ChunkKeys {
			if k == c.S3Key && !removed {
				removed = true
				continue
			}
			rest = append(rest, k)
		}
		if !removed {
			continue // the shard never counted it
		}
		s.ChunkKeys = rest
		s.ChunkCount = max(s.ChunkCount-1, 0)
		s.FileCount = max(s.FileCount-int64(c.FileCount), 0)
		s.UncompressedSize = max(s.UncompressedSize-c.UncompressedSize, 0)
		s.CompressedSize = max(s.CompressedSize-c.CompressedSize, 0)
	}
	// #1447: Finalize recorded the ratio over every chunk, the dropped ones too.
	// The level stays (0 if no chunk is left): chunks don't record their level,
	// so it can't be recounted without the dropped ones.
	out.recordAchievedCompression(nil)
	return &out, dropped
}

// UpdateFileS3Keys updates all files in a chunk with the chunk's S3 key and shard ID (thread-safe)
//
// Deprecated: it binds by chunk ID, which misbinds a resumed upload's preloaded
// entries (#904). Use BindChunkFiles.
func (b *Builder) UpdateFileS3Keys(chunkID int, shardID int, s3Key string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for i := range b.manifest.Files {
		if b.manifest.Files[i].ChunkID == chunkID {
			b.manifest.Files[i].ShardID = shardID
			b.manifest.Files[i].S3Key = s3Key
		}
	}
}

// SetFileChecksums records per-file content hashes into the matching FileEntry
// records for the given chunk (#271). Keys are FileEntry.Path, or "path#part"
// for split-file parts; a whole-file key sets Checksum on every entry with that
// path in the chunk, while a "path#part" key sets it on the matching part.
// Files not present in the map are left unchanged (e.g. checksums disabled).
func (b *Builder) SetFileChecksums(chunkID int, checksums map[string]string) {
	if len(checksums) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	for i := range b.manifest.Files {
		f := &b.manifest.Files[i]
		if f.ChunkID != chunkID {
			continue
		}
		key := f.Path
		if f.TotalParts > 1 {
			key = fmt.Sprintf("%s#%d", f.Path, f.PartIndex)
		}
		if sum, ok := checksums[key]; ok {
			f.Checksum = sum
		}
	}
}

// SetFileArchiveOffsets records each file's data offset within the chunk's
// uncompressed tar stream into the matching FileEntry records for the given
// chunk (format 2.1, #436). Keys follow the same convention as SetFileChecksums:
// FileEntry.Path, or "path#part" for split-file parts. Files not present in the
// map are left unchanged (e.g. framing disabled, --frame-size 0).
func (b *Builder) SetFileArchiveOffsets(chunkID int, offsets map[string]int64) {
	if len(offsets) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	for i := range b.manifest.Files {
		f := &b.manifest.Files[i]
		if f.ChunkID != chunkID {
			continue
		}
		key := f.Path
		if f.TotalParts > 1 {
			key = fmt.Sprintf("%s#%d", f.Path, f.PartIndex)
		}
		if off, ok := offsets[key]; ok {
			f.ArchiveOffset = off
		}
	}
}

// AddFormatFeature records an optional format-2.1 capability marker (e.g.
// FormatFeatureFrames) on the manifest, de-duplicating (#436). Thread-safe.
func (b *Builder) AddFormatFeature(feature string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, f := range b.manifest.FormatFeatures {
		if f == feature {
			return
		}
	}
	b.manifest.FormatFeatures = append(b.manifest.FormatFeatures, feature)
}

// UpdateFileS3KeyByPath updates the S3Key, ShardID, ChunkID and (when non-empty)
// Checksum for the single FileEntry whose Path matches path. Used by direct
// upload mode where each file has its own S3 key (unlike chunk-based mode where
// all files in a chunk share the same key). checksum is the SHA-256 of the file
// bytes as streamed to S3, so direct mode carries the same per-file integrity as
// packed mode (CSH-SEC-002); pass "" when checksums are disabled.
func (b *Builder) UpdateFileS3KeyByPath(path string, shardID int, s3Key, checksum string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.fileByPath(path)
	if f == nil {
		return
	}
	f.S3Key = s3Key
	f.ShardID = shardID
	f.ChunkID = 0 // direct mode: no chunking
	if checksum != "" {
		f.Checksum = checksum
	}
}

// PatchDuplicateLocations fills in the real chunk/object location for every
// duplicate FileEntry (#481). A duplicate is recorded at SCAN time with the
// placeholder location the dedup index held then — an empty S3Key and ChunkID
// -1 — because the file's real location isn't known until its content's first
// occurrence has been uploaded. Left unpatched, a duplicate has S3Key "" and is
// unrestorable: restore keys on S3Key, and fails a file with none, named,
// before it fetches anything (ErrNotStored, #3163). Call after uploads
// complete, before Finalize.
//
// The index maps a content hash to the first occurrence's PATH (set at scan
// time, so it's available in both direct and chunked modes); the original's own
// FileEntry has the real S3Key by now (patched by UpdateFileS3Keys /
// UpdateFileS3KeyByPath). So we resolve each duplicate through the original
// entry, which works regardless of upload mode.
//
// #2309: a duplicate whose original was stored as it was after it changed
// (UnheldDuplicates) isn't pointed at it: that object doesn't hold the
// duplicate's bytes. The caller leaves such a duplicate out. The original's
// entry is compared with the file as index hashed it on its size, always, so
// an entry must record the size its object holds; then on its checksum when
// it has one, else on its modification time when it records one, and on what
// RecheckOriginal recorded of the file.
func (b *Builder) PatchDuplicateLocations(index *FileDeduplicationIndex) {
	if index == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	origByPath := b.originalsByPath()
	for i := range b.manifest.Files {
		f := &b.manifest.Files[i]
		if !f.IsDuplicate {
			continue
		}
		loc := index.FindFile(f.DuplicateOfHash)
		if loc == nil {
			continue
		}
		orig := origByPath[loc.Path]
		if orig == nil || orig.S3Key == "" {
			continue // original not found / not yet located; leave as-is
		}
		if index.storedChange(loc, orig) != "" {
			continue // #2309: its object holds other bytes
		}
		f.S3Key = orig.S3Key
		f.ChunkID = orig.ChunkID
		f.ShardID = orig.ShardID
		f.OriginalS3Key = orig.S3Key
		f.OriginalChunkID = orig.ChunkID
		f.OriginalShardID = orig.ShardID
		if f.ContentHash == "" {
			f.ContentHash = orig.ContentHash // #987: the same bytes, so the same MD5
		}
	}
}

// originalsByPath returns the builder's entries but duplicates, by path. The
// caller holds b.mu.
func (b *Builder) originalsByPath() map[string]*FileEntry {
	out := make(map[string]*FileEntry)
	for i := range b.manifest.Files {
		if f := &b.manifest.Files[i]; !f.IsDuplicate {
			out[f.Path] = f
		}
	}
	return out
}

// UnheldDuplicate is a duplicate whose original was stored as it was after it
// changed (#2309): no object holds the duplicate's bytes.
type UnheldDuplicate struct {
	// Path is the duplicate's path, and Original its original's.
	Path, Original string
	// Change says how the original changed after it was hashed.
	Change string
}

// UnheldDuplicates returns the duplicates (FileEntry.IsDuplicate) whose
// original the builder records as stored with other content than index
// hashed (#2309): another size, then another checksum when the entry has
// one, else another modification time, or a change RecheckOriginal found
// (PatchDuplicateLocations). The scan hashed the original, and recorded each
// later file of the same content as a duplicate of it, which isn't stored.
// A change to the original before it was read again to be stored was
// stored, so its object doesn't hold the duplicates' bytes, and a restore
// of one failed after the upload had succeeded. PatchDuplicateLocations
// doesn't point them at it; the caller leaves them out. Call it once the
// originals are stored.
func (b *Builder) UnheldDuplicates(index *FileDeduplicationIndex) []UnheldDuplicate {
	if index == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	origByPath := b.originalsByPath()
	var out []UnheldDuplicate
	for _, f := range b.manifest.Files {
		if !f.IsDuplicate {
			continue
		}
		loc := index.FindFile(f.DuplicateOfHash)
		if loc == nil {
			continue
		}
		orig := origByPath[loc.Path]
		if orig == nil || orig.S3Key == "" {
			continue
		}
		if change := index.storedChange(loc, orig); change != "" {
			out = append(out, UnheldDuplicate{Path: f.Path, Original: orig.Path, Change: change})
		}
	}
	return out
}

// UncheckedOriginals returns the index's locations of the originals of the
// builder's duplicates that it records as stored without a checksum, but
// otherwise as index hashed them (#2309 review). Their entries show the size
// and modification time they were stored with, which a writer can keep while
// it rewrites a file in place, so the caller checks each file again
// (FileDeduplicationIndex.RecheckOriginal) before UnheldDuplicates and
// PatchDuplicateLocations. Each is listed once.
func (b *Builder) UncheckedOriginals(index *FileDeduplicationIndex) []*FileLocation {
	if index == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	origByPath := b.originalsByPath()
	listed := make(map[*FileLocation]bool)
	var out []*FileLocation
	for _, f := range b.manifest.Files {
		if !f.IsDuplicate {
			continue
		}
		loc := index.FindFile(f.DuplicateOfHash)
		if loc == nil || listed[loc] {
			continue
		}
		orig := origByPath[loc.Path]
		if orig == nil || orig.S3Key == "" || orig.Checksum != "" || index.storedChange(loc, orig) != "" {
			continue
		}
		listed[loc] = true
		out = append(out, loc)
	}
	return out
}

// Finalize completes the manifest and returns it (thread-safe). It records the
// compression the chunks achieved (#1447): compression_ratio from their sizes,
// and compression_level from RecordChunkLevel.
func (b *Builder) Finalize() *Manifest {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.manifest.CompletedAt = time.Now()
	b.manifest.recordAchievedCompression(b.chunkLevels) // #1447
	return b.manifest
}

// Build returns the current manifest (without finalizing, thread-safe)
func (b *Builder) Build() *Manifest {
	b.mu.RLock()
	defer b.mu.RUnlock()

	return b.manifest
}

// ToJSON serializes the manifest to JSON.
//
// The files, chunks, and shards collections are always emitted as JSON arrays,
// never null: the published schema declares them required with type "array", and
// encoding/json renders a nil slice as null. A manifest with an empty section
// (e.g. an upload that produced no chunks) would otherwise be written in a shape
// the format's own schema rejects. Found by FuzzValidateAgainstSchema.
//
// #1504: the output lists each must-understand feature m uses in both
// format_features and required_features (see featuresInUse), so every writer
// records them, whichever path built or rewrote the manifest. m is not changed.
func (m *Manifest) ToJSON() ([]byte, error) {
	out := m.written()
	if out.Files == nil {
		out.Files = []FileEntry{}
	}
	if out.Chunks == nil {
		out.Chunks = []ChunkEntry{}
	}
	if out.Shards == nil {
		out.Shards = []ShardEntry{}
	}
	return json.MarshalIndent(&out, "", "  ")
}

// ToCompactJSON is ToJSON without the indent, for a store of the manifest
// that keeps it on disk, as the manifest cache does: it records the format
// features, as ToJSON does, so FromJSON reads it back, the format floor
// with them (#3166).
func (m *Manifest) ToCompactJSON() ([]byte, error) {
	out := m.written()
	return json.Marshal(&out)
}

// written is m as this build writes it: with the format features it uses,
// the format floor's marker among them, and the format version
// ManifestVersion, which the marker comes with (#3166), unless m records a
// later one. A version before it, or none, would be refused beside the
// marker (checkCurrentVersion).
func (m *Manifest) written() Manifest {
	out := *m
	out.FormatFeatures, out.RequiredFeatures = m.featuresInUse()
	if checkMajorVersion(out.Version) == nil && checkCurrentVersion(out.Version) != nil {
		out.Version = ManifestVersion
	}
	return out
}

// ToJSONCompressed serializes the manifest to gzip-compressed JSON
func (m *Manifest) ToJSONCompressed() ([]byte, error) {
	jsonData, err := m.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal JSON: %w", err)
	}
	return gzipBytes(jsonData)
}

// gzipBytes returns data gzip-compressed.
func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gzipWriter := gzip.NewWriter(&buf)
	if _, err := gzipWriter.Write(data); err != nil {
		return nil, fmt.Errorf("failed to compress JSON: %w", err)
	}
	if err := gzipWriter.Close(); err != nil {
		return nil, fmt.Errorf("failed to close gzip writer: %w", err)
	}
	return buf.Bytes(), nil
}

// LoadManifestFromFile reads a manifest from the local filesystem.
// Files ending in ".gz" are treated as gzip-compressed JSON; all other files
// are read as plain JSON.
func LoadManifestFromFile(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}
	if len(path) > 3 && path[len(path)-3:] == ".gz" {
		return FromJSONCompressed(data)
	}
	return FromJSON(data)
}

// FromJSON deserializes a manifest from JSON.
//
// #1849 review round 3: a newer major format version may change a field's
// type, and FromJSON decoded the manifest into this build's struct before it
// checked the version. Such a manifest failed as damaged, not as one that
// needs a newer cargoship (ErrNeedsNewerCargoship), and a refusal advised its
// removal. A manifest that doesn't decode is now judged by its format header
// alone first. One that decodes, as every manifest this build reads does,
// costs nothing more.
func FromJSON(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		if herr := checkFormatHeader(data); herr != nil {
			return nil, herr
		}
		return nil, fmt.Errorf("failed to unmarshal JSON: %w", err)
	}
	if err := checkFormat(m.Version, m.RequiredFeatures); err != nil {
		return nil, err
	}
	// CSH-SEC-003: reject a manifest whose entry counts exceed finite safety
	// limits before any downstream code allocates per-entry.
	if err := validateManifestCounts(len(m.Files)+len(m.UnstoredFiles), len(m.Chunks)); err != nil {
		return nil, err
	}
	if err := validateUnstoredFiles(m.UnstoredFiles); err != nil {
		return nil, err
	}
	return &m, nil
}

// validateUnstoredFiles rejects a manifest whose UnstoredFiles hold an entry
// no merged view keeps (unstoredRecord): one that names a stored object, or
// whose path is no path a restore could place (#2728 review round 8). The
// merge reads their paths for the rule for a rename only in case and for the
// root's reading (withUnstored), so they are checked before any of that.
func validateUnstoredFiles(files []FileEntry) error {
	for i := range files {
		if err := unstoredRecord(&files[i]); err != nil {
			return fmt.Errorf("manifest field unstored_files[%d].%w", i, err)
		}
	}
	return nil
}

// unstoredRecord says what makes f no entry a view records in UnstoredFiles,
// nil when it is one: it names no stored object (s3_key is empty), and its
// path, not empty and with no NUL, holds a name a restore would place, not
// only separators, "." and "..". The error starts with the field.
func unstoredRecord(f *FileEntry) error {
	if f.S3Key != "" {
		return fmt.Errorf("s3_key: an entry kept with no stored copy names the object %q", f.S3Key)
	}
	if f.Path == "" {
		return fmt.Errorf("path: empty")
	}
	if strings.IndexByte(f.Path, 0) >= 0 {
		return fmt.Errorf("path: %q holds a NUL byte", f.Path)
	}
	for seg := range strings.FieldsFuncSeq(f.Path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg != "." && seg != ".." {
			return nil
		}
	}
	return fmt.Errorf("path: %q names no file, only separators, \".\" and \"..\"", f.Path)
}

// formatHeader is the part of a manifest that says which format it is, each
// field kept raw, so a newer format that changes any other field, or the type
// of one of these, still decodes.
type formatHeader struct {
	Version          json.RawMessage `json:"version"`
	RequiredFeatures json.RawMessage `json:"required_features"`
}

// checkFormatHeader returns the refusal of a manifest that doesn't decode as
// this build's format, when its header shows why: the ErrNeedsNewerCargoship
// one when a newer cargoship wrote it, a newer major version, written as a
// string or a number, or a required feature this build doesn't know; and the
// format floor's (floor.ErrBelow, #3166) when it lacks FormatFeatureFloor, as
// a release before v0.58.0 wrote it. It returns nil when the header shows no
// such thing, or can't be read: the manifest is damaged.
func checkFormatHeader(data []byte) error {
	var h formatHeader
	if json.Unmarshal(data, &h) != nil {
		return nil
	}
	version := strings.TrimSpace(string(h.Version))
	var s string
	if json.Unmarshal(h.Version, &s) == nil {
		version = s
	}
	if err := checkMajorVersion(version); err != nil {
		return err
	}
	var features []string
	if len(h.RequiredFeatures) > 0 && json.Unmarshal(h.RequiredFeatures, &features) != nil {
		return nil
	}
	if err := checkRequiredFeatures(features); err != nil {
		return err
	}
	return checkFloor(features)
}

// checkFormat refuses a manifest this build doesn't read, by its format
// version and its required_features, before anything else of it is trusted.
// In order: a newer major version, or a required feature this build
// doesn't know (ErrNeedsNewerCargoship, #921, #1504), then no
// FormatFeatureFloor, as a release before v0.58.0 wrote it, and then a
// version before the current one beside it (checkCurrentVersion, #3166).
func checkFormat(version string, features []string) error {
	if err := checkMajorVersion(version); err != nil {
		return err
	}
	if err := checkRequiredFeatures(features); err != nil {
		return err
	}
	if err := checkFloor(features); err != nil {
		return err
	}
	return checkCurrentVersion(version)
}

// checkFloor returns the format floor's refusal (floor.ErrBelow, #3166) of
// a manifest whose required_features, features, lack FormatFeatureFloor: a
// release before v0.58.0 wrote it, and this build reads nothing such a
// release wrote. The signed binary of that release still does: the
// refusal's way on, a manifest's (floor.ManifestRefusal, #3166 review
// round 6).
func checkFloor(features []string) error {
	if slices.Contains(features, FormatFeatureFloor) {
		return nil
	}
	return floor.ManifestRefusal("manifest")
}

// checkCurrentVersion accepts, beside the format floor's marker, only the
// current format (#3166): ManifestVersion, or a later minor version of its
// major, which only adds what a reader may ignore, as before. Any other,
// none included, is damaged: every release that writes the marker writes
// ManifestVersion or later, so no reader is left that reads an older one.
func checkCurrentVersion(v string) error {
	if v == ManifestVersion {
		return nil
	}
	major, minor, ok := strings.Cut(v, ".")
	maj, merr := strconv.Atoi(major)
	mnr, nerr := strconv.Atoi(minor)
	if ok && merr == nil && nerr == nil && maj == supportedMajorVersion && mnr > currentMinorVersion {
		return nil
	}
	return fmt.Errorf("manifest records format version %s beside the format floor's marker %q, which only format %s "+
		"and later carry: it is damaged", shownVersion(v), FormatFeatureFloor, ManifestVersion)
}

// shownVersion is v, a format version a manifest records, as an error shows
// it: cut to maxFeatureNameBytes and quoted, as nothing authenticates it
// (#3166 review round 15: a later release's refusal showed it as it is, so
// a terminal acted on it).
func shownVersion(v string) string {
	if len(v) > maxFeatureNameBytes {
		v = v[:maxFeatureNameBytes] + "…"
	}
	return strconv.Quote(v)
}

// ErrNeedsNewerCargoship is returned, wrapped, for a manifest that requires a
// format feature this build doesn't know (#1504), or that is a newer major
// format version than it reads (#921, #1582). #3166 review round 10, rule G:
// the refusal is a later release's, floor.ErrNewer, as well (floor.Later).
var ErrNeedsNewerCargoship = errors.New("this archive needs a newer cargoship")

// knownFeature reports whether this build reads manifests that use the format
// feature name: the must-understand ones, FormatFeatureFloor included, and the
// ones a reader may ignore.
func knownFeature(name string) bool {
	return mustUnderstand(name) || name == FormatFeatureVersioning || name == FormatFeatureWriters
}

// mustUnderstand reports whether a reader that doesn't know the format feature
// name could misread a manifest that uses it, so a writer lists it in
// Manifest.RequiredFeatures (#1504). The others only add information.
func mustUnderstand(name string) bool {
	switch name {
	case FormatFeatureFrames, FormatFeatureDirect, FormatFeatureEncryptedManifest, FormatFeatureFloor:
		return true
	}
	return false
}

// Bounds on how much of an untrusted required_features list an error repeats.
const (
	maxListedFeatures   = 5
	maxFeatureNameBytes = 64
)

// checkRequiredFeatures refuses a manifest whose required_features names a
// feature this build doesn't know (#1504): a writer lists there what a reader
// must understand to read the manifest correctly, so reading on could misread
// it. Unknown names in format_features are ignored. A reader up to v0.50 checks
// neither, so the protection starts with the release that ships this.
func checkRequiredFeatures(names []string) error {
	var unknown []string
	seen := make(map[string]bool)
	for _, name := range names {
		if knownFeature(name) || seen[name] {
			continue
		}
		seen[name] = true
		unknown = append(unknown, name)
	}
	if len(unknown) == 0 {
		return nil
	}
	quoted := make([]string, 0, maxListedFeatures+1)
	for i, name := range unknown {
		if i == maxListedFeatures {
			quoted = append(quoted, fmt.Sprintf("and %d more", len(unknown)-i))
			break
		}
		if len(name) > maxFeatureNameBytes {
			name = name[:maxFeatureNameBytes] + "…"
		}
		quoted = append(quoted, strconv.Quote(name))
	}
	// #3166 review round 9: the way on through floor.WithWay, so a list of
	// such refusals states it once (floor.List). Round 10, rule G: a later
	// release's refusal, floor.ErrNewer, as well (floor.Later).
	return floor.Later(fmt.Errorf("%w: its manifest requires the format feature(s) %s, which this version doesn't "+
		"understand", ErrNeedsNewerCargoship, strings.Join(quoted, ", ")))
}

// featuresInUse returns the format_features and required_features ToJSON
// writes for m (#1504): the lists m carries, with each must-understand feature
// m uses added to both, read from m the way a reader reads it. Frames: a chunk
// carries a frame index. Direct: IsDirectUpload. Encrypted manifest:
// Encryption.ManifestEncrypted. The format floor's marker (FormatFeatureFloor,
// #3166): every manifest. Every required feature is a format feature too.
func (m *Manifest) featuresInUse() (format, required []string) {
	format = append([]string(nil), m.FormatFeatures...)
	required = append([]string(nil), m.RequiredFeatures...)
	inFormat := make(map[string]bool, len(format))
	for _, f := range format {
		inFormat[f] = true
	}
	inRequired := make(map[string]bool, len(required))
	for _, f := range required {
		inRequired[f] = true
	}
	add := func(f string, must bool) {
		if !inFormat[f] {
			inFormat[f] = true
			format = append(format, f)
		}
		if must && !inRequired[f] {
			inRequired[f] = true
			required = append(required, f)
		}
	}
	for _, f := range m.RequiredFeatures {
		add(f, false)
	}
	for _, f := range m.FormatFeatures {
		if mustUnderstand(f) {
			add(f, true)
		}
	}
	for i := range m.Chunks {
		if len(m.Chunks[i].Frames) > 0 {
			add(FormatFeatureFrames, true)
			break
		}
	}
	if m.IsDirectUpload() {
		add(FormatFeatureDirect, true)
	}
	if m.Encryption != nil && m.Encryption.ManifestEncrypted {
		add(FormatFeatureEncryptedManifest, true)
	}
	add(FormatFeatureFloor, true)
	return format, required
}

// supportedMajorVersion is the manifest format major version this build
// reads, and currentMinorVersion ManifestVersion's minor version.
const (
	supportedMajorVersion = 2
	currentMinorVersion   = 3
)

// checkMajorVersion refuses a manifest from a newer major format version
// (#921). Per the reader contract, a major bump is a breaking change, and
// reading one as 2.x would silently misread it. A version with no parseable
// major (absent in early manifests) is accepted as before.
func checkMajorVersion(v string) error {
	digits := strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexByte(digits, '.'); i >= 0 {
		digits = digits[:i]
	}
	major, err := strconv.Atoi(digits)
	if err != nil {
		return nil
	}
	if major > supportedMajorVersion {
		return floor.Later(fmt.Errorf("%w: manifest format version %s is newer than this cargoship reads (%d.x)",
			ErrNeedsNewerCargoship, shownVersion(v), supportedMajorVersion)) // #3166 review rounds 9, 10 and 15
	}
	return nil
}

// FromJSONCompressed deserializes a manifest from gzip-compressed JSON
func FromJSONCompressed(data []byte) (*Manifest, error) {
	gzipReader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer func() {
		if closeErr := gzipReader.Close(); closeErr != nil {
			// Log but don't fail on close error during read
			_ = closeErr
		}
	}()

	jsonData, err := readAllLimited(gzipReader, MaxManifestJSONBytes, "decompressed manifest")
	if err != nil {
		return nil, fmt.Errorf("failed to decompress JSON: %w", err)
	}

	return FromJSON(jsonData)
}

// parseManifestJSON deserializes manifest bytes that may or may not be
// gzip-compressed, dispatching on the gzip magic number (0x1f 0x8b). The
// encrypted-manifest write path encrypts the COMPRESSED manifest when
// compress=true, so the plaintext recovered after KMS decryption is itself
// gzip — feeding it straight to FromJSON produced "invalid character '\x1f'"
// and made every encrypted manifest unreadable (#474). Auto-detecting here keeps
// the reader correct regardless of whether the inner payload was compressed.
func parseManifestJSON(data []byte) (*Manifest, error) {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		return FromJSONCompressed(data)
	}
	return FromJSON(data)
}

// UploadToS3 uploads the manifest to S3 in plaintext. It refuses a manifest
// marked ManifestEncrypted (--encrypt-manifest): that one must go through
// UploadToS3WithEncryption, or not be written at all (#1001). opts change how
// it is stored (CreateOnly, #1436).
func (m *Manifest) UploadToS3(ctx context.Context, s3Client *s3.Client, compress bool, opts ...WriteOption) error {
	if m.Encryption != nil && m.Encryption.ManifestEncrypted {
		return fmt.Errorf("refusing to write manifest %s in plaintext: it is marked encrypted (--encrypt-manifest)", m.UploadID)
	}

	// #1035: refuse a manifest the readers would reject, before it is stored.
	const what = "manifest"
	if err := checkWriteCounts(what, m.UploadID, len(m.Files)+len(m.UnstoredFiles), len(m.Chunks)); err != nil {
		return err
	}
	data, err := m.ToJSON()
	if err != nil {
		return fmt.Errorf("failed to serialize manifest: %w", err)
	}
	if err := checkWriteJSON(what, m.UploadID, len(data)); err != nil {
		return err
	}
	key := UploadKey(m.Prefix, m.UploadID, ManifestFileName)
	var contentEncoding string
	if compress {
		if data, err = gzipBytes(data); err != nil {
			return fmt.Errorf("failed to serialize manifest: %w", err)
		}
		key = UploadKey(m.Prefix, m.UploadID, ManifestFileNameGZ)
		contentEncoding = "gzip"
	}
	if err := checkWriteObject(what, m.UploadID, len(data)); err != nil {
		return err
	}

	// Upload to S3
	input := &s3.PutObjectInput{
		Bucket:      aws.String(m.Bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(data),
		ContentType: aws.String("application/json"),
	}

	if contentEncoding != "" {
		input.ContentEncoding = aws.String(contentEncoding)
	}
	m.applyManifestSSE(input)

	if err := putManifestObject(ctx, s3Client, input, data, manifestReadOrder(m.Prefix, m.UploadID), opts); err != nil {
		return fmt.Errorf("failed to upload manifest to S3: %w", err)
	}

	return nil
}

// ErrNotThisManifest is the error UploadObjectToS3 returns, wrapped, when
// the object it would store isn't the manifest's own: nothing is sent then.
var ErrNotThisManifest = errors.New("the object isn't this manifest")

// UploadObjectToS3 stores the object at key in bucket, m's compressed
// manifest as a write stored it, such as a backup of it, where
// UploadToS3(ctx, s3Client, true, opts...) stores m, and as it does, but
// byte for byte, not m encoded again (#2062). The write goes to bucket, where
// the object is read, at m's normalized gz key (UploadKey(m.Prefix,
// m.UploadID, ManifestFileNameGZ)), with opts. That may not be the bucket m
// records: a manifest of an upload copied or replicated from another bucket
// records that one, and its copy is stored here, as it was (#2096 review,
// L1); UploadToS3 writes to m.Bucket. The object stored is then of
// that one's size, and of its ETag where S3's ETag is the MD5, as it isn't
// under SSE-KMS. This release's encoding of m can be another size: of a
// manifest a later release stored, with a field this one doesn't know, or
// one an earlier release stored, once a field it didn't encode is added.
// Prune's undo of a compaction stores the compaction's backup so, since a
// writer that can't read its manifests tells a copy of the backup from a
// compaction by its size (#2057).
//
// It sends nothing when it fails before the write: when the read of the
// object fails, and when it refuses. It refuses an object that isn't gzip
// whose JSON is m as this release encodes it (ErrNotThisManifest), and an m
// marked ManifestEncrypted, as UploadToS3 does. A write recorded with
// RecordSent is then left as it was, so a caller can tell that nothing was
// sent.
func (m *Manifest) UploadObjectToS3(ctx context.Context, s3Client *s3.Client, bucket, key string, opts ...WriteOption) error {
	if m.Encryption != nil && m.Encryption.ManifestEncrypted {
		return fmt.Errorf("refusing to write manifest %s in plaintext: it is marked encrypted (--encrypt-manifest)", m.UploadID)
	}
	body, _, err := downloadS3ObjectETag(ctx, s3Client, bucket, key)
	if err != nil {
		return fmt.Errorf("read s3://%s/%s, to store as the manifest of %s: %w", bucket, key, m.UploadID, err)
	}
	want, err := m.ToJSON()
	if err != nil {
		return fmt.Errorf("failed to serialize manifest: %w", err)
	}
	got, err := FromJSONCompressed(body)
	if err != nil {
		return fmt.Errorf("%w: s3://%s/%s: %w", ErrNotThisManifest, bucket, key, err)
	}
	have, err := got.ToJSON()
	if err != nil {
		return fmt.Errorf("%w: s3://%s/%s: %w", ErrNotThisManifest, bucket, key, err)
	}
	if !bytes.Equal(have, want) {
		return fmt.Errorf("%w: s3://%s/%s holds another manifest of %s", ErrNotThisManifest, bucket, key, m.UploadID)
	}
	const what = "manifest"
	if err := checkWriteCounts(what, m.UploadID, len(m.Files)+len(m.UnstoredFiles), len(m.Chunks)); err != nil {
		return err
	}
	if err := checkWriteJSON(what, m.UploadID, len(want)); err != nil {
		return err
	}
	if err := checkWriteObject(what, m.UploadID, len(body)); err != nil {
		return err
	}
	input := &s3.PutObjectInput{
		Bucket:          aws.String(bucket),
		Key:             aws.String(UploadKey(m.Prefix, m.UploadID, ManifestFileNameGZ)),
		Body:            bytes.NewReader(body),
		ContentType:     aws.String("application/json"),
		ContentEncoding: aws.String("gzip"),
	}
	m.applyManifestSSE(input)
	if err := putManifestObject(ctx, s3Client, input, body, manifestReadOrder(m.Prefix, m.UploadID), opts); err != nil {
		return fmt.Errorf("failed to upload manifest to S3: %w", err)
	}
	return nil
}

// applyManifestSSE stores a manifest object with SSE-KMS under the upload's
// data key (--kms-key-id) when it has one (#1016). The manifest holds every
// path, size and checksum; without this it sat under the bucket default (often
// SSE-S3) while the data used the customer key. An upload without a data key
// keeps the bucket default.
func (m *Manifest) applyManifestSSE(input *s3.PutObjectInput) {
	if m.Encryption == nil || m.Encryption.DataKMSKeyID == "" {
		return
	}
	input.ServerSideEncryption = types.ServerSideEncryptionAwsKms
	input.SSEKMSKeyId = aws.String(m.Encryption.DataKMSKeyID)
}

// UploadToS3WithEncryption uploads the manifest to S3 with optional KMS encryption (Issue #163)
func (m *Manifest) UploadToS3WithEncryption(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, compress bool, opts ...WriteOption) error {
	// Check if manifest encryption is enabled
	if m.Encryption == nil || !m.Encryption.ManifestEncrypted {
		// No encryption - use regular upload
		return m.UploadToS3(ctx, s3Client, compress, opts...)
	}
	// #1001: an encrypted manifest with no key used to fall through to the
	// plaintext upload. Encrypt or fail.
	if m.Encryption.ManifestKMSKeyID == "" {
		return fmt.Errorf("refusing to write manifest %s in plaintext: it is marked encrypted but has no manifest KMS key", m.UploadID)
	}
	if kmsClient == nil {
		return fmt.Errorf("refusing to write manifest %s in plaintext: it is marked encrypted but no KMS client was given", m.UploadID)
	}

	// Serialize manifest to JSON. #1035: refuse one the readers would reject.
	const what = "encrypted manifest"
	if err := checkWriteCounts(what, m.UploadID, len(m.Files)+len(m.UnstoredFiles), len(m.Chunks)); err != nil {
		return err
	}
	manifestJSON, err := m.ToJSON()
	if err != nil {
		return fmt.Errorf("failed to serialize manifest: %w", err)
	}
	if err := checkWriteJSON(what, m.UploadID, len(manifestJSON)); err != nil {
		return err
	}
	if compress {
		if manifestJSON, err = gzipBytes(manifestJSON); err != nil {
			return fmt.Errorf("failed to serialize manifest: %w", err)
		}
	}

	// Encrypt the manifest using KMS envelope encryption, bound to this upload's
	// identity so it can't be substituted with another upload's manifest
	// (CSH-SEC-004).
	encryptor := encryption.NewKMSEncryptor(kmsClient, m.Encryption.ManifestKMSKeyID)
	encrypted, err := encryptor.EncryptManifest(ctx, manifestJSON, encryption.ManifestIdentity{UploadID: m.UploadID})
	if err != nil {
		return fmt.Errorf("failed to encrypt manifest: %w", err)
	}

	// Store encryption metadata in manifest
	m.Encryption.Algorithm = encrypted.Algorithm
	m.Encryption.EncryptedDEK = encrypted.EncryptedDEK

	// Serialize the encrypted manifest wrapper
	encryptedJSON, err := json.MarshalIndent(encrypted, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal encrypted manifest: %w", err)
	}
	if err := checkWriteJSON(what, m.UploadID, len(encryptedJSON)); err != nil {
		return err
	}

	// Determine S3 key for encrypted manifest
	key := UploadKey(m.Prefix, m.UploadID, EncryptedManifestFileName)
	if compress {
		key = UploadKey(m.Prefix, m.UploadID, EncryptedManifestFileNameGZ)
		if encryptedJSON, err = gzipBytes(encryptedJSON); err != nil {
			return fmt.Errorf("failed to compress encrypted manifest: %w", err)
		}
	}
	if err := checkWriteObject(what, m.UploadID, len(encryptedJSON)); err != nil {
		return err
	}

	// Upload encrypted manifest to S3
	input := &s3.PutObjectInput{
		Bucket:      aws.String(m.Bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(encryptedJSON),
		ContentType: aws.String("application/json"),
	}

	if compress {
		input.ContentEncoding = aws.String("gzip")
	}
	m.applyManifestSSE(input)

	if err := putManifestObject(ctx, s3Client, input, encryptedJSON, manifestReadOrder(m.Prefix, m.UploadID), opts); err != nil {
		return fmt.Errorf("failed to upload encrypted manifest to S3: %w", err)
	}

	return nil
}

// DownloadFromS3 downloads a manifest from S3
//
// #919: a compressed manifest that exists but can't be read (corrupt, a 403,
// throttling) is an error. It used to fall through to the uncompressed name and
// report NoSuchKey, so a damaged manifest looked absent, and the delete chain
// guard skipped it as if the version didn't exist.
//
// #1012: the manifest is looked up at the normalized prefix first, then where a
// writer before #1012 put it ("/uploads/…" at a bucket root, "<p>//uploads/…"
// for a prefix typed with a trailing slash). Compressed before uncompressed at
// each location.
//
// #1426: a manifest that records another upload ID than uploadID is refused
// with an *UploadIDMismatchError; see DownloadFromS3WithOptions.
func DownloadFromS3(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string) (*Manifest, error) {
	m, key, err := downloadPlaintextManifest(ctx, s3Client, bucket, prefix, uploadID)
	if err != nil {
		return nil, err
	}
	if err := checkUploadID(m, uploadID, "s3://"+bucket+"/"+key); err != nil {
		return nil, err
	}
	markMoved(ctx, s3Client, bucket, prefix, m)
	return m, nil
}

// downloadPlaintextManifest is DownloadFromS3, also returning the key it read.
func downloadPlaintextManifest(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string) (*Manifest, string, error) {
	m, key, _, _, err := downloadPlaintextManifestETag(ctx, s3Client, bucket, prefix, uploadID)
	return m, key, err
}

// downloadPlaintextManifestETag is downloadPlaintextManifest, also returning
// the ETag of the object it read (#1791).
func downloadPlaintextManifestETag(ctx context.Context, s3Client *s3.Client, bucket, prefix,
	uploadID string) (*Manifest, string, string, time.Time, error) {
	return downloadPlaintextManifestAt(ctx, s3Client, bucket, UploadsPrefixes(prefix), uploadID)
}

// downloadPlaintextManifestAt is downloadPlaintextManifestETag at the uploads
// prefixes bases, in turn. It returns the manifest, the key it was read
// from, that object's ETag, and when S3 stored it (#2397).
func downloadPlaintextManifestAt(ctx context.Context, s3Client *s3.Client, bucket string, bases []string,
	uploadID string) (*Manifest, string, string, time.Time, error) {
	var notFound error
	for _, base := range bases {
		for _, name := range []string{ManifestFileNameGZ, ManifestFileName} {
			key := base + uploadID + "/" + name
			data, etag, stored, err := downloadS3ObjectStored(ctx, s3Client, bucket, key)
			if err != nil {
				if !isNotFound(err) {
					return nil, "", "", time.Time{}, fmt.Errorf("download manifest s3://%s/%s: %w", bucket, key, err)
				}
				if notFound == nil {
					notFound = fmt.Errorf("failed to download manifest from S3: %w", err)
				}
				continue
			}
			if name == ManifestFileName {
				manifest, err := FromJSON(data)
				return manifest, key, etag, stored, err
			}
			manifest, err := FromJSONCompressed(data)
			if err != nil {
				return nil, "", "", time.Time{}, fmt.Errorf("manifest s3://%s/%s exists but could not be parsed: %w", bucket, key, err)
			}
			return manifest, key, etag, stored, nil
		}
	}
	return nil, "", "", time.Time{}, notFound
}

// DownloadFromS3WithDecryption downloads a manifest from S3 with optional KMS decryption (Issue #163)
//
// #912: when an encrypted manifest exists but can't be read (a KMS error, a
// key policy, a corrupt object), that error is returned. It used to be
// swallowed, and the fallback to the plaintext name reported NoSuchKey, so the
// user saw "manifest missing" for an archive that is intact, which invites
// deleting it. The plaintext manifest is tried only when no encrypted one exists,
// and is refused when it claims to be encrypted (#1039, see DownloadFromS3WithSource).
func DownloadFromS3WithDecryption(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix, uploadID string) (*Manifest, error) {
	m, _, err := DownloadFromS3WithSource(ctx, s3Client, kmsClient, bucket, prefix, uploadID)
	return m, err
}

// DownloadFromS3WithSource is DownloadFromS3WithDecryption, also reporting
// which manifest object it read and in which form (#1039).
//
// #1039: with no encrypted manifest present it falls back to the plaintext one,
// which nothing authenticates. A plaintext manifest that records manifest
// encryption is refused with ErrManifestDowngrade: cargoship never writes one
// (#1001), so it means the encrypted manifest was deleted and a plaintext one
// planted in its place.
//
// #1426: a manifest that records another upload ID than uploadID is refused
// with an *UploadIDMismatchError; see DownloadFromS3WithOptions.
func DownloadFromS3WithSource(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix, uploadID string) (*Manifest, ManifestSource, error) {
	return DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, uploadID, DownloadOptions{})
}

// DownloadFromS3WithOptions is DownloadFromS3WithSource with opts.
//
// #1426: the manifest must record uploadID, the upload it is read as. One that
// records another is a copy or a move of that upload, and its keys name that
// upload's objects, so it is refused with an *UploadIDMismatchError. With
// opts.AllowRelocated it is re-rooted at uploadID instead (RelocateUploadID),
// and ManifestSource.RelocatedFrom names the upload ID it records. With
// opts.ETag, ManifestSource.ETag is the ETag of the object read (#1791).
func DownloadFromS3WithOptions(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix, uploadID string,
	opts DownloadOptions) (*Manifest, ManifestSource, error) {
	m, src, err := downloadManifestWithSource(ctx, s3Client, kmsClient, bucket, UploadsPrefixes(prefix), uploadID)
	if err != nil && opts.RootedLocation && isNotFound(err) {
		m, src, err = downloadRootedManifest(ctx, s3Client, kmsClient, bucket, prefix, uploadID, err)
	}
	if err != nil {
		return nil, src, err
	}
	if !opts.ETag {
		src.ETag = ""
	}
	if err := checkUploadID(m, uploadID, "s3://"+src.Bucket+"/"+src.Key); err != nil {
		if !opts.AllowRelocated {
			return nil, src, err
		}
		src.RelocatedFrom = m.UploadID
		RelocateUploadID(m, uploadID)
	}
	markMoved(ctx, s3Client, bucket, prefix, m)
	return m, src, nil
}

// downloadRootedManifest reads upload uploadID's final manifest under
// rootedUploadsPrefixes(prefix), for a read that found none at the current or
// the legacy location: notFound says so. A release before v0.44.0 stored an
// upload to s3://b//p under "/p/uploads/" (#2132), and its sync one to
// s3://b//p/ under "/p//uploads/" (#2545), and they are read in that order.
// It is notFound again when there is none there either, and when S3 refuses
// a read, as it refuses one of a key outside the caller's policy or of a
// missing key without s3:ListBucket; the refusals are named in it
// (*RootedReadRefusedError).
//
// #2529 review, I1: that release stored there a manifest that records "/p",
// and its sync, under "/p//uploads/", one that records "/p/"
// (RootedPrefixStoredUnder). One that records another prefix was moved or
// written there by hand, and is refused: the judgment of a version held
// rooted (HeldRootedAt) looks only at the prefix recorded, so a writer built
// on it, and a restore read it, with no word of where it was read.
//
// #2545: a manifest under "/p//uploads/" is read only when there is none
// under "/p/uploads/" and S3 refused no read there: one there is the one
// read, as a read takes the first location that holds one, and a refusal
// leaves that unknown. Each refused location is read, so the refusal names
// every one.
func downloadRootedManifest(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix, uploadID string,
	notFound error) (*Manifest, ManifestSource, error) {
	var refused *RootedReadRefusedError
	for _, base := range rootedUploadsPrefixes(prefix) {
		m, src, err := downloadManifestWithSource(ctx, s3Client, kmsClient, bucket, []string{base}, uploadID)
		want := RootedPrefixStoredUnder(base)
		switch {
		case err == nil && refused != nil:
			continue // the refused location is read first
		case err == nil && m.Prefix != want:
			src.Rooted = true
			return nil, src, fmt.Errorf("the manifest of upload %s at s3://%s/%s records the prefix %q, which no "+
				"release stored there: a release before v0.44.0 stored one that records %q, so it was moved or "+
				"written there by hand, and isn't read. If it is genuine, move it back to the prefix it records",
				uploadID, src.Bucket, src.Key, m.Prefix, want)
		case err == nil:
			src.Rooted = true
			return m, src, nil
		case isNotFound(err):
		case isAccessDenied(err):
			if refused == nil {
				refused = &RootedReadRefusedError{NotFound: notFound, Bucket: bucket, Prefix: prefix, UploadID: uploadID,
					Err: err}
			}
			refused.Bases = append(refused.Bases, base)
		default:
			return nil, ManifestSource{}, err
		}
	}
	if refused != nil {
		return nil, ManifestSource{}, refused
	}
	return nil, ManifestSource{}, notFound
}

// downloadManifestWithSource is DownloadFromS3WithSource without the upload
// ID check, at the uploads prefixes bases, in turn: an encrypted manifest at
// each, then a plaintext one at each.
func downloadManifestWithSource(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, bucket string, bases []string,
	uploadID string) (*Manifest, ManifestSource, error) {
	// CSH-SEC-004: the identity a bound manifest must decrypt under is derived
	// from the upload we are fetching, not from the ciphertext — so a manifest
	// swapped in from another upload fails to decrypt.
	expected := encryption.ManifestIdentity{UploadID: uploadID}

	// #1012: the normalized location first, then the legacy one (see DownloadFromS3).
	for _, base := range bases {
		for _, name := range []string{EncryptedManifestFileNameGZ, EncryptedManifestFileName} {
			key := base + uploadID + "/" + name
			data, etag, stored, err := downloadS3ObjectStored(ctx, s3Client, bucket, key)
			if err != nil {
				if isNotFound(err) {
					continue
				}
				err = fmt.Errorf("download encrypted manifest s3://%s/%s: %w", bucket, key, err)
				// #1937: S3 denies the GET of an SSE-KMS object to a caller
				// without kms:Decrypt on its key. With s3:ListBucket, which
				// listing the upload took, a denial means the object exists.
				// A throttle or a 5xx says nothing of it.
				if isAccessDenied(err) {
					err = encryptedManifestError{err}
				}
				return nil, ManifestSource{}, err
			}
			m, keyID, err := openEncryptedManifest(ctx, kmsClient, data, strings.HasSuffix(name, ".gz"), expected)
			if floor.Refused(err) {
				// #3166: decrypted, or refused before, as the format floor
				// refuses it: the key and the access to it are not at fault.
				// Round 10, rule G: a later release's format feature or
				// major version too (floor.Later), which got this KMS advice.
				return nil, ManifestSource{}, fmt.Errorf("encrypted manifest s3://%s/%s: %w", bucket, key, err)
			}
			if err != nil {
				err = fmt.Errorf("encrypted manifest s3://%s/%s exists but could not be read (the archive is not "+
					"missing; check the KMS key and your access to it): %w", bucket, key, err)
				// #1937 review: only KMS denying the Decrypt of its data key
				// is a missing permission. A throttle, a KMS or network
				// failure, and above all an InvalidCiphertextException, as a
				// manifest substituted from another upload gets from the
				// identity binding (CSH-SEC-004), stay unmarked.
				if isKMSAccessDenied(err) {
					err = encryptedManifestError{err}
				}
				return nil, ManifestSource{}, err
			}
			return m, ManifestSource{Bucket: bucket, Key: key, Encrypted: true, KeyID: keyID, ETag: etag, Stored: stored}, nil
		}
	}

	// No encrypted manifest: fall back to the regular (non-encrypted) one.
	m, key, etag, stored, err := downloadPlaintextManifestAt(ctx, s3Client, bucket, bases, uploadID)
	if err != nil {
		return nil, ManifestSource{}, err
	}
	if claim := manifestEncryptionClaim(m); claim != "" {
		return nil, ManifestSource{}, fmt.Errorf("%w: s3://%s/%s is plaintext but records %s, and upload %s has no encrypted manifest. "+
			"cargoship never writes that, so the encrypted manifest may have been deleted and this one planted; it is not trusted",
			ErrManifestDowngrade, bucket, key, claim, uploadID)
	}
	return m, ManifestSource{Bucket: bucket, Key: key, ETag: etag, Stored: stored}, nil
}

// DecryptManifestObject decrypts data, an encrypted final manifest object
// as stored (EncryptedManifestFileName, or EncryptedManifestFileNameGZ when
// gzipped), with kmsClient, bound to uploadID (CSH-SEC-004): one sealed for
// another upload fails to decrypt. It reads one found by its key, as a
// scuttle finds one in a rooted root that no read by prefix and upload ID
// looks in (#2780).
func DecryptManifestObject(ctx context.Context, kmsClient encryption.KMSClient, data []byte, gzipped bool,
	uploadID string) (*Manifest, error) {
	m, _, err := openEncryptedManifest(ctx, kmsClient, data, gzipped, encryption.ManifestIdentity{UploadID: uploadID})
	return m, err
}

// openEncryptedManifest decodes and decrypts an encrypted manifest object,
// and returns the KMS key that unwrapped its data key, as KMS reported it
// (encryption.DecryptManifestWithKey, #2300): the key its envelope
// authenticates it under, never the one the envelope names.
func openEncryptedManifest(ctx context.Context, kmsClient encryption.KMSClient, data []byte, gzipped bool,
	expected encryption.ManifestIdentity) (*Manifest, string, error) {
	if kmsClient == nil {
		return nil, "", fmt.Errorf("a KMS client is required to decrypt it")
	}
	if gzipped {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, "", fmt.Errorf("decompress: %w", err)
		}
		defer func() { _ = zr.Close() }()
		if data, err = readAllLimited(zr, MaxManifestJSONBytes, "decompressed encrypted manifest"); err != nil {
			return nil, "", err
		}
	}
	var sealed encryption.EncryptedManifest
	if err := json.Unmarshal(data, &sealed); err != nil {
		return nil, "", fmt.Errorf("parse: %w", err)
	}
	plain, keyID, err := encryption.DecryptManifestBytesWithKey(ctx, kmsClient, &sealed, expected)
	if err != nil {
		return nil, "", err
	}
	m, err := parseManifestJSON(plain)
	if err != nil {
		return nil, "", err
	}
	return m, keyID, nil
}

// DownloadPartialManifestFromS3 downloads a partial manifest from S3 (Issue #157: Resume capability)
//
// #1012: the normalized location first, then the legacy one, which is where the
// pipeline still writes a bucket-root partial.
func DownloadPartialManifestFromS3(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string) (*Manifest, error) {
	data, err := downloadUploadObject(ctx, s3Client, bucket, prefix, uploadID, PartialManifestFileNameGZ)
	if err != nil {
		return nil, fmt.Errorf("failed to download partial manifest from S3: %w", err)
	}

	m, err := parsePartialCompressed(data)
	if err != nil {
		return nil, err
	}
	markMoved(ctx, s3Client, bucket, prefix, m)
	return m, nil
}

// downloadUploadObject reads object name of upload uploadID, trying each of its
// candidate keys in turn (uploadKeyCandidates). Only not-found moves on to the
// next key; the last not-found is returned when none exists.
func downloadUploadObject(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID, name string) ([]byte, error) {
	var err error
	for _, key := range uploadKeyCandidates(prefix, uploadID, name) {
		var data []byte
		if data, err = downloadS3Object(ctx, s3Client, bucket, key); err == nil || !isNotFound(err) {
			return data, err
		}
	}
	return nil, err
}

// downloadS3Object downloads an object from S3
func downloadS3Object(ctx context.Context, s3Client *s3.Client, bucket, key string) ([]byte, error) {
	data, _, err := downloadS3ObjectETag(ctx, s3Client, bucket, key)
	return data, err
}

// downloadS3ObjectETag is downloadS3Object, also returning the object's ETag
// (#1791).
func downloadS3ObjectETag(ctx context.Context, s3Client *s3.Client, bucket, key string) ([]byte, string, error) {
	data, etag, _, err := downloadS3ObjectStored(ctx, s3Client, bucket, key)
	return data, etag, err
}

// downloadS3ObjectStored is downloadS3ObjectETag, also returning when S3 says
// the object was stored, which its writer doesn't choose (#2364).
func downloadS3ObjectStored(ctx context.Context, s3Client *s3.Client, bucket, key string) ([]byte, string, time.Time, error) {
	result, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, "", time.Time{}, err
	}
	defer func() {
		if closeErr := result.Body.Close(); closeErr != nil {
			// Log but don't fail on close error
			_ = closeErr
		}
	}()

	// CSH-SEC-003: bound the manifest object read; validate S3's reported size
	// up front, then cap the read itself in case ContentLength is unset or lies.
	if err := checkContentLength(result.ContentLength, MaxManifestObjectBytes, "manifest object "+key); err != nil {
		return nil, "", time.Time{}, err
	}
	data, err := readAllLimited(result.Body, MaxManifestObjectBytes, "manifest object "+key)
	return data, aws.ToString(result.ETag), aws.ToTime(result.LastModified), err
}

// ParseS3URL parses an S3 URL into bucket and prefix
// Supports formats: s3://bucket/prefix, s3://bucket
func ParseS3URL(s3URL string) (bucket, prefix string, err error) {
	if len(s3URL) < 5 || s3URL[:5] != "s3://" {
		return "", "", fmt.Errorf("invalid S3 URL format: must start with s3://")
	}

	path := s3URL[5:] // Remove "s3://"

	// Find first slash to separate bucket from prefix
	slashIdx := -1
	for i, c := range path {
		if c == '/' {
			slashIdx = i
			break
		}
	}

	if slashIdx == -1 {
		// No prefix, just bucket
		return path, "", nil
	}

	bucket = path[:slashIdx]
	prefix = path[slashIdx+1:]

	// #1118: without surrounding slashes (see NormalizePrefix).
	return bucket, NormalizePrefix(prefix), nil
}

// RecomputeShardStats recounts each shard's statistics from m's own entries
// (EntryOwners): its files (not counting duplicates, whose bytes are another
// file's) and their sizes, by FileEntry.ShardID, and its chunks, their keys
// and their compressed sizes, by ChunkEntry.ShardID. A balance moves entries
// between shards (pipeline.RebalanceShards), and a repair of what an old one
// moved moves them back (RepairRebalancedFiles, #1940).
//
// #2659: the entries of another upload, which a manifest dataset prune
// compacted lists for each version it merged, are in that upload's shards,
// so they count in none of m's. They were counted by their shard IDs, in the
// shards of m with the same IDs, and not at all past m's shard count. A
// compaction copies its newest version's statistics (MergeChain), which
// count that version's own files, as these do. An entry whose upload can't
// be told from its key, or that was never stored (EntryOwners.Owner), isn't
// counted as m's own either (the review of #2665).
//
// The review of #2665, round 2: on every path that stores them, a shard's
// statistics are what the upload recorded as it stored each chunk
// (Builder.UpdateShardStats): the files and chunks m's own upload stored in
// the shard. A file a failed run of a release before v0.42.0 listed with no
// key (#902) was never stored, so its upload counted it in no shard, and a
// recount doesn't either; one by a release before v0.55.0 counted it in the
// shard its entry records. A balance refuses a manifest with an entry whose
// upload can't be told (UnattributedEntries), whose object this counts in no
// shard, and a repair of one keeps the statistics it records instead.
func (m *Manifest) RecomputeShardStats() {
	m.recomputeShardStats(NewEntryOwners(m))
}

// recomputeShardStats is RecomputeShardStats, each entry's owner told by
// owners: a repair judges whose each entry is as the manifest was read,
// before it points any at another chunk (RepairRebalancedFiles).
func (m *Manifest) recomputeShardStats(owners *EntryOwners) {
	ownFile := make([]bool, len(m.Files))
	for i := range m.Files {
		ownFile[i] = owners.Own(m.Files[i].S3Key)
	}
	ownChunk := make([]bool, len(m.Chunks))
	for i := range m.Chunks {
		ownChunk[i] = owners.Own(m.Chunks[i].S3Key)
	}
	for i := range m.Shards {
		s := &m.Shards[i]
		s.FileCount, s.UncompressedSize, s.CompressedSize, s.ChunkCount = 0, 0, 0, 0
		for j, f := range m.Files {
			if f.ShardID == s.ID && !f.IsDuplicate && ownFile[j] {
				s.FileCount++
				s.UncompressedSize += f.Size
			}
		}
		seen := map[string]bool{}
		keys := make([]string, 0, len(s.ChunkKeys))
		for j, c := range m.Chunks {
			if c.ShardID != s.ID || !ownChunk[j] {
				continue
			}
			s.ChunkCount++
			s.CompressedSize += c.CompressedSize
			if !seen[c.S3Key] {
				seen[c.S3Key] = true
				keys = append(keys, c.S3Key)
			}
		}
		s.ChunkKeys = keys
	}
}
