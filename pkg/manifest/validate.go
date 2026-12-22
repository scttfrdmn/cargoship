package manifest

import (
	"fmt"
	"sort"
	"strings"
)

// ValidationError represents a manifest validation error
type ValidationError struct {
	Field    string // Field that failed validation
	Expected string // Expected value or condition
	Actual   string // Actual value found
	Severity string // "error" or "warning"
	Message  string // Human-readable error message
}

// Error implements the error interface
func (e *ValidationError) Error() string {
	return fmt.Sprintf("[%s] %s: %s", e.Severity, e.Field, e.Message)
}

// ValidationResult contains the results of manifest validation
type ValidationResult struct {
	Valid    bool               // Overall validation status
	Errors   []*ValidationError // Critical errors
	Warnings []*ValidationError // Non-critical warnings
	Checks   map[string]bool    // Individual check results
}

// AddError adds a validation error
func (vr *ValidationResult) AddError(field, expected, actual, message string) {
	vr.Errors = append(vr.Errors, &ValidationError{
		Field:    field,
		Expected: expected,
		Actual:   actual,
		Severity: "error",
		Message:  message,
	})
	vr.Valid = false
}

// AddWarning adds a validation warning
func (vr *ValidationResult) AddWarning(field, expected, actual, message string) {
	vr.Warnings = append(vr.Warnings, &ValidationError{
		Field:    field,
		Expected: expected,
		Actual:   actual,
		Severity: "warning",
		Message:  message,
	})
}

// HasErrors returns true if there are any validation errors
func (vr *ValidationResult) HasErrors() bool {
	return len(vr.Errors) > 0
}

// HasWarnings returns true if there are any validation warnings
func (vr *ValidationResult) HasWarnings() bool {
	return len(vr.Warnings) > 0
}

// Summary returns a human-readable validation summary
func (vr *ValidationResult) Summary() string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "Validation: %s\n", map[bool]string{true: "PASS", false: "FAIL"}[vr.Valid])
	fmt.Fprintf(&sb, "Errors: %d, Warnings: %d\n", len(vr.Errors), len(vr.Warnings))

	if len(vr.Errors) > 0 {
		sb.WriteString("\nErrors:\n")
		for _, err := range vr.Errors {
			fmt.Fprintf(&sb, "  • %s\n", err.Message)
		}
	}

	if len(vr.Warnings) > 0 {
		sb.WriteString("\nWarnings:\n")
		for _, warn := range vr.Warnings {
			fmt.Fprintf(&sb, "  • %s\n", warn.Message)
		}
	}

	return sb.String()
}

// Validator provides manifest validation functionality (Issue #91)
type Validator struct {
	manifest *Manifest

	// owners tells, for entryOwner, which upload wrote each entry's object.
	owners *EntryOwners
}

// NewValidator creates a new manifest validator
func NewValidator(m *Manifest) *Validator {
	return &Validator{manifest: m}
}

// Validate performs comprehensive manifest validation
func (v *Validator) Validate() *ValidationResult {
	result := &ValidationResult{
		Valid:  true,
		Checks: make(map[string]bool),
	}

	// Run all validation checks
	v.validateVersion(result)
	v.validateMetadata(result)
	v.validateShardConsistency(result)
	v.validateChunkConsistency(result)
	v.validateFileConsistency(result)
	v.validateChecksums(result)

	return result
}

// validateVersion verifies the manifest version (Issue #91 - criterion 1)
func (v *Validator) validateVersion(result *ValidationResult) {
	if v.manifest.Version == "" {
		result.AddError("version", ManifestVersion, "", "Manifest version is missing")
		result.Checks["version"] = false
		return
	}

	if v.manifest.Version != ManifestVersion {
		result.AddWarning("version", ManifestVersion, v.manifest.Version,
			fmt.Sprintf("Manifest version mismatch (expected %s, got %s)", ManifestVersion, v.manifest.Version))
		result.Checks["version"] = true // Warning, not error
		return
	}

	result.Checks["version"] = true
}

// validateMetadata validates essential manifest metadata (Issue #91)
func (v *Validator) validateMetadata(result *ValidationResult) {
	valid := true

	// Validate UploadID
	if v.manifest.UploadID == "" {
		result.AddError("upload_id", "non-empty", "", "Upload ID is missing")
		valid = false
	}

	// Validate timestamps
	if v.manifest.CreatedAt.IsZero() {
		result.AddError("created_at", "valid timestamp", "zero", "Created timestamp is missing")
		valid = false
	}

	// Validate S3 location
	if v.manifest.Bucket == "" {
		result.AddError("bucket", "non-empty", "", "S3 bucket is missing")
		valid = false
	}

	if v.manifest.Region == "" {
		result.AddError("region", "non-empty", "", "AWS region is missing")
		valid = false
	}

	result.Checks["metadata"] = valid
}

// validateShardConsistency validates shard data consistency (Issue #91 - criterion 2)
func (v *Validator) validateShardConsistency(result *ValidationResult) {
	valid := true

	// Check if shard count matches declared count
	if len(v.manifest.Shards) != v.manifest.ShardCount {
		result.AddError("shard_count",
			fmt.Sprintf("%d shards", v.manifest.ShardCount),
			fmt.Sprintf("%d shards", len(v.manifest.Shards)),
			fmt.Sprintf("Shard count mismatch: declared %d, found %d", v.manifest.ShardCount, len(v.manifest.Shards)))
		valid = false
	}

	// The review of #2665, finding B: a shard counts the manifest's own
	// chunks (EntryOwners.Own), as the statistics a compaction copies from
	// its newest version do and as a balance or a repair recounts them
	// (RecomputeShardStats, #2659), so only those are data in it. Another
	// upload's chunk, as a compacted manifest lists the chunks of each
	// version it merged with their own shard IDs (#1451), is in that upload's
	// shard: counted here by its shard ID, it made each compacted version's
	// shard that holds no chunk of its own one "with no chunks, though the
	// manifest records data in it".
	// Round 6, finding 4: a chunk whose upload can't be told is checked as
	// the manifest's own (entryOwner), as every other check here checks it,
	// so a shard that counts no chunk with one in it warns.
	chunksIn := make(map[int]int, len(v.manifest.Shards))
	for _, c := range v.manifest.Chunks {
		if v.entryOwner(c.S3Key) == v.manifest.UploadID {
			chunksIn[c.ShardID]++
		}
	}

	// Validate each shard
	for i, shard := range v.manifest.Shards {
		// Check shard ID is within range
		if shard.ID < 0 || shard.ID >= v.manifest.ShardCount {
			result.AddError(fmt.Sprintf("shard[%d].id", i),
				fmt.Sprintf("0-%d", v.manifest.ShardCount-1),
				fmt.Sprintf("%d", shard.ID),
				fmt.Sprintf("Shard ID %d is out of range (0-%d)", shard.ID, v.manifest.ShardCount-1))
			valid = false
		}

		// A shard with no chunks is normal: an upload with fewer chunks than
		// shards leaves some empty (#1329), and a direct upload stores no
		// chunks at all (#1310). Warn only when the manifest records data in
		// the shard, or a chunk in it, and the shard counts no chunks.
		holdsData := shard.FileCount > 0 || shard.UncompressedSize > 0 || shard.CompressedSize > 0 || chunksIn[shard.ID] > 0
		if shard.ChunkCount <= 0 && holdsData && !v.manifest.IsDirectUpload() {
			result.AddWarning(fmt.Sprintf("shard[%d].chunk_count", i),
				">0",
				fmt.Sprintf("%d", shard.ChunkCount),
				fmt.Sprintf("Shard %d has no chunks, though the manifest records data in it", shard.ID))
		}

		// Check shard sizes are consistent. #453: a plain .tar chunk's stored
		// (archive) size legitimately exceeds the raw file-byte sum by tar
		// headers + 512-byte padding, so only flag a shard whose chunks are ALL
		// compressed — otherwise this is expected, not "unusual".
		if compressedSizeUnusual(shard.CompressedSize, shard.UncompressedSize) && !hasUncompressedChunk(shard.ChunkKeys, v.manifest.CompressionType) {
			result.AddWarning(fmt.Sprintf("shard[%d].size", i),
				"compressed <= uncompressed",
				fmt.Sprintf("compressed=%d > uncompressed=%d", shard.CompressedSize, shard.UncompressedSize),
				fmt.Sprintf("Shard %d: compressed size exceeds uncompressed size (unusual)", shard.ID))
		}
	}

	result.Checks["shard_consistency"] = valid
}

// hasUncompressedChunk reports whether any of the shard's chunks is a plain
// (uncompressed) .tar, whose stored size legitimately exceeds its raw content
// (#453). Used to suppress the shard-level compressed>uncompressed warning.
func hasUncompressedChunk(chunkKeys []string, manifestType string) bool {
	for _, k := range chunkKeys {
		if chunkCompression(k, manifestType) == "none" {
			return true
		}
	}
	return false
}

// validateChunkConsistency validates chunk data consistency (Issue #91 - criterion 4)
func (v *Validator) validateChunkConsistency(result *ValidationResult) {
	valid := true

	// Check if total chunks matches declared count
	if len(v.manifest.Chunks) != v.manifest.TotalChunks {
		result.AddError("total_chunks",
			fmt.Sprintf("%d chunks", v.manifest.TotalChunks),
			fmt.Sprintf("%d chunks", len(v.manifest.Chunks)),
			fmt.Sprintf("Chunk count mismatch: declared %d, found %d", v.manifest.TotalChunks, len(v.manifest.Chunks)))
		valid = false
	}

	// Validate each chunk. #455: chunk IDs are unique only WITHIN a shard, not
	// across a multi-prefix upload — the identity is (ShardID, ID) (see
	// chunkIdent). Keying the duplicate check on ID alone flagged every
	// multi-shard manifest as having "duplicate" chunks. Key on the composite.
	//
	// #1451: and only within the upload that wrote the chunk. A manifest that
	// dataset prune compacted holds the chunks of every version it merged, and
	// each upload numbers its chunks from 0, so every pruned dataset failed with
	// "Duplicate chunk (shard 0, id 0)". Two entries for one object (S3Key) are
	// a duplicate whatever their IDs.
	chunkIDsSeen := make(map[string]map[chunkIdent]bool)
	keysSeen := make(map[string]bool, len(v.manifest.Chunks))
	for i, chunk := range v.manifest.Chunks {
		owner := v.entryOwner(chunk.S3Key)
		if chunkIDsSeen[owner] == nil {
			chunkIDsSeen[owner] = make(map[chunkIdent]bool)
		}
		ident := chunkIdent{chunk.ShardID, chunk.ID}
		if chunkIDsSeen[owner][ident] || (chunk.S3Key != "" && keysSeen[chunk.S3Key]) {
			result.AddError(fmt.Sprintf("chunk[%d].id", i),
				"unique",
				fmt.Sprintf("shard %d / id %d (duplicate)", chunk.ShardID, chunk.ID),
				fmt.Sprintf("Duplicate chunk (shard %d, id %d)", chunk.ShardID, chunk.ID))
			valid = false
		}
		chunkIDsSeen[owner][ident] = true
		keysSeen[chunk.S3Key] = true

		// Check shard ID is valid. #1451: a chunk another upload wrote is in
		// that upload's shard, which this manifest's shard count doesn't bound.
		// Its key places it there; restore and verify --deep find it by key.
		if owner == v.manifest.UploadID && (chunk.ShardID < 0 || chunk.ShardID >= v.manifest.ShardCount) {
			result.AddError(fmt.Sprintf("chunk[%d].shard_id", i),
				fmt.Sprintf("0-%d", v.manifest.ShardCount-1),
				fmt.Sprintf("%d", chunk.ShardID),
				fmt.Sprintf("Chunk %d has invalid shard ID %d", chunk.ID, chunk.ShardID))
			valid = false
		}

		// Check chunk has S3 key
		if chunk.S3Key == "" {
			result.AddError(fmt.Sprintf("chunk[%d].s3_key", i),
				"non-empty",
				"",
				fmt.Sprintf("Chunk %d is missing S3 key", chunk.ID))
			valid = false
		}

		// Check chunk has files
		if chunk.FileCount <= 0 {
			result.AddWarning(fmt.Sprintf("chunk[%d].file_count", i),
				">0",
				fmt.Sprintf("%d", chunk.FileCount),
				fmt.Sprintf("Chunk %d has no files", chunk.ID))
		}

		// Check chunk sizes are consistent. #453: only a COMPRESSED chunk that is
		// larger than its raw content is unusual; a plain .tar chunk exceeding it
		// by tar headers + padding is expected (its stored size is the real
		// archive size since #445), so don't flag it.
		if chunkCompression(chunk.S3Key, v.manifest.CompressionType) != "none" && compressedSizeUnusual(chunk.CompressedSize, chunk.UncompressedSize) {
			result.AddWarning(fmt.Sprintf("chunk[%d].size", i),
				"compressed <= uncompressed",
				fmt.Sprintf("compressed=%d > uncompressed=%d", chunk.CompressedSize, chunk.UncompressedSize),
				fmt.Sprintf("Chunk %d: compressed size exceeds uncompressed size (unusual)", chunk.ID))
		}
	}

	result.Checks["chunk_consistency"] = valid
}

// entryOwner returns the upload that wrote the object a chunk or file entry
// names (EntryOwners.Owner, #1451), or, of one whose key names none, the
// manifest's own: the validator checks an entry it can't attribute as one of
// the manifest's own, so the entry keeps every check a single upload's
// entry gets. This lenient answer is the validator's alone. What counts,
// moves or deletes an entry as the manifest's own asks EntryOwners.Own,
// which is false of one it can't attribute (the review of #2665).
func (v *Validator) entryOwner(key string) string {
	if id, ok := v.entryOwners().Owner(key); ok {
		return id
	}
	return v.manifest.UploadID
}

// entryOwners returns the EntryOwners of the manifest's entries.
func (v *Validator) entryOwners() *EntryOwners {
	if v.owners == nil {
		v.owners = NewEntryOwners(v.manifest)
	}
	return v.owners
}

// EntryOwners tells which upload wrote the object each entry of a manifest
// names (#1451). A manifest that dataset prune compacted carries the entries
// of every version it merged, each with its own upload's key, shard and chunk
// IDs, under the compacted version's upload ID and shard count, so a shard or
// chunk ID means something only together with the upload that wrote the
// entry. The validator bounds only the manifest's own entries' shard IDs by
// its shard count, and a balance counts and moves only them (#2659).
type EntryOwners struct {
	m *Manifest
	// prefixes are where the manifest's uploads live, and keys where its
	// objects are.
	prefixes []string
	keys     *ObjectKeys
	// wholly is whether every entry of the manifest is its own upload's
	// (whollyOwn).
	wholly bool
}

// NewEntryOwners returns the EntryOwners of m's entries, as m is now: an
// entry added or changed later is resolved as ObjectKeys resolves one, and
// whether m is wholly its own upload's is as m is now.
func NewEntryOwners(m *Manifest) *EntryOwners {
	o := &EntryOwners{m: m, prefixes: UploadsPrefixes(m.Prefix), keys: NewObjectKeys(m, m.Prefix)}
	if IsRootedPrefix(m.Prefix) && !m.readUnrooted {
		// #2132: its keys are where its release stored them (ObjectKeys).
		o.prefixes = append(o.prefixes, rootedUploadsPrefixOf(m.Prefix))
	}
	o.wholly = o.whollyOwn()
	return o
}

// Owner returns the upload that wrote the object key, a chunk or file
// entry's S3Key, names: the <id> of its key's uploads/<id>/ segment under the
// manifest's prefix, and true. Of a key that names none, a key in a layout
// this doesn't recognize, such as a direct file a release before v0.31.0
// stored at <prefix>/<name>, it returns the manifest's own upload when every
// entry of the manifest is that upload's (whollyOwn), and "" and false when
// the manifest may list another upload's entries: then whether its own
// upload wrote that object or another one did can't be told from its key. Of
// an empty key, of an entry never stored (#902), it returns "" and false.
func (o *EntryOwners) Owner(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	if id, ok := o.named(key); ok {
		return id, true
	}
	if o.wholly {
		return o.m.UploadID, true
	}
	return "", false
}

// named returns the upload whose uploads/<id>/ segment under the manifest's
// prefix key names, and true; "" and false of a key that names none.
func (o *EntryOwners) named(key string) (string, bool) {
	full := o.keys.Key(key)
	for _, lp := range o.prefixes {
		if id, _, ok := UploadIDFromKey(lp, full); ok {
			return id, true
		}
	}
	return "", false
}

// takesUnnamedAsOwn reports whether o takes an entry whose key names no
// upload for the manifest's own (whollyOwn): whether a record that the
// manifest may list another upload's entries would change what Owner says
// (NoteCompactionBackup).
func (o *EntryOwners) takesUnnamedAsOwn() bool {
	if !o.wholly {
		return false
	}
	unnamed := func(key string) bool {
		_, ok := o.named(key)
		return key != "" && !ok
	}
	for i := range o.m.Files {
		if unnamed(o.m.Files[i].S3Key) {
			return true
		}
	}
	for i := range o.m.Chunks {
		if unnamed(o.m.Chunks[i].S3Key) {
			return true
		}
	}
	return false
}

// whollyOwn reports whether every entry of the manifest is its own upload's:
// whether it can list no other upload's entry. A merge of a chain
// (MergeChain) lists other uploads' entries, as the view of a chain a reader
// merges does, and the compaction dataset prune stores of one, which lists
// the entries of each version it merged, each with its own upload's key
// (#1451). So can an incremental version, which can list a file in its
// ancestor's chunk (the review of #2665, round 4, finding 5). The review of
// #2665, round 3, finding 2: an entry in a layout Owner doesn't recognize was
// no upload's, so a balance refused every manifest with one
// (UnattributedEntries), and its --dry-run too, though most can list no
// other upload's entry.
//
// A manifest that may list another upload's entries is one that is a merged
// view, one dataset prune compacted as it records (Compaction, since v0.55.0)
// or its backup shows (NoteCompactionBackup), one that builds on a previous version
// (PreviousManifestID), one that lists an entry whose key names another
// upload, or one that holds, beside its chunks, a file stored as its own
// object, as only a merge of a direct and a chunked version does. The rest
// are wholly their own: an upload, a full version a sync stored, a manifest a
// balance or a repair rewrote of one.
//
// The review of #2665, round 4, finding 2: a compaction was told by what it
// records of its version, a full version of a dataset past its first, which
// a full version a sync stores in place of an incremental one records too,
// as does a version that records a dataset and no ordinal. Such a version
// was refused. Nothing a compaction before v0.55.0 records says it was
// compacted but the entries of the versions it merged, whose keys name those
// versions' uploads, and the backup prune keeps beside it. The review of
// #2665, round 6: prune's own advice said to delete that backup, so since
// v0.55.0 a compaction records itself (Compaction).
func (o *EntryOwners) whollyOwn() bool {
	m := o.m
	if m.merged || m.compacted || m.Compaction != nil || m.PreviousManifestID != "" {
		return false
	}
	other := func(key string) bool {
		id, ok := o.named(key)
		return ok && id != m.UploadID
	}
	// The review of #2665, round 4, finding 3: by the object each key
	// resolves to (ObjectKeys), as everything else compares them. A file key
	// qualified with the bucket, beside its chunk's relative key, names the
	// chunk too, and was taken for a direct file's.
	chunks := make(map[string]bool, len(m.Chunks))
	for i := range m.Chunks {
		key := m.Chunks[i].S3Key
		if other(key) {
			return false
		}
		if key != "" {
			chunks[o.keys.Key(key)] = true
		}
	}
	for i := range m.Files {
		f := &m.Files[i]
		if f.S3Key == "" {
			continue // never stored (#902)
		}
		if other(f.S3Key) || (len(chunks) > 0 && !f.IsDuplicate && !chunks[o.keys.Key(f.S3Key)]) {
			return false
		}
	}
	return true
}

// Own reports whether the manifest's own upload wrote the object key names:
// whether Owner tells the upload, and tells the manifest's. It is false of a
// key Owner can't attribute. The review of #2665, finding A: such a key was
// taken to be the manifest's own, so a balance, which counts and moves only
// the manifest's own files and deletes the chunks it vacates (#2659), moved
// a file a compacted manifest lists for a version it merged, and deleted
// that version's chunk. Of a manifest wholly its own (whollyOwn), it is
// true of any key but an empty one.
func (o *EntryOwners) Own(key string) bool {
	id, ok := o.Owner(key)
	return ok && id == o.m.UploadID
}

// Unattributed reports whether key names an object, as an empty key names
// none (#902), whose upload Owner can't tell.
func (o *EntryOwners) Unattributed(key string) bool {
	_, ok := o.Owner(key)
	return key != "" && !ok
}

// UnattributedEntries returns how many of m's file and chunk entries name an
// object whose upload can't be told from its key (EntryOwners.Unattributed),
// and their keys, sorted, each once. A direct upload's are none: it stores
// each file as its own object, which a balance never moves, and a release
// before v0.31.0 keyed those under no upload. So are those of a manifest
// wholly its own upload's (the review of #2665, round 3): only one that may
// list another upload's entries, as dataset prune's compaction and an
// incremental version can, can have any. A balance refuses a manifest with
// any (the review of #2665):
// it recounts the shards from the manifest's own entries
// (RecomputeShardStats), which counts none of those, and deletes the chunks
// it vacates. A repair of one keeps the statistics the manifest records
// (RepairRebalancedFiles).
func UnattributedEntries(m *Manifest) (n int, keys []string) {
	return NewEntryOwners(m).unattributedEntries()
}

// unattributedEntries is UnattributedEntries of o's manifest, its entries as
// they are, each judged by o: whether the manifest may list another upload's
// entries is as it was when o was made (NewEntryOwners).
func (o *EntryOwners) unattributedEntries() (n int, keys []string) {
	m := o.m
	if m.IsDirectUpload() {
		return 0, nil
	}
	seen := map[string]bool{}
	note := func(key string) {
		if !o.Unattributed(key) {
			return
		}
		n++
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	for i := range m.Files {
		note(m.Files[i].S3Key)
	}
	for i := range m.Chunks {
		note(m.Chunks[i].S3Key)
	}
	sort.Strings(keys)
	return n, keys
}

// DescribeUnattributed says that n entries of a manifest name objects whose
// keys, keys, name no upload under its prefix (UnattributedEntries), naming
// up to five of them.
func DescribeUnattributed(n int, keys []string) string {
	shown, more := keys, ""
	if len(shown) > 5 {
		shown, more = shown[:5], fmt.Sprintf(" and %d more", len(shown)-5)
	}
	entries := "entries of the manifest name objects whose keys name"
	if n == 1 {
		entries = "entry of the manifest names an object whose key names"
	}
	return fmt.Sprintf("%d %s no upload under its prefix (uploads/<id>/): %s%s", n, entries, strings.Join(shown, ", "), more)
}

// compressedSizeUnusual reports whether a compressed chunk/shard is
// MEANINGFULLY larger than its raw content. A small excess is expected and not
// worth warning about: zstd cannot shrink incompressible or already-compressed
// content (images, media, .zip, encrypted blobs) and adds a little framing
// overhead, so such a chunk legitimately ends up a hair above its uncompressed
// size. Tolerate ~1% (min 64 KiB) before flagging — enough to silence that noise
// (the real ~/src dog-food raised 174 benign warnings) while still catching a
// genuine anomaly like double-compression or a wrong recorded size.
func compressedSizeUnusual(compressed, uncompressed int64) bool {
	if uncompressed <= 0 {
		return false
	}
	margin := uncompressed / 100
	if margin < 64*1024 {
		margin = 64 * 1024
	}
	return compressed > uncompressed+margin
}

// validateFileConsistency validates file data consistency (Issue #91)
func (v *Validator) validateFileConsistency(result *ValidationResult) {
	valid := true

	// Check if total files matches declared count
	if int64(len(v.manifest.Files)) != v.manifest.TotalFiles {
		result.AddError("total_files",
			fmt.Sprintf("%d files", v.manifest.TotalFiles),
			fmt.Sprintf("%d files", len(v.manifest.Files)),
			fmt.Sprintf("File count mismatch: declared %d, found %d", v.manifest.TotalFiles, len(v.manifest.Files)))
		valid = false
	}

	// Validate total size
	var calculatedSize int64
	filePathsSeen := make(map[string]bool)
	chunkIDs := make(map[int]bool, len(v.manifest.Chunks))
	for _, c := range v.manifest.Chunks {
		chunkIDs[c.ID] = true
	}

	for i, file := range v.manifest.Files {
		// Check for duplicate file paths
		if filePathsSeen[file.Path] {
			result.AddError(fmt.Sprintf("file[%d].path", i),
				"unique",
				fmt.Sprintf("%s (duplicate)", file.Path),
				fmt.Sprintf("Duplicate file path: %s", file.Path))
			valid = false
		}
		filePathsSeen[file.Path] = true

		// Check file has path
		if file.Path == "" {
			result.AddError(fmt.Sprintf("file[%d].path", i),
				"non-empty",
				"",
				fmt.Sprintf("File at index %d is missing path", i))
			valid = false
		}

		// Check chunk ID is valid. Direct-upload manifests have no chunks
		// (TotalChunks == 0); each file is its own S3 object, so validate that it
		// carries an S3 key instead of a chunk reference. (Issue #228)
		if v.manifest.TotalChunks == 0 {
			if file.S3Key == "" {
				result.AddError(fmt.Sprintf("file[%d].s3_key", i),
					"non-empty",
					"",
					fmt.Sprintf("Direct-upload file %s has no S3 key", file.Path))
				valid = false
			}
		} else if !chunkIDs[file.ChunkID] {
			// Membership, not a 0..TotalChunks-1 range: chunk IDs need not be
			// contiguous. A resumed upload numbers its new chunks above the stored
			// ones (#904), so a valid manifest can hold IDs past its chunk count.
			result.AddError(fmt.Sprintf("file[%d].chunk_id", i),
				"the ID of a chunk in this manifest",
				fmt.Sprintf("%d", file.ChunkID),
				fmt.Sprintf("File %s has invalid chunk ID %d", file.Path, file.ChunkID))
			valid = false
		}

		// Check shard ID is valid. #1451: as for a chunk, a file stored by
		// another upload (a compacted manifest's older versions) is in that
		// upload's shard. A compacted deletion-only head records shard_count 0,
		// so every file it carried over failed with "invalid shard ID 0".
		if v.entryOwner(file.S3Key) == v.manifest.UploadID && (file.ShardID < 0 || file.ShardID >= v.manifest.ShardCount) {
			result.AddError(fmt.Sprintf("file[%d].shard_id", i),
				fmt.Sprintf("0-%d", v.manifest.ShardCount-1),
				fmt.Sprintf("%d", file.ShardID),
				fmt.Sprintf("File %s has invalid shard ID %d", file.Path, file.ShardID))
			valid = false
		}

		// Accumulate total size
		calculatedSize += file.Size
	}

	// Verify total size matches
	if calculatedSize != v.manifest.TotalBytes {
		result.AddError("total_bytes",
			fmt.Sprintf("%d bytes", v.manifest.TotalBytes),
			fmt.Sprintf("%d bytes", calculatedSize),
			fmt.Sprintf("Total size mismatch: declared %d, calculated %d", v.manifest.TotalBytes, calculatedSize))
		valid = false
	}

	result.Checks["file_consistency"] = valid
}

// ChecksumCoverage counts the checksums a manifest records (#1329).
type ChecksumCoverage struct {
	Files             int // file entries
	FilesWithChecksum int // file entries with a checksum of their own
	Chunks            int // chunk entries
	ChunksWhole       int // chunks with a whole-object checksum
	ChunksFramed      int // chunks with no whole-object checksum but a checksum on every frame (#522)
}

// ChunksWithChecksum is how many chunks record a digest covering all of the
// chunk, which verify --deep can check.
func (c ChecksumCoverage) ChunksWithChecksum() int { return c.ChunksWhole + c.ChunksFramed }

// ChecksumCoverage counts m's checksums. A chunk counts when it records a
// digest that covers all of it, by the rule verify --deep proves a chunk with
// (chunkProofFor): a whole-object checksum, or a checksum on every frame. A
// framed chunk records no whole-object checksum, so counting only those
// reported every framed upload as having none (#1329).
func (m *Manifest) ChecksumCoverage() ChecksumCoverage {
	c := ChecksumCoverage{Files: len(m.Files), Chunks: len(m.Chunks)}
	for i := range m.Files {
		if m.Files[i].Checksum != "" {
			c.FilesWithChecksum++
		}
	}
	for i := range m.Chunks {
		p := chunkProofFor(&m.Chunks[i], true)
		switch {
		case p.whole != nil:
			c.ChunksWhole++
		case p.frames != nil:
			c.ChunksFramed++
		}
	}
	return c
}

// validateChecksums validates file checksums if present (Issue #91 - criterion 3)
//
// It warns only about data verify --deep can't check. A chunk is checked by its
// whole-object checksum or, for a framed chunk, a checksum on every frame
// (#1329); a file by its own checksum or its chunk's. So a chunked upload whose
// chunks are all checksummed needs no file checksums.
func (v *Validator) validateChecksums(result *ValidationResult) {
	c := v.manifest.ChecksumCoverage()
	chunks := c.ChunksWithChecksum()
	direct := v.manifest.IsDirectUpload()

	switch {
	case c.FilesWithChecksum == 0 && chunks == 0:
		result.AddWarning("file_checksums",
			fmt.Sprintf("%d checksums", c.Files),
			"0 checksums",
			"No file checksums present (integrity verification unavailable)")
	case direct && c.FilesWithChecksum < c.Files:
		// #1310: a direct upload's file checksums are its only ones, so a
		// file without one can't be checked.
		result.AddWarning("file_checksums",
			fmt.Sprintf("%d checksums", c.Files),
			fmt.Sprintf("%d checksums", c.FilesWithChecksum),
			fmt.Sprintf("%d of %d files have no checksum, so verify --deep can't check their objects", c.Files-c.FilesWithChecksum, c.Files))
	}

	// #1310: a direct upload has no chunks, so no chunk checksums to miss.
	switch {
	case direct || (c.Chunks > 0 && chunks == c.Chunks):
	case chunks == 0 && c.FilesWithChecksum == 0:
		result.AddWarning("chunk_checksums",
			fmt.Sprintf("%d checksums", c.Chunks),
			"0 checksums",
			"No chunk checksums present (integrity verification unavailable)")
	case chunks == 0:
		result.AddWarning("chunk_checksums",
			fmt.Sprintf("%d checksums", c.Chunks),
			"0 checksums",
			"No chunk checksums present, so verify --deep can't check the chunk objects; it still checks each file's own checksum")
	default:
		result.AddWarning("chunk_checksums",
			fmt.Sprintf("%d checksums", c.Chunks),
			fmt.Sprintf("%d checksums", chunks),
			fmt.Sprintf("%d of %d chunks have no checksum, so verify --deep can't check them", c.Chunks-chunks, c.Chunks))
	}

	// Always pass - checksums are optional
	result.Checks["checksums"] = true
}

// ValidateQuick performs a quick validation (metadata and counts only)
func (v *Validator) ValidateQuick() *ValidationResult {
	result := &ValidationResult{
		Valid:  true,
		Checks: make(map[string]bool),
	}

	v.validateVersion(result)
	v.validateMetadata(result)
	v.validateShardConsistency(result)

	return result
}
