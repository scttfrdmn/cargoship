package manifest

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/klauspost/compress/zstd"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/zstdlimit"
)

// ChunkVerifyStatus is the outcome of deep-verifying a single chunk object.
type ChunkVerifyStatus string

const (
	// ChunkVerifyOK means the recomputed hash matched the manifest.
	ChunkVerifyOK ChunkVerifyStatus = "ok"
	// ChunkVerifyMismatch means the stored bytes hashed to a different value —
	// the object was corrupted or replaced.
	ChunkVerifyMismatch ChunkVerifyStatus = "mismatch"
	// ChunkVerifyMissing means the object could not be fetched from S3.
	ChunkVerifyMissing ChunkVerifyStatus = "missing"
	// ChunkVerifyUnverifiable means the manifest recorded no checksum for this
	// chunk, so its integrity cannot be confirmed.
	ChunkVerifyUnverifiable ChunkVerifyStatus = "unverifiable"
	// ChunkVerifyCoveredByChunk is a file-level status: the file carries no
	// per-file checksum of its own, but the chunk object holding it hashed
	// byte-identical to the digest the manifest recorded for that chunk, so the
	// file's stored bytes ARE proven (#713).
	//
	// This exists because #548 stopped recording per-file SHA-256 on framed
	// chunks for upload throughput, leaving FileEntry.Checksum empty on every
	// dataset written since v0.27.0. Treating that as Unverifiable made
	// `verify --deep` fail on every healthy backup, which is worse than having no
	// deep verify at all: it trains people to ignore the integrity command.
	//
	// It is a pass, not a silent downgrade. A matching chunk digest proves every
	// byte of that chunk is as recorded, which includes each file's bytes within
	// it; what is weaker is only the GRANULARITY OF LOCALISATION — a corrupt
	// chunk implicates all its files rather than naming one. Reported under its
	// own name so that distinction stays visible instead of being folded into OK.
	ChunkVerifyCoveredByChunk ChunkVerifyStatus = "covered-by-chunk"
	// ChunkVerifyArchived means the object exists but is in an archival storage
	// class (GLACIER or DEEP_ARCHIVE) and has not been restored, so it can't be
	// read (#1046). It is present, so it is not reported missing, but nothing
	// was read, so it does not pass either.
	ChunkVerifyArchived ChunkVerifyStatus = "archived"
	// ChunkVerifyStructureOnly means the chunk was read and its frame index
	// checked (the frames tile the object and each begins with the zstd
	// magic), but it records no digest covering all of it: no whole-object
	// checksum, and at least one frame without a checksum. Nothing was
	// compared, so it is not OK (#1334). It doesn't fail the chunk phase:
	// such a chunk's files are proven only by checksums of their own, and
	// VerifyFiles reports the rest unverifiable.
	ChunkVerifyStructureOnly ChunkVerifyStatus = "structure-only"
)

// archivedObject reports whether err is S3's answer to a GetObject of an
// archived object that has not been restored (403 InvalidObjectState), and
// where it names the object to be: its storage class, and for
// INTELLIGENT_TIERING its access tier (#1434), each "" when not named.
func archivedObject(err error) (storageClass, accessTier string, ok bool) {
	var ios *types.InvalidObjectState
	if errors.As(err, &ios) {
		return string(ios.StorageClass), string(ios.AccessTier), true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidObjectState" {
		return "", "", true
	}
	return "", "", false
}

// archivedWhere names where an archived object is, as archivedObject found it,
// for "is in %s and can't be read". #1434: an INTELLIGENT_TIERING object is
// named by its archive tier, since the class alone reads as a readable one;
// tiering reports one, whose restore moves it back to the Frequent Access tier
// rather than making a copy that expires.
func archivedWhere(storageClass, accessTier string) (where string, tiering bool) {
	switch {
	case storageClass == string(types.StorageClassIntelligentTiering):
		tier := "one of its archive tiers"
		switch types.IntelligentTieringAccessTier(accessTier) {
		case types.IntelligentTieringAccessTierArchiveAccess:
			tier = "its Archive Access tier"
		case types.IntelligentTieringAccessTierDeepArchiveAccess:
			tier = "its Deep Archive Access tier"
		}
		return "INTELLIGENT_TIERING, in " + tier + ",", true
	case storageClass != "":
		return "the " + storageClass + " storage class", false
	}
	return "an archival storage class", false
}

// archivedDetail explains an archived object's status to verify --deep
// (archivedWhere).
func archivedDetail(what, s3Key, storageClass, accessTier string) string {
	where, tiering := archivedWhere(storageClass, accessTier)
	thaw := ""
	if tiering {
		thaw = ", which moves it back to the Frequent Access tier"
	}
	return fmt.Sprintf("%s %s is in %s and can't be read until it is restored "+
		"(cargoship restore requests the retrieval%s); run verify --deep again once it is", what, s3Key, where, thaw)
}

// ChunkVerifyResult is the per-chunk outcome of a deep verification.
type ChunkVerifyResult struct {
	ChunkID  int               `json:"chunk_id"`
	S3Key    string            `json:"s3_key"`
	Status   ChunkVerifyStatus `json:"status"`
	Expected string            `json:"expected,omitempty"`
	Actual   string            `json:"actual,omitempty"`
	SizeGot  int64             `json:"size_got,omitempty"`
	Err      string            `json:"error,omitempty"`
	// Detail explains a ChunkVerifyStructureOnly result.
	Detail string `json:"detail,omitempty"`
}

// DeepVerifyResult aggregates the outcome of a data-level verification.
type DeepVerifyResult struct {
	Algorithm    string `json:"algorithm"`
	TotalChunks  int    `json:"total_chunks"`
	OK           int    `json:"ok"`
	Mismatched   int    `json:"mismatched"`
	Missing      int    `json:"missing"`
	Unverifiable int    `json:"unverifiable"`
	Archived     int    `json:"archived"` // archived and not restored (#1046)
	// StructureOnly counts chunks whose structure was checked with no
	// checksum to compare (#1334).
	StructureOnly int                 `json:"structure_only"`
	Chunks        []ChunkVerifyResult `json:"chunks"`
}

// Passed reports whether the chunk phase is a clean pass: no mismatches,
// missing objects, unverifiable or archived chunks.
// Unverifiable counts as a failure in deep mode — the whole point is to confirm
// data, and a manifest without checksums can't. So does an archived chunk,
// which could not be read. A structure-only chunk doesn't fail it (#1334): its
// files are proven, or reported unverifiable, by VerifyFiles.
func (r *DeepVerifyResult) Passed() bool {
	return r.Mismatched == 0 && r.Missing == 0 && r.Unverifiable == 0 && r.Archived == 0 && r.TotalChunks > 0
}

// add records one chunk's result in its counter.
func (r *DeepVerifyResult) add(cr ChunkVerifyResult) {
	switch cr.Status {
	case ChunkVerifyOK:
		r.OK++
	case ChunkVerifyMismatch:
		r.Mismatched++
	case ChunkVerifyMissing:
		r.Missing++
	case ChunkVerifyUnverifiable:
		r.Unverifiable++
	case ChunkVerifyArchived:
		r.Archived++
	case ChunkVerifyStructureOnly:
		r.StructureOnly++
	}
	r.Chunks = append(r.Chunks, cr)
}

// NotApplicable reports that there was no chunk-level verification to perform
// because the manifest records no chunks — the direct-upload layout, where every
// file is its own S3 object (#724).
//
// This is distinct from failing. Passed() requires TotalChunks > 0 so that an
// empty manifest cannot pass vacuously, which is correct; but applying that to a
// chunk-less manifest reported "Chunk verification FAIL" for a dataset that had
// nothing to verify at the chunk level and whose files verified perfectly. The
// caller should skip the chunk phase and let the file-level result decide.
func (r *DeepVerifyResult) NotApplicable() bool { return r.TotalChunks == 0 }

// DeepVerifier performs data-level integrity verification by re-downloading the
// stored chunk objects and recomputing their checksums against the manifest
// (#271). It is the mechanism behind CargoShip's integrity guarantee: it proves
// the bytes in S3 still match what was recorded at upload time, not merely that
// the manifest is internally consistent.
type DeepVerifier struct {
	manifest *Manifest
	s3Client S3Downloader

	// bucket overrides the bucket objects are fetched from; empty means use
	// manifest.Bucket. See SetBucket (#335).
	bucket string

	// prefix, when prefixSet, is the prefix the manifest was read from, which
	// object keys are resolved against instead of manifest.Prefix. See
	// SetPrefix (#1032).
	prefix    string
	prefixSet bool

	// keys is where the manifest's objects are (objectKeys), built on first
	// use; keysMu guards it.
	keysMu sync.Mutex
	keys   *ObjectKeys

	// bounds is the bound on the decode of each of the manifest's chunks
	// (#2701), built on first use.
	bounds chunkBounds
}

// NewDeepVerifier creates a deep verifier for a manifest.
func NewDeepVerifier(m *Manifest, s3Client S3Downloader) *DeepVerifier {
	return &DeepVerifier{manifest: m, s3Client: s3Client}
}

// SetBucket overrides the bucket chunk objects are fetched from — normally the
// bucket the manifest was just read from. Passing "" keeps the manifest's own
// recorded bucket. Returns the receiver for chaining.
//
// This matters more for verification than for restore: a deep verify against a
// copied archive that silently read the ORIGINAL bucket would report the copy as
// intact while never having touched a byte of it, which is the one thing an
// integrity check must not do (#335).
func (dv *DeepVerifier) SetBucket(bucket string) *DeepVerifier {
	dv.bucket = bucket
	return dv
}

// SetPrefix resolves chunk object keys against prefix — the prefix the manifest
// was read from — instead of the prefix recorded inside it. Unlike SetBucket,
// "" is a real prefix here (an archive at the bucket root), so every call takes
// effect. Returns the receiver for chaining.
//
// It is the prefix half of #335: a copy of an archive at a new prefix carries
// the original's prefix in its manifest, so without this a deep verify of the
// copy read the ORIGINAL's chunks and passed with the copy's chunks overwritten
// by garbage (#1032).
func (dv *DeepVerifier) SetPrefix(prefix string) *DeepVerifier {
	dv.prefix, dv.prefixSet = prefix, true
	return dv
}

// objectBucket returns the bucket to fetch from: the explicit override when set,
// otherwise the manifest's recorded bucket.
func (dv *DeepVerifier) objectBucket() string {
	if dv.bucket != "" {
		return dv.bucket
	}
	return dv.manifest.Bucket
}

// VerifyChunks re-downloads every chunk object, recomputes its SHA-256, and
// compares it to ChunkEntry.Checksum. It streams each object through the hasher
// (no full-object buffering) so memory stays bounded regardless of chunk size.
// A chunk whose object is missing or whose hash differs is recorded; the walk
// continues so the report covers every chunk rather than stopping at the first
// failure.
func (dv *DeepVerifier) VerifyChunks(ctx context.Context) (*DeepVerifyResult, error) {
	// A manifest with no recorded ChecksumAlgorithm predates checksum capture;
	// every chunk will report unverifiable (handled per-chunk in verifyChunk)
	// rather than silently passing.

	// Verify in a stable chunk-ID order for deterministic reports.
	chunks := make([]ChunkEntry, len(dv.manifest.Chunks))
	copy(chunks, dv.manifest.Chunks)
	sort.Slice(chunks, func(i, j int) bool { return chunks[i].ID < chunks[j].ID })

	result := &DeepVerifyResult{Algorithm: dv.manifest.ChecksumAlgorithm, TotalChunks: len(chunks)}

	for i := range chunks {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.add(dv.verifyChunk(ctx, &chunks[i]))
	}

	return result, nil
}

// ResolveObjectKey normalizes a ChunkEntry.S3Key or FileEntry.S3Key into the
// S3 object key to fetch. S3Key takes one of these shapes, by writer:
//   - a chunk key relative to the manifest Prefix,
//     "uploads/<id>/shard-<n>/chunk-<n>.tar.zst": what the chunked uploaders
//     record, for an object at Prefix + "/" + S3Key;
//   - a key already scoped under the Prefix: a direct upload records each
//     file's full object key ("<prefix>/uploads/<id>/files/<path>", before
//     v0.31.0 "<prefix>/<path>"), and a relocated manifest's keys are re-rooted
//     in that form (RelocateUploadID);
//   - a full URL: uploaders before v0.16.0 stored the SDK's result.Location,
//     such as "http://host/bucket/prefix/.../chunk";
//   - a bucket-qualified path ("bucket/prefix/.../chunk"), what a path-style
//     URL leaves once its scheme and host are dropped.
//
// All of them normalize to the object key within the bucket. Exported so
// callers that need the real object location (e.g. tests, tooling) resolve it
// identically.
//
// A relative chunk key always joins with the prefix, and the bucket is never
// stripped from it (#1637). Under the prefix "uploads" such a key already
// starts with the prefix, and in a bucket named "uploads" with the bucket, and
// taking it for one of the other shapes named an object that was never
// written: no chunked archive there could be restored, verified, deleted or
// pruned.
//
// It resolves a key without knowing which entry recorded it, which a key
// shaped like a relative chunk key can need: a direct upload before v0.31.0
// recorded full keys, which are never joined with the prefix. So can a direct
// file a release before #2052 stored under the prefix as path.Join cleaned it
// (cleanedFileKey): any other key there, which this scopes under the prefix,
// is another dataset's (#2088 review, H1). ObjectKeys resolves a manifest's
// keys by the entries and writers that recorded them.
func ResolveObjectKey(prefix, bucket, s3Key string) string {
	// The prefix is trimmed of surrounding slashes: a manifest written from a
	// user-typed "s3://bucket/archives/" carries a trailing slash, and joining
	// naively would yield "archives//key" — a different object in S3. Found by
	// FuzzResolveObjectKey.
	p := strings.Trim(prefix, "/")
	if bare := stripURLScheme(strings.TrimLeft(s3Key, "/")); isRelativeChunkKey(bare) {
		return joinPrefix(p, bare)
	}
	key := resolveFullKey(p, bucket, s3Key)

	// A key that resolved to a relative chunk key, such as a bucket-qualified
	// one once the bucket is dropped, is joined like any other. A second pass
	// would join it, so this keeps resolution idempotent.
	if isRelativeChunkKey(key) {
		return joinPrefix(p, key)
	}
	return key
}

// resolveFullKey is ResolveObjectKey for a key that is never relative to the
// prefix: a key already scoped under it, a URL, or a bucket-qualified path. A
// direct upload before v0.31.0 recorded each file's full key in this form
// (ObjectKeys).
func resolveFullKey(prefix, bucket, s3Key string) string {
	// Drop leading slashes. S3 treats "prefix//key" and "prefix/key" as distinct
	// objects, so a key stored with a leading "/" would resolve to an object that
	// doesn't exist. Done first so the scheme check below sees the scheme in
	// leading position. Found by FuzzResolveObjectKey.
	key := strings.TrimLeft(s3Key, "/")

	// Strip a scheme://host/ prefix if S3Key was stored as a full URL.
	bare := stripURLScheme(key)

	prefix = strings.Trim(prefix, "/")
	if prefix == "" && bare == key && strings.HasPrefix(key, uploadsDir) {
		// At a bucket root, a key under "uploads/" is the object key, as every
		// writer since v0.16.0 records it there: stripping a bucket named
		// "uploads" from it would drop a segment of the key (#1637). An
		// uploader before v0.16.0 may have recorded one qualified with the
		// bucket, so readers look for its chunks at the bucket-stripped key
		// too (ObjectKeys).
		return key
	}
	if objectKey, ok := pathStyleObjectKey(key, bare, bucket); ok {
		// #1656: the path of a path-style URL is the bucket, then the object
		// key. The key under a prefix named like the bucket ("data" in bucket
		// "data") starts with the prefix too, so "data/data/uploads/..." passed
		// for an already scoped key, and the bucket was kept: the chunk
		// resolved to an object never written.
		return scopeUnder(prefix, objectKey)
	}
	return resolveScopedKey(prefix, bucket, bare)
}

// pathStyleObjectKey returns the object key of key, a stored key without
// leading slashes, when it is a path-style URL of bucket: one whose host
// doesn't name the bucket, as a virtual-hosted URL's does, and whose path,
// bare, starts with the bucket. ok is false otherwise.
func pathStyleObjectKey(key, bare, bucket string) (objectKey string, ok bool) {
	if bare == key || bucket == "" {
		return "", false
	}
	i := strings.Index(key, "://")
	host, _, _ := strings.Cut(key[i+3:], "/")
	if strings.HasPrefix(host, bucket+".") {
		return "", false
	}
	rest, ok := strings.CutPrefix(bare, bucket+"/")
	if !ok {
		return "", false
	}
	// As in resolveScopedKey: dropping the bucket can expose another leading
	// slash, or a scheme-like token a second pass would strip.
	return stripURLScheme(strings.TrimLeft(rest, "/")), true
}

// scopeUnder returns key under prefix (trimmed of slashes) unless it is
// already there, or prefix is empty.
func scopeUnder(prefix, key string) string {
	if prefix != "" && key != prefix && !strings.HasPrefix(key, prefix+"/") {
		return prefix + "/" + key
	}
	return key
}

// uploadsDir is the first segment of every upload's keys under a prefix.
const uploadsDir = "uploads/"

// isRelativeChunkKey reports whether key has the shape of the chunk keys the
// uploaders record relative to the prefix,
// "uploads/<id>/shard-<n>/chunk-<name>": exactly four segments, a decimal
// shard number, and a chunk name. A key a writer records already scoped under
// a prefix has at least one segment more, so it never has this shape.
func isRelativeChunkKey(key string) bool {
	rest, ok := strings.CutPrefix(key, uploadsDir)
	if !ok {
		return false
	}
	id, rest, ok := strings.Cut(rest, "/")
	if !ok || id == "" {
		return false
	}
	shard, name, ok := strings.Cut(rest, "/")
	if !ok {
		return false
	}
	n, ok := strings.CutPrefix(shard, "shard-")
	if !ok || n == "" || strings.Trim(n, "0123456789") != "" {
		return false
	}
	return len(name) > len("chunk-") && strings.HasPrefix(name, "chunk-") && !strings.Contains(name, "/")
}

// joinPrefix returns key under prefix, a prefix without surrounding slashes.
func joinPrefix(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "/" + key
}

// resolveBefore1637 is ResolveObjectKey as it was before #1637, which took a
// relative chunk key for an already scoped one under a prefix it starts with
// ("uploads"), and stripped a bucket it starts with ("uploads") from it.
// PriorObjectKey uses it to find an object that a writer put where this
// resolution named.
func resolveBefore1637(prefix, bucket, s3Key string) string {
	return resolveScopedKey(strings.Trim(prefix, "/"), bucket, stripURLScheme(strings.TrimLeft(s3Key, "/")))
}

// resolveScopedKey resolves key, a stored key without leading slashes or a
// URL's scheme and host, as a key already scoped under prefix (trimmed of
// slashes), a bucket-qualified path, or a key relative to prefix.
func resolveScopedKey(prefix, bucket, key string) string {
	// An already prefix-scoped key is the resolved form; return it untouched.
	// Testing this BEFORE the bucket strip is what makes resolution idempotent:
	// otherwise a resolved key whose leading segment happens to equal the bucket
	// name would have that segment stripped on a second pass, silently dropping a
	// path component. Found by FuzzResolveObjectKey.
	if prefix != "" && (key == prefix || strings.HasPrefix(key, prefix+"/")) {
		return key
	}

	// Strip a leading "bucket/" if present, then re-trim: stripping the bucket
	// can expose another leading slash ("bucket//key" -> "/key").
	if bucket != "" {
		key = strings.TrimLeft(strings.TrimPrefix(key, bucket+"/"), "/")
	}

	// Re-run the scheme strip: dropping the bucket segment can expose a
	// scheme-like leading token (e.g. "0/A://" -> "A://"), which a second
	// resolve pass would strip — leaving the output non-idempotent unless we
	// normalize it to the same fixed point here. Found by FuzzResolveObjectKey.
	key = stripURLScheme(key)

	// Prepend the manifest Prefix unless it's already there (or empty).
	return scopeUnder(prefix, key)
}

// ResolveObjectKeyAt is ResolveObjectKey for an archive that is read from
// readPrefix rather than the recordedPrefix written into its manifest — a copy
// or a move. The key is resolved at the recorded location, made relative to it,
// and re-rooted at readPrefix, so a key stored already prefix-scoped ("orig/
// uploads/...") lands under the new prefix rather than gaining it twice. When the
// two prefixes agree it returns exactly what ResolveObjectKey does (#1032).
func ResolveObjectKeyAt(recordedPrefix, readPrefix, bucket, s3Key string) string {
	return rerootKey(recordedPrefix, readPrefix, ResolveObjectKey(recordedPrefix, bucket, s3Key))
}

// rerootKey moves key, resolved under recordedPrefix, to readPrefix.
func rerootKey(recordedPrefix, readPrefix, key string) string {
	rec := strings.Trim(recordedPrefix, "/")
	at := strings.Trim(readPrefix, "/")
	if rec == at {
		return key
	}
	if rec != "" {
		key = strings.TrimPrefix(key, rec+"/")
	}
	return joinPrefix(at, key)
}

// LegacySlashedKey returns the second location of the object that resolved to
// key under readPrefix: "<p>//<rest>" for the key "<p>/<rest>" (#1105). ok is
// false when readPrefix is empty or key is not under it.
//
// Before #1012 the uploaders joined the prefix as typed, so a chunked archive
// synced to "s3://b/p/" stored its chunks at "p//uploads/<id>/…" and recorded
// the prefix "p/". ResolveObjectKey trims the prefix, as every other archive
// needs, so it names "p/uploads/<id>/…", a different S3 object, and such an
// archive could not be restored or verified. A bucket-root archive was never
// written this way, which is why an empty prefix has no second location.
func LegacySlashedKey(readPrefix, key string) (legacy string, ok bool) {
	p := strings.Trim(readPrefix, "/")
	if p == "" {
		return "", false
	}
	rest, found := strings.CutPrefix(key, p+"/")
	if !found || rest == "" || strings.HasPrefix(rest, "/") {
		return "", false
	}
	return p + "//" + rest, true
}

// ObjectKeys says where the objects a manifest records are, for the manifest
// read from a prefix: the key each of its ChunkEntry and FileEntry S3Keys
// resolves to (Key), and the other keys a writer may have stored the object at
// (Alternates). Restore and verify --deep read an object at the first of its
// key and alternates that holds it, so anything that reads, deletes or tags an
// archive's objects resolves them here.
//
// Which keys an object may be at follows from the entry that records it and
// the release that wrote that (#1637), not from every key a release named:
//   - A direct upload before v0.31.0 (format 2.1 and before) recorded each
//     file's full object key, "<prefix>/<path>", so its keys are never joined
//     with the prefix, even one shaped like a relative chunk key. They have no
//     other key.
//   - balance --execute from v0.42.0 until #1637 wrote each chunk it made where
//     the resolution of that time named it (PriorObjectKey). Only balance names
//     a chunk "chunk-rebalance-<n>", and it records the chunk's relative key,
//     so only such a chunk has that key.
//   - An uploader before v0.16.0 (format 2.0 and before) recorded the Location
//     the server returned. AWS returns a URL, which every resolution reads
//     alike, but a server that returns a bucket-qualified path without its
//     scheme left "uploads/<key>" for a chunk at <key> at the root of a bucket
//     named "uploads". The format version can't tell such a writer from the
//     v0.16.0 to v0.24.x ones, so the chunks of every manifest before format
//     2.1 at a bucket root keep that key.
//   - A sync before #1012 stored a chunked archive's chunks under "p//uploads/…"
//     (LegacySlashedKey).
//   - A direct upload before #2052 stored its files under the prefix as
//     path.Join cleaned it, "x/y/uploads/<id>/files/…" for x//y, which only
//     the entry that records such a key can say (cleanedFileKey). They have no
//     other key.
//   - A release before v0.44.0 stored an upload to s3://b//p under the prefix
//     "/p" it recorded (IsRootedPrefix, #2132), and its sync one to
//     s3://b//p/ under "/p/" (#2545), so a manifest that records such a
//     prefix, read from p, is read as stored (rootedKey). Its keys' other
//     key is the one without the slashes, and its others' the one with them
//     (rootedTwin).
//   - Such a release stored a direct upload's files to s3://b//x//y with
//     path.Join, which kept the leading slash and collapsed the "//", at
//     "/x/y/uploads/<id>/…" (rootedCleanedPrefix, #2143). Such a key, which
//     only the entry that records it can say (cleanedFileKey), is read as
//     stored too, and its other key is the one without the slash, under the
//     prefix as path.Join cleaned it.
type ObjectKeys struct {
	recordedPrefix, readPrefix, bucket string
	// rooted is the recorded prefix, "/p" or "/p/", when it is rooted
	// (IsRootedPrefix) and the manifest is read from p; "" otherwise. rootedCleaned is that
	// prefix as path.Join cleaned it into a direct file's key, "/x/y" for
	// "/x//y" (rootedCleanedPrefix), "" when it cleans to itself.
	rooted, rootedCleaned string
	// cleanedTwin maps the key of each file of cleaned that is under
	// rootedCleaned, or under it without its leading slash, to its other
	// spelling (rootedTwin, #2143).
	cleanedTwin map[string]string
	// allFull is whether every file key is a full key (fullKeys), and full
	// holds those keys of a merged chain's files that are.
	allFull bool
	full    map[string]bool
	// prior maps the key of each chunk that may be at its PriorObjectKey to
	// that key.
	prior map[string]string
	// cleaned holds the file keys a direct upload before #2052 stored under
	// its prefix as path.Join cleaned it (cleanedFileKey), and outside the
	// object keys of those of them that are outside the prefix the manifest is
	// read from (InCleanedPrefix), and ownShaped those of outside that name
	// an upload's own object (OwnObjectInCleanedPrefix).
	cleaned, outside, ownShaped map[string]bool
	// compactedRoot holds those of outside that are a compacted version's
	// files of the uploads a prune merged into it (CompactedRootFile,
	// #2689), and unchecked the keys those files resolve to under the
	// prefix as typed when its read couldn't check them, each with why
	// (CompactedRootErr).
	compactedRoot map[string]bool
	unchecked     map[string]error
	// recordedIn maps each key of an entry recorded under another prefix
	// than recordedPrefix, or in another bucket than bucket, as a merged
	// chain's older version may be (entryPrefix, #2151), to its own. The
	// first entry of a key says.
	recordedIn map[string]entryPrefix
}

// NewObjectKeys returns where the objects m records are when m is read from
// readPrefix. It reads m as it is then: an entry added or changed later is
// resolved as ResolveObjectKeyAt resolves it.
//
// #2151: each entry is resolved against the prefix its own version records
// (entryPrefix), and re-rooted from it at readPrefix, as that version read
// on its own is. A merged chain takes the newest version's prefix, so a
// version built on a copy of its parent at another prefix read the parent's
// file keys, which name the prefix the parent was written under, under the
// new one: at y/x/uploads/<id>/files/… for a parent written under x and
// read from y, where nothing was written. And against the bucket its own
// version records: a key qualified with a bucket, as an uploader before
// v0.16.0 recorded one, is stripped of that version's bucket, not of the
// newest's, which a copy of the chain to another bucket records.
func NewObjectKeys(m *Manifest, readPrefix string) *ObjectKeys {
	k := &ObjectKeys{recordedPrefix: m.Prefix, readPrefix: readPrefix, bucket: m.Bucket, allFull: fullKeys(m)}
	if IsRootedPrefix(m.Prefix) && !m.readUnrooted && NormalizePrefix(readPrefix) == NormalizePrefix(m.Prefix) {
		k.rooted, k.rootedCleaned = m.Prefix, rootedCleanedPrefix(m.Prefix)
	}
	note := func(key string, in entryPrefix) {
		if _, seen := k.recordedIn[key]; key == "" || !in.set || seen {
			return
		}
		if k.recordedIn == nil {
			k.recordedIn = map[string]entryPrefix{}
		}
		k.recordedIn[key] = in
	}
	for i := range m.Files {
		note(m.Files[i].S3Key, m.Files[i].recordedIn)
	}
	for i := range m.Chunks {
		note(m.Chunks[i].S3Key, m.Chunks[i].recordedIn)
	}
	shared, sharedDup := sharedAncestorKeys(m), sharedDuplicateKeys(m)
	for i := range m.Files {
		f := &m.Files[i]
		if f.fullKey && f.S3Key != "" {
			if k.full == nil {
				k.full = map[string]bool{}
			}
			k.full[f.S3Key] = true
		}
		// #2052, #2088 review H1: judged by the version that recorded it.
		// #2689: or a compacted version's of an upload a prune merged into
		// it, as its read judged, unless another entry records its key too
		// (sharedAncestorKeys, review round 8). #2745: or a --enable-dedup
		// duplicate's of another file of its own upload, by its SHA-256,
		// unless an entry with no binding records its key too
		// (sharedDuplicateKeys, #2775 review).
		dup := (f.dupKey || ownDuplicateKey(m, f)) && !sharedDup[f.S3Key]
		if f.cleanedKey || dup || (f.ancestorKey && !shared[f.S3Key]) || cleanedFileKey(m, f) {
			if k.cleaned == nil {
				k.cleaned, k.outside, k.ownShaped = map[string]bool{}, map[string]bool{}, map[string]bool{}
			}
			k.cleaned[f.S3Key] = true
			key, rc := k.Key(f.S3Key), k.rootedCleaned
			switch {
			case rc != "" && strings.HasPrefix(key, rc+"/"):
				// #2143: read as stored, rooted (rootedKey). The root is
				// in the uploads/ tree of the upload a release before
				// v0.44.0 stored for s3://b//x/y, as H1 has it of x/y's.
				k.noteCleanedTwin(key, key[1:])
				k.outside[key] = true
				if ownObjectShaped(rc, key) {
					k.ownShaped[key] = true
				}
			case key == strings.TrimLeft(f.S3Key, "/"):
				k.outside[key] = true
				if rc != "" && strings.HasPrefix(key, rc[1:]+"/") {
					k.noteCleanedTwin(key, "/"+key) // #2143
				}
				if ownObjectShaped(cleanedPrefix(k.prefixOf(f.S3Key)), key) { // #2088 review, R2
					k.ownShaped[key] = true
				}
			}
			// #2689 review, 3: a file of an upload a prune merged into a
			// compacted version is read there, but never acted on
			// (CompactedRootFile).
			if f.ancestorKey && k.outside[key] {
				if k.compactedRoot == nil {
					k.compactedRoot = map[string]bool{}
				}
				k.ownShaped[key], k.compactedRoot[key] = true, true
			}
		}
		// #2689 review round 2: one whose read couldn't check it isn't read
		// there; the error goes with the key it resolves to as typed.
		if f.ancestorErr != nil {
			if k.unchecked == nil {
				k.unchecked = map[string]error{}
			}
			k.unchecked[k.Key(f.S3Key)] = f.ancestorErr
		}
	}
	for i := range m.Chunks {
		c := &m.Chunks[i]
		rec, bucket := k.recordedAt(c.S3Key)
		if c.S3Key == "" || !mayBeAtPriorKey(c, m.Version, rec) {
			continue
		}
		if _, ok := k.rootedKey(c.S3Key); ok {
			continue // where the release that recorded it stored it (#2132)
		}
		key := k.Key(c.S3Key)
		if prior := rerootKey(rec, readPrefix, resolveBefore1637(rec, bucket, c.S3Key)); prior != key {
			if k.prior == nil {
				k.prior = map[string]string{}
			}
			k.prior[key] = prior
		}
	}
	return k
}

// fullKeys reports whether every file key m records is a full object key: m
// is a direct upload before v0.31.0, format 2.1 and before (ObjectKeys).
func fullKeys(m *Manifest) bool {
	return m.IsDirectUpload() && !manifestAtLeast(m.Version, 2, 2)
}

// rebalancedChunkName is how balance --execute names the chunks it makes:
// "chunk-rebalance-<id>.tar.zst", or ".tar" when uncompressed.
const rebalancedChunkName = "chunk-rebalance-"

// mayBeAtPriorKey reports whether a release may have stored chunk c, of a
// manifest of format version manifestVersion that records recordedPrefix, at
// the key the resolution before #1637 named for it (ObjectKeys): c is a chunk
// balance made, recorded by its relative key, or a chunk at a bucket root
// recorded by a key that isn't relative or a URL before format 2.1.
func mayBeAtPriorKey(c *ChunkEntry, manifestVersion, recordedPrefix string) bool {
	// #1966 review, N3: a chunk balance made (IsRebalanceChunkKey), recorded
	// by its relative key, as balance records it. One recorded scoped under
	// the prefix, as a relocated read re-roots it, is read at that key only.
	if isRelativeChunkKey(c.S3Key) && IsRebalanceChunkKey(recordedPrefix, "", c.S3Key) {
		return true
	}
	key := strings.TrimLeft(c.S3Key, "/")
	return strings.Trim(recordedPrefix, "/") == "" && !manifestAtLeast(c.WriterVersion(manifestVersion), 2, 1) &&
		stripURLScheme(key) == key && !isRelativeChunkKey(key)
}

// Key returns the object key of s3Key, one of the manifest's ChunkEntry or
// FileEntry S3Keys.
//
// #2052: a direct file a release before it stored under the prefix as
// path.Join cleaned it, which only that file's entry can say
// (cleanedFileKey), is read at the key it records, and moves with the
// manifest's other keys when the manifest is read from another prefix.
// ResolveObjectKey scoped it under the prefix again, at x//y/x/y/uploads/…,
// which was never written: such an upload couldn't be restored, verified or
// deleted.
//
// #2151: every key is resolved against the prefix and bucket its entry was
// recorded under (recordedAt). A rooted view's key is read as stored first
// (rootedKey, #2132): an older version from another bucket carries its own
// entry fields while the view is rooted, and resolving it by them first
// would drop the rooted reading.
func (k *ObjectKeys) Key(s3Key string) string {
	if key, ok := k.rootedKey(s3Key); ok {
		return key
	}
	recorded, bucket := k.recordedAt(s3Key)
	if k.cleaned[s3Key] {
		key := strings.TrimLeft(s3Key, "/")
		if rec, at := strings.Trim(recorded, "/"), strings.Trim(k.readPrefix, "/"); rec != at {
			return joinPrefix(at, strings.TrimPrefix(key, cleanedPrefix(rec)+"/"))
		}
		return key
	}
	if k.allFull || k.full[s3Key] {
		return rerootKey(recorded, k.readPrefix, resolveFullKey(recorded, bucket, s3Key))
	}
	return ResolveObjectKeyAt(recorded, k.readPrefix, bucket, s3Key)
}

// recordedAt returns the prefix and bucket the entry whose key is s3Key was
// recorded under: its own version's (entryPrefix, #2151), or the
// manifest's.
func (k *ObjectKeys) recordedAt(s3Key string) (prefix, bucket string) {
	if p, ok := k.recordedIn[s3Key]; ok {
		return p.prefix, p.bucket
	}
	return k.recordedPrefix, k.bucket
}

// prefixOf returns the prefix the entry whose key is s3Key was recorded
// under (recordedAt).
func (k *ObjectKeys) prefixOf(s3Key string) string {
	prefix, _ := k.recordedAt(s3Key)
	return prefix
}

// rootedKey returns the key a release before v0.44.0 stored the object s3Key
// names at, for a manifest it wrote for s3://b//p, read from p (#2132): it
// joined a relative chunk key to the prefix it recorded, "/p/uploads/<id>/…",
// or "/p//uploads/<id>/…" for the "/p/" its sync recorded for s3://b//p/
// (#2545), and recorded a direct file's key as it stored it, under "/p/". ok is false
// for any other key, which is resolved as every other manifest's is, and for
// a manifest whose prefix isn't rooted. ResolveObjectKey drops the leading
// slash, which names another object: such an upload couldn't be restored,
// verified or deleted.
//
// #2143: so did such a release record a direct file's key for s3://b//x//y
// as it stored it, under the prefix path.Join cleaned, "/x/y/" (rootedCleaned).
// The key was read without the slash, as a file a direct upload before
// #2052 stored under x/y (cleanedFileKey), where nothing was written. Only
// an entry that records such a key, s3Key among cleaned, is read there.
func (k *ObjectKeys) rootedKey(s3Key string) (key string, ok bool) {
	switch {
	case k.rooted == "":
		return "", false
	case isRelativeChunkKey(s3Key):
		return k.rooted + "/" + s3Key, true
	case strings.HasPrefix(s3Key, k.rooted+"/") && !strings.HasPrefix(s3Key, k.rooted+"//"):
		return s3Key, true
	case k.rootedCleaned != "" && k.cleaned[s3Key] && strings.HasPrefix(s3Key, k.rootedCleaned+"/"):
		return s3Key, true
	}
	return "", false
}

// noteCleanedTwin records twin as the other spelling of key, a direct file's
// key in the prefix path.Join cleaned, of a manifest whose prefix is rooted
// (cleanedTwin, #2143).
func (k *ObjectKeys) noteCleanedTwin(key, twin string) {
	if k.cleanedTwin == nil {
		k.cleanedTwin = map[string]string{}
	}
	k.cleanedTwin[key] = twin
}

// rootedTwin returns the other spelling of key, an object key of a manifest
// whose prefix is rooted (rootedKey): "p/…" for "/p/…", and "/p/…" for
// "p/…". An object that a release since v0.44.0 wrote for such a manifest,
// as a balance or a resume does, is at the key without the slash, and a key
// a relocated read re-roots names it without one. ok is false for a key
// under neither, and for a manifest whose prefix isn't rooted. For one that
// records "/p/" (#2545), "/p//…" and "p/…" are each other's twins: the
// key without the slashes is under the prefix as every release since
// v0.44.0 writes it.
//
// #2143: a direct file's key in the prefix path.Join cleaned has its other
// spelling there, "x/y/…" for "/x/y/…" and "/x/y/…" for "x/y/…", under
// "/x//y" (cleanedTwin).
func (k *ObjectKeys) rootedTwin(key string) (twin string, ok bool) {
	if k.rooted == "" {
		return "", false
	}
	if t, found := k.cleanedTwin[key]; found {
		return t, true
	}
	p := NormalizePrefix(k.rooted)
	if rest, found := strings.CutPrefix(key, k.rooted+"/"); found && rest != "" {
		return p + "/" + rest, true
	}
	if rest, found := strings.CutPrefix(key, p+"/"); found && rest != "" && !strings.HasPrefix(rest, "/") {
		return k.rooted + "/" + rest, true
	}
	return "", false
}

// RootedTwin is rootedTwin, for a reader outside the package: the other
// spelling of key, an object key of a manifest read rooted (#2132), and ok
// false for any other. delete removes an object at either (#2141).
func (k *ObjectKeys) RootedTwin(key string) (twin string, ok bool) {
	return k.rootedTwin(key)
}

// PriorObjectKey returns the key the resolution before #1637 named for the
// chunk whose object key is key, when a release may have stored the chunk
// there (ObjectKeys); ok is false otherwise. It is computed from the key the
// manifest records, so a key recorded already scoped under the prefix, which
// that resolution read as it is, has none.
func (k *ObjectKeys) PriorObjectKey(key string) (prior string, ok bool) {
	prior, ok = k.prior[key]
	return prior, ok
}

// InCleanedPrefix reports whether key, an object key Key returned, is a
// direct file's that a release before #2052 stored under the prefix as
// path.Join cleaned it (cleanedFileKey), outside the prefix the manifest is
// read from. #2088 review, H1: the root it is in, "<cleaned>/uploads/<id>/",
// is in the uploads/ tree of another dataset, the one at the cleaned prefix,
// and a manifest's upload ID isn't bound to where it is read from: a manifest
// planted at x//y/uploads/<id>/ can claim the ID and paths of an upload at
// x/y. So delete, prune and lifecycle act on such a key only when no manifest
// is stored in that root (StoredUploads.Holding), as they act on a chunk's
// PriorObjectKey. A real upload's root there holds only its files: its
// manifest is under the prefix as typed.
//
// #2143: so is a file's key that a release before v0.44.0 stored under that
// prefix rooted, "/x/y/uploads/<id>/…" for a manifest that records "/x//y",
// read from x//y (rootedKey): the root it is in is in the uploads/ tree of
// the upload such a release stored for s3://b//x/y.
func (k *ObjectKeys) InCleanedPrefix(key string) bool {
	return k.outside[key]
}

// OwnObjectInCleanedPrefix reports whether key, one InCleanedPrefix reports,
// has the shape of an upload's own object in the root it is in, a chunk's or
// a manifest's, not a file's (#2088 review, R2): a direct upload from v0.31.0
// to v0.43.x stored each file at "<cleaned>/uploads/<id>/<path>", so an entry
// can name any object of the root by the path it claims. Holding guards such
// a key only once the upload stored there has saved a manifest, and a chunked
// upload stores chunks before its first partial manifest (#1691). Delete,
// prune and lifecycle never act on such a key: it is kept, as one another
// upload may own.
//
// #2689 review, 3: so is each CompactedRootFile.
func (k *ObjectKeys) OwnObjectInCleanedPrefix(key string) bool {
	return k.ownShaped[key]
}

// CompactedRootFile reports whether key, one InCleanedPrefix reports, is a
// file of an upload a prune before v0.52.0 merged into the version it
// compacted, the dataset's root or a version between it and that one, read
// where a direct upload before #2052 stored it, in the upload's root in the
// uploads/ tree under the prefix as path.Join cleaned it, when no dataset is
// stored at that prefix (#2689). Such a prune merged the entries of the
// versions it removed into the version it compacted and removed their
// manifests, so only that version names their files. #2689 review round 4:
// those of a version between were read under the prefix as typed, where
// nothing was stored, as only the root's were bound.
//
// The dataset ID that ties the version to those uploads isn't bound to
// where the manifest is read from: a manifest planted under the prefix as
// typed, by a writer that may write nowhere else, can claim any such root,
// name its files, and be deleted by its writer, while the real compacted
// version still reads them (#2689 review, 3). So OwnObjectInCleanedPrefix
// reports each one too, and delete, prune and lifecycle keep it, and say so.
func (k *ObjectKeys) CompactedRootFile(key string) bool {
	return k.compactedRoot[key]
}

// CompactedRootErr returns why the read of the manifest couldn't tell
// whether the file of an upload a prune merged into a compacted version
// whose key is key, as it resolves under the prefix as typed, is its
// dataset's: the listing of the cleaned prefix's uploads/ trees failed
// (#2689 review, 2). It names that listing, and the permission that lets it
// run. Restore, browse, verify, download, restore jobs download and shell
// refuse such a file with it. The file isn't a CompactedRootFile (#2689
// review round 2), so a reader that doesn't ask reads it under the prefix
// as typed, where nothing was stored, as v0.54.0 did, and never where its
// upload stored it. It is nil for any other key.
func (k *ObjectKeys) CompactedRootErr(key string) error {
	return k.unchecked[key]
}

// Alternates returns the other keys the object whose key is key may be stored
// at, in the order the readers try them: its LegacySlashedKey (#1105), then its
// PriorObjectKey (#1637), then, for a manifest whose prefix is rooted, its
// rootedTwin (#2132).
func (k *ObjectKeys) Alternates(key string) []string {
	var alts []string
	if legacy, ok := LegacySlashedKey(k.readPrefix, key); ok {
		alts = append(alts, legacy)
	}
	if prior, ok := k.prior[key]; ok && !slices.Contains(alts, prior) {
		alts = append(alts, prior)
	}
	if twin, ok := k.rootedTwin(key); ok && !slices.Contains(alts, twin) {
		alts = append(alts, twin)
	}
	return alts
}

// UnrecordableFullKeys returns the paths of m's files whose keys are full keys
// (ObjectKeys) that m, written as it is, would no longer read as full keys and
// would resolve to another object: a file a direct upload before v0.31.0
// stored under a prefix such as "uploads", at a path shaped like a relative
// chunk key. A merged chain knows which of its files those are in memory
// only, so a manifest written from it, as prune's compaction writes one, must
// not record these.
func UnrecordableFullKeys(m *Manifest) []string {
	if fullKeys(m) {
		return nil // read back, every file key is a full key again
	}
	var paths []string
	for i := range m.Files {
		f := &m.Files[i]
		if f.fullKey && f.S3Key != "" && resolveFullKey(m.Prefix, m.Bucket, f.S3Key) != ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key) {
			paths = append(paths, f.Path)
		}
	}
	return paths
}

// ReadAtAlternates runs op, a request for the object that resolved to key,
// and when it fails as a request for a missing object does, runs it at each of
// alts in turn (ObjectKeys.Alternates). It returns op's first success and the
// key it succeeded at.
//
// S3 answers a request for a missing object NotFound, or AccessDenied when the
// caller lacks s3:ListBucket, so either sends op on to alts (#1637): an object
// an earlier release stored at another key is found with or without that
// permission. An alternate that fails with NotFound or AccessDenied is passed
// over: the object is not there, or not there for this caller. When none
// succeeds, the first alternate that failed otherwise is the error, after an
// AccessDenied at key when there was one (#1691): the denial is then the
// likelier cause, and is what errors.Is and errors.As find first. Failing
// that, a NotFound at key is returned naming every key tried, and an
// AccessDenied at key is returned as it is.
func ReadAtAlternates[T any](key string, alts []string, op func(key string) (T, error)) (T, string, error) {
	var none T
	out, err := op(key)
	if err == nil {
		return out, key, nil
	}
	if len(alts) == 0 || !isNotFound(err) && !isAccessDenied(err) {
		return none, "", err
	}
	var altErr error
	for _, alt := range alts {
		got, aerr := op(alt)
		switch {
		case aerr == nil:
			return got, alt, nil
		case isNotFound(aerr), isAccessDenied(aerr):
		case altErr == nil:
			altErr = fmt.Errorf("%q (not at %q): %w", alt, key, aerr)
		}
	}
	switch {
	case altErr != nil && isAccessDenied(err):
		return none, "", fmt.Errorf("%w; and %w", err, altErr)
	case altErr != nil:
		return none, "", altErr
	case !isNotFound(err):
		return none, "", err
	}
	quoted := make([]string, len(alts))
	for i, alt := range alts {
		quoted[i] = strconv.Quote(alt)
	}
	return none, "", fmt.Errorf("%w (at %q, and not at %s either)", err, key, strings.Join(quoted, " or "))
}

// getStoredObject runs in, a GetObject for a key resolved by keys, at that
// key or, when it misses there, at the first of the key's Alternates that
// holds the object (ReadAtAlternates). Every restore and deep-verify read goes
// through here, so they agree on where an object is.
func getStoredObject(ctx context.Context, c S3Downloader, in *s3.GetObjectInput, keys *ObjectKeys) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	out, _, err := ReadAtAlternates(key, keys.Alternates(key), func(k string) (*s3.GetObjectOutput, error) {
		req := *in
		req.Key = aws.String(k)
		return c.GetObject(ctx, &req)
	})
	return out, err
}

// UploadRootsOf returns the roots of the uploads that key may be an object
// of, the deepest first: "<p>/uploads/<id>/" and its pre-#1012 form
// (UploadsPrefixes) for each "uploads" segment of key that an upload ID and a
// name follow. An object at a PriorObjectKey can be in another upload's root:
// under the prefix "uploads", the prior key of "uploads/uploads/<id>/…" is
// "uploads/<id>/…", where the same upload copied to the bucket root stores its
// objects.
//
// #2143: for a key with a leading slash, also the roots a release before
// v0.44.0 stored a manifest in with that slash, which are neither:
// "/x/y/uploads/<id>/", for an upload to s3://b//x/y, and
// "/x/y//uploads/<id>/", for one to s3://b//x/y//, which recorded the prefix
// "/x/y/" (it trimmed one trailing slash). Each is the root of a file such
// a release stored for s3://b//x//y (ObjectKeys.InCleanedPrefix).
func UploadRootsOf(key string) []string {
	var roots []string
	for i := len(key) - len(uploadsDir); i >= 0; i-- {
		if !strings.HasPrefix(key[i:], uploadsDir) || i > 0 && key[i-1] != '/' {
			continue
		}
		id, name, ok := strings.Cut(key[i+len(uploadsDir):], "/")
		if !ok || id == "" || name == "" {
			continue
		}
		bases := UploadsPrefixes(key[:i])
		if strings.HasPrefix(key, "/") {
			bases = append(bases, key[:i]+uploadsDir)
			if p := strings.TrimSuffix(key[:i], "/"); NormalizePrefix(p) != "" {
				bases = append(bases, p+"//"+uploadsDir)
			}
		}
		for _, up := range bases {
			if root := up + id + "/"; !slices.Contains(roots, root) {
				roots = append(roots, root)
			}
		}
	}
	return roots
}

// StoredUploads says whether an object is in the root of an upload whose
// manifest is stored there, with a LIST of each root it looks at, once. It is
// safe for concurrent use, so workers can share one and its cache (#1691): a
// root that several ask about at once is listed once, and they wait for it.
// A LIST that failed isn't kept; the next to ask lists again.
type StoredUploads struct {
	c      s3.ListObjectsV2APIClient
	bucket string

	mu    sync.Mutex
	roots map[string]*rootListing
}

// rootListing is the LIST of one root: held and err are set before done is
// closed.
type rootListing struct {
	done chan struct{}
	held bool
	err  error
}

// NewStoredUploads returns a StoredUploads that lists bucket with c.
func NewStoredUploads(c s3.ListObjectsV2APIClient, bucket string) *StoredUploads {
	return &StoredUploads{c: c, bucket: bucket, roots: map[string]*rootListing{}}
}

// Holding returns the root of an upload that key is in (UploadRootsOf) and
// whose manifest is stored there, final or partial, plaintext or encrypted:
// an object directly in the root with a manifest object's name
// (IsManifestObjectName). It returns "" when key is in no such root.
//
// #2169: any object named "manifest.…" there counted, so a file of a direct
// upload named so, such as src/vendor/uploads/v1/manifest.txt, made the
// upload root it is in, …/files/src/vendor/uploads/v1/, another upload's,
// whose objects a resume's sweep and reconcile left unbooked. A name no
// manifest object has doesn't count now.
//
// An object at a PriorObjectKey that is in such a root may be that upload's,
// such as the same upload's copy at the bucket root, so delete, prune and
// balance leave it in place (#1637).
//
// A root counts from its upload's first manifest object on: an upload still
// writing its first chunks into a root, before it saves its first partial
// manifest there, is not seen (#1691). The window is narrow. A prior key
// exists only for a chunk balance made and for a chunk stored at a bucket
// root before format 2.1 (mayBeAtPriorKey), and it is in another upload's
// root only when that upload is the same one copied, or written, there: an
// object at the prior key would have to arrive between the copy's first chunk
// and its first manifest, while the original is balanced, deleted or pruned.
func (s *StoredUploads) Holding(ctx context.Context, key string) (string, error) {
	for _, root := range UploadRootsOf(key) {
		held, err := s.holds(ctx, root)
		if err != nil {
			return "", err
		}
		if held {
			return root, nil
		}
	}
	return "", nil
}

// Holds reports whether root, an upload's root, "<base>/uploads/<id>/",
// holds a manifest object directly, final or partial (IsManifestObjectName),
// by the LIST Holding makes of it, shared with Holding's cache. Unlike
// Holding, it asks root alone, not the other spellings of it UploadRootsOf
// gives: lifecycle tag-existing asks whether a rooted root of an upload whose
// manifest is read elsewhere holds one (#2777 review, round 3).
func (s *StoredUploads) Holds(ctx context.Context, root string) (bool, error) {
	return s.holds(ctx, root)
}

// holds reports whether root has a manifest object directly in it, listing
// it at most once at a time, and once for good when the LIST succeeds.
func (s *StoredUploads) holds(ctx context.Context, root string) (bool, error) {
	s.mu.Lock()
	l, listed := s.roots[root]
	if !listed {
		l = &rootListing{done: make(chan struct{})}
		s.roots[root] = l
	}
	s.mu.Unlock()
	if listed {
		select {
		case <-l.done:
			return l.held, l.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}

	p := root + manifestNamePrefix
	held, err := s.listsManifest(ctx, root)
	if err != nil {
		l.err = fmt.Errorf("list s3://%s/%s: %w", s.bucket, p, err)
		s.mu.Lock()
		delete(s.roots, root)
		s.mu.Unlock()
	} else {
		l.held = held
	}
	close(l.done)
	return l.held, l.err
}

// listsManifest reports whether a LIST of root's objects whose names start
// "manifest." finds one with a manifest object's name (#2169). It reads
// page after page until it does, as names such as manifest.a.txt sort
// before manifest.json.gz. A page that says more follow but gives no new
// token to read them by is an error, so the root is checked again, not
// taken as holding none. #2433 review, N1: so is one that gives a token but
// says nothing of whether more follow, which a store that breaks S3's
// contract may send: it is read as more following. One that says none
// follow ends the listing, whatever token it gives.
func (s *StoredUploads) listsManifest(ctx context.Context, root string) (bool, error) {
	in := &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(root + manifestNamePrefix),
		Delimiter: aws.String("/"), MaxKeys: aws.Int32(1000)}
	seen := map[string]bool{}
	for {
		out, err := s3list.ListObjectsV2(ctx, s.c, in)
		if err != nil {
			return false, err
		}
		for _, o := range out.Contents {
			if name, ok := strings.CutPrefix(aws.ToString(o.Key), root); ok && IsManifestObjectName(name) {
				return true, nil
			}
		}
		token := aws.ToString(out.NextContinuationToken)
		if more := out.IsTruncated; more != nil && !*more || more == nil && token == "" {
			return false, nil
		}
		if token == "" || seen[token] {
			return false, errors.New("S3 said more objects follow, but gave no new continuation token to list them by")
		}
		seen[token] = true
		in.ContinuationToken = aws.String(token)
	}
}

// manifestNamePrefix starts the name of every manifest object of an upload:
// ManifestFileName, EncryptedManifestFileName, the partial manifests, their
// compressed forms, and a compaction's backup of one.
const manifestNamePrefix = "manifest."

// IsManifestObjectName reports whether name, an object's directly in an
// upload's root, is a name one of an upload's manifest objects may have
// (#2169):
// it starts "manifest." and has "json" among its dot-separated parts. Every
// name a release of CargoShip has stored a manifest object at has: the final
// manifests, ManifestFileName and EncryptedManifestFileName, plain and
// compressed, the partial ones, PartialManifestFileNameGZ and
// PartialEncryptedManifestFileNameGZ, and a compaction's backup,
// ManifestFileNameGZ+CompactionBackupSuffix. A manifest is JSON, so a name a
// later release gives one most likely has it too, which an older release
// then still takes for a manifest's. A file a direct upload stored as
// manifest.txt, manifest.yaml or manifest.webmanifest isn't one; a file
// named exactly like a manifest object, such as a web app's manifest.json,
// still counts as one, which errs toward leaving objects in place, as every
// such object did before #2169.
func IsManifestObjectName(name string) bool {
	rest, ok := strings.CutPrefix(name, manifestNamePrefix)
	return ok && !strings.Contains(rest, "/") && slices.Contains(strings.Split(rest, "."), "json")
}

// stripURLScheme removes a leading scheme://host/ from an S3 key stored as a
// full URL. Only a "://" in true scheme position counts: S3 permits ':' in
// object keys, so matching "://" anywhere would mangle a legitimate key (a file
// named "weird://name.txt"). Looped, re-trimming each pass, so a doubly-wrapped
// URL can't leave a scheme behind. Found by FuzzResolveObjectKey.
func stripURLScheme(key string) string {
	for {
		i := strings.Index(key, "://")
		if i <= 0 || !isURLScheme(key[:i]) {
			return key
		}
		rest := key[i+3:]
		slash := strings.Index(rest, "/")
		if slash < 0 {
			return ""
		}
		key = strings.TrimLeft(rest[slash+1:], "/") // drop host, keep path
	}
}

// isURLScheme reports whether s is a plausible URI scheme per RFC 3986:
// ALPHA *( ALPHA / DIGIT / "+" / "-" / "." ). Anything else preceding a "://"
// is part of an object key, not a scheme.
func isURLScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
			// always allowed
		case i == 0:
			return false // must start with a letter
		case c >= '0' && c <= '9', c == '+', c == '-', c == '.':
			// allowed after the first character
		default:
			return false
		}
	}
	return true
}

// objectKey resolves a chunk key against the prefix the manifest was read from
// (SetPrefix), or else the one it records.
func (dv *DeepVerifier) objectKey(chunkKey string) string {
	return dv.objectKeys().Key(chunkKey)
}

// objectKeys returns where the manifest's objects are, read from readPrefix.
func (dv *DeepVerifier) objectKeys() *ObjectKeys {
	dv.keysMu.Lock()
	defer dv.keysMu.Unlock()
	if dv.keys == nil || dv.keys.readPrefix != dv.readPrefix() {
		dv.keys = NewObjectKeys(dv.manifest, dv.readPrefix())
	}
	return dv.keys
}

// readPrefix is the prefix object keys resolve under: SetPrefix's, else the
// manifest's.
func (dv *DeepVerifier) readPrefix() string {
	if dv.prefixSet {
		return dv.prefix
	}
	return dv.manifest.Prefix
}

// getObject fetches the object the manifest key s3Key names, at a legacy
// location if need be (getStoredObject).
func (dv *DeepVerifier) getObject(ctx context.Context, s3Key string) (*s3.GetObjectOutput, error) {
	return getStoredObject(ctx, dv.s3Client, &s3.GetObjectInput{
		Bucket: aws.String(dv.objectBucket()),
		Key:    aws.String(dv.objectKey(s3Key)),
	}, dv.objectKeys())
}

// verifiableWithSHA256 reports whether the manifest's checksum algorithm is
// exactly the sha256 deep-verify recomputes. Unlike the restore path
// (canRecomputeChecksum), an empty algorithm is NOT treated as a sha256 default
// here: it marks a pre-capture manifest whose contents are honestly
// Unverifiable. A non-empty unknown/tampered algorithm is likewise not
// verifiable and must be reported Unverifiable rather than a silent pass
// (CSH-SEC-005).
func (dv *DeepVerifier) verifiableWithSHA256() bool {
	return dv.manifest.ChecksumAlgorithm == ChecksumAlgorithmSHA256
}

// chunkProof decides whether a chunk object is provably the bytes the manifest
// recorded for it, from digests already in the manifest, as the object streams
// through it (it is an io.Writer). VerifyFiles uses it to decide whether a file
// lacking its own checksum is nonetheless covered (#713), without holding the
// object (#1034).
//
// The bar is deliberately the same one verifyChunk applies, so a file is never
// reported covered by a chunk that chunk-level verification would reject:
//
//   - a recorded whole-object checksum must match the object's hash, OR
//   - the chunk must carry a frame index in which EVERY frame has a checksum,
//     the frames must tile the object, and each frame's bytes must hash to its
//     recorded checksum.
//
// A frame index with any checksum-less frame is rejected: those bytes are
// unverified, so files sitting in them are not covered. Frame-level coverage is
// decided up front rather than read off the streaming verifier afterwards,
// because frameStreamVerifier.hashing advances with each frame and ends up
// describing the frame AFTER the last one consumed.
type chunkProof struct {
	chunk  *ChunkEntry
	whole  hash.Hash            // set when the chunk records a whole-object checksum
	frames *frameStreamVerifier // set when every frame records a checksum
	n      int64                // bytes written
}

// newChunkProof returns the proof for chunk under the verifier's manifest
// (chunkProofFor).
func (dv *DeepVerifier) newChunkProof(chunk *ChunkEntry) *chunkProof {
	return chunkProofFor(chunk, dv.verifiableWithSHA256())
}

// chunkProofFor returns the proof for chunk, which proves nothing when algoOK
// is false (the manifest's checksum algorithm can't be recomputed, CSH-SEC-005)
// or the chunk records no digest that covers all of it (canProve). Restore
// checks a file with no checksum of its own by the same proof (#1167).
func chunkProofFor(chunk *ChunkEntry, algoOK bool) *chunkProof {
	p := &chunkProof{chunk: chunk}
	switch {
	case !algoOK:
	case chunk.Checksum != "":
		p.whole = sha256.New()
	case len(chunk.Frames) > 0:
		for i := range chunk.Frames {
			if chunk.Frames[i].Checksum == "" {
				return p
			}
		}
		p.frames = newFrameStreamVerifier(chunk.Frames, true)
	}
	return p
}

// Write implements io.Writer. It never fails.
func (p *chunkProof) Write(b []byte) (int, error) {
	p.n += int64(len(b))
	if p.whole != nil {
		_, _ = p.whole.Write(b)
	}
	if p.frames != nil {
		_, _ = p.frames.Write(b)
	}
	return len(b), nil
}

// canProve reports whether the chunk records a digest that covers all of it,
// so that proven can come out true.
func (p *chunkProof) canProve() bool { return p.whole != nil || p.frames != nil }

// proven reports the verdict, once the whole object has been written.
func (p *chunkProof) proven() bool {
	switch {
	case p.whole != nil:
		return hex.EncodeToString(p.whole.Sum(nil)) == p.chunk.Checksum
	case p.frames != nil:
		if validateFrameTiling(p.chunk.Frames, p.n) != nil {
			return false
		}
		// idx advances only on a frame that passed both magic and checksum, so a
		// fully-advanced index with no error means every frame was proven.
		return p.frames.err == nil && p.frames.idx == len(p.chunk.Frames)
	}
	return false
}

// verifyChunk fetches and hashes a single chunk object.
func (dv *DeepVerifier) verifyChunk(ctx context.Context, chunk *ChunkEntry) ChunkVerifyResult {
	cr := ChunkVerifyResult{ChunkID: chunk.ID, S3Key: chunk.S3Key, Expected: chunk.Checksum}

	// #522: a framed chunk records no whole-object checksum — its per-frame
	// checksums are the integrity. Verifiable if it has a whole-object checksum OR
	// a frame index (and a known checksum algorithm).
	// A pre-capture manifest (empty algorithm) and — CSH-SEC-005 — a non-empty
	// algorithm we cannot recompute (unknown/tampered) are both reported
	// Unverifiable rather than silently treated as verified.
	if (chunk.Checksum == "" && len(chunk.Frames) == 0) || !dv.verifiableWithSHA256() {
		cr.Status = ChunkVerifyUnverifiable
		return cr
	}

	output, err := dv.getObject(ctx, chunk.S3Key)
	if err != nil {
		cr.Status = ChunkVerifyMissing
		cr.Err = err.Error()
		if class, tier, archived := archivedObject(err); archived {
			cr.Status = ChunkVerifyArchived
			cr.Err = archivedDetail("chunk", chunk.S3Key, class, tier)
		}
		return cr
	}
	defer func() { _ = output.Body.Close() }()

	hasher := sha256.New()
	// #436/#439: when the chunk carries a frame index, verify in the same
	// streaming pass that the zstd frame magic appears at each recorded frame
	// offset AND that each frame's content checksum matches its bytes — no extra
	// download and no buffering of the (possibly large) object.
	var fv *frameStreamVerifier
	dst := io.Writer(hasher)
	if len(chunk.Frames) > 0 {
		algoOK := dv.verifiableWithSHA256()
		fv = newFrameStreamVerifier(chunk.Frames, algoOK)
		// #1427: decode each frame too, to check the uncompressed span the
		// random-access restore slices by. The checks above cover only the
		// compressed bytes.
		if chunkCompression(chunk.S3Key, dv.manifest.CompressionType) == "zstd" {
			if err := fv.decodeSpans(); err != nil {
				cr.Status = ChunkVerifyMismatch
				cr.Err = err.Error()
				return cr
			}
		}
		defer fv.close()
		dst = io.MultiWriter(hasher, fv)
	}
	n, err := io.Copy(dst, output.Body)
	if err != nil {
		cr.Status = ChunkVerifyMissing
		cr.Err = fmt.Sprintf("read object: %v", err)
		return cr
	}
	cr.SizeGot = n
	cr.Actual = hex.EncodeToString(hasher.Sum(nil))

	// #522: compare the whole-object hash only when one was recorded (unframed
	// chunks). Framed chunks (empty Checksum) are verified by their per-frame
	// checksums in the frame block below.
	if chunk.Checksum != "" && cr.Actual != chunk.Checksum {
		cr.Status = ChunkVerifyMismatch
		return cr
	}

	// #436/#439: the bytes matched; now confirm the frame index is well-formed —
	// frames tile the object contiguously, each begins with the zstd magic, and
	// each recorded per-frame checksum matches its bytes.
	if len(chunk.Frames) > 0 {
		if ferr := validateFrameTiling(chunk.Frames, n); ferr != nil {
			cr.Status = ChunkVerifyMismatch
			cr.Err = ferr.Error()
			return cr
		}
		// #1427: and their uncompressed spans tile the archive. Each frame's
		// size was checked against what it decodes to, in the stream.
		if ferr := validateFrameSpans(chunk.Frames); ferr != nil {
			cr.Status = ChunkVerifyMismatch
			cr.Err = ferr.Error()
			return cr
		}
		if fv.err != nil {
			cr.Status = ChunkVerifyMismatch
			cr.Err = fv.err.Error()
			return cr
		}
	}

	// #1334: the frame checks compare a digest only for a frame that records
	// one. A chunk is OK only when a recorded digest covers all of it, by the
	// rule its files are proven by (chunkProofFor); otherwise only its
	// structure was checked.
	if !chunkProofFor(chunk, true).canProve() {
		cr.Status = ChunkVerifyStructureOnly
		cr.Detail = structureOnlyDetail(chunk.Frames)
		return cr
	}

	cr.Status = ChunkVerifyOK
	return cr
}

// structureOnlyDetail explains a ChunkVerifyStructureOnly result for a chunk
// with these frames and no whole-object checksum.
func structureOnlyDetail(frames []FrameEntry) string {
	missing := 0
	for i := range frames {
		if frames[i].Checksum == "" {
			missing++
		}
	}
	if missing == len(frames) {
		return "structure checked, no checksum to compare"
	}
	return fmt.Sprintf("structure checked; %d of %d frames have no checksum to compare", missing, len(frames))
}

// countingReader counts the bytes read through it, so a tar walk can report the
// uncompressed offset of each entry's data for the archive_offset check (#436).
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// zstdFrameMagic is the 4-byte magic number that begins every zstd frame.
var zstdFrameMagic = []byte{0x28, 0xB5, 0x2F, 0xFD}

// frameStreamVerifier verifies a chunk object's frame index as the object
// streams through it (#436/#439): each frame must begin with the zstd magic, and
// — when the frame carries a checksum — its bytes must hash to that checksum. It
// consumes the frames in order, CompressedSize bytes each (they tile the object,
// which validateFrameTiling confirms separately), so it needs no buffering and
// tolerates arbitrary Write chunking. Frames are sorted by CompressedOffset.
//
// #1427: with decodeSpans, it also decodes each frame as it streams past and
// checks that it gives exactly the frame's recorded UncompressedSize, the span
// the random-access restore slices by.
type frameStreamVerifier struct {
	frames   []FrameEntry
	idx      int       // current frame
	consumed int64     // bytes of the current frame seen so far
	magic    []byte    // first up-to-4 bytes of the current frame
	h        hash.Hash // per-frame content hash (nil when algorithm unsupported)
	hashing  bool      // whether the current frame's checksum is being verified
	algoOK   bool      // manifest checksum algorithm is sha256 (or unset)
	err      error

	dec  *zstd.Decoder // decodes each frame, when decodeSpans was called
	span *frameSpan    // the current frame's decode
}

// decodeSpans makes the verifier decode each frame and check its uncompressed
// size (#1427). The caller must call close.
func (w *frameStreamVerifier) decodeSpans() error {
	dec, err := zstdlimit.NewReader(nil, zstd.WithDecoderConcurrency(1)) // #2303
	if err != nil {
		return fmt.Errorf("zstd reader: %w", err)
	}
	w.dec = dec
	return nil
}

// close stops a frame decode still running and releases the decoder.
func (w *frameStreamVerifier) close() {
	if w.span != nil {
		_, _ = w.span.finish()
		w.span = nil
	}
	if w.dec != nil {
		w.dec.Close()
	}
}

// errSpanDone tells a frameSpan's writer that its decoder stopped reading.
var errSpanDone = errors.New("frame decode finished")

// frameSpan decodes one frame's compressed bytes as they are written to it,
// and counts what they decode to, reading at most limit+1 bytes: enough to
// know the frame decodes to more than limit (#1427).
type frameSpan struct {
	pw   *io.PipeWriter
	done chan struct{}
	n    int64
	err  error
}

// startFrameSpan starts decoding a frame with dec, which it holds until
// finish returns.
func startFrameSpan(dec *zstd.Decoder, limit int64) *frameSpan {
	pr, pw := io.Pipe()
	s := &frameSpan{pw: pw, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		if err := dec.Reset(pr); err != nil {
			s.err = err
		} else {
			s.n, s.err = io.Copy(io.Discard, io.LimitReader(dec, limit+1))
		}
		// A decoder that stops early no longer reads; unblock the writer.
		_ = pr.CloseWithError(errSpanDone)
	}()
	return s
}

// write feeds the frame's next compressed bytes to the decoder. Once the
// decoder has stopped, they are dropped.
func (s *frameSpan) write(p []byte) { _, _ = s.pw.Write(p) }

// finish ends the frame's input and returns how many bytes it decoded to.
func (s *frameSpan) finish() (int64, error) {
	_ = s.pw.Close()
	<-s.done
	return s.n, s.err
}

func newFrameStreamVerifier(frames []FrameEntry, algoOK bool) *frameStreamVerifier {
	sorted := make([]FrameEntry, len(frames))
	copy(sorted, frames)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].CompressedOffset < sorted[j].CompressedOffset })
	v := &frameStreamVerifier{frames: sorted, magic: make([]byte, 0, 4), algoOK: algoOK}
	if algoOK {
		v.h = sha256.New()
	}
	v.hashing = len(sorted) > 0 && algoOK && sorted[0].Checksum != ""
	return v
}

func (w *frameStreamVerifier) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 && w.idx < len(w.frames) && w.err == nil {
		fr := &w.frames[w.idx]
		remaining := fr.CompressedSize - w.consumed
		if remaining <= 0 { // defensive: non-positive frame size (tiling check reports it)
			w.finishFrame(fr)
			continue
		}
		take := int64(len(p))
		if take > remaining {
			take = remaining
		}
		seg := p[:take]
		for i := 0; i < len(seg) && len(w.magic) < 4; i++ {
			w.magic = append(w.magic, seg[i])
		}
		if w.hashing {
			_, _ = w.h.Write(seg)
		}
		if w.dec != nil {
			if w.span == nil {
				w.span = startFrameSpan(w.dec, fr.UncompressedSize)
			}
			w.span.write(seg)
		}
		w.consumed += take
		p = p[take:]
		if w.consumed == fr.CompressedSize {
			w.finishFrame(fr)
		}
	}
	return total, nil
}

func (w *frameStreamVerifier) finishFrame(fr *FrameEntry) {
	if len(w.magic) < 4 || !bytes.Equal(w.magic, zstdFrameMagic) {
		w.err = fmt.Errorf("frame %d does not begin with the zstd frame magic", w.idx)
		return
	}
	if w.hashing {
		if hex.EncodeToString(w.h.Sum(nil)) != fr.Checksum {
			w.err = fmt.Errorf("frame %d content checksum does not match its bytes", w.idx)
			return
		}
	}
	if w.span != nil {
		n, err := w.span.finish()
		w.span = nil
		switch {
		case err != nil:
			w.err = fmt.Errorf("frame %d does not decode: %w", w.idx, err)
			return
		case n > fr.UncompressedSize:
			w.err = fmt.Errorf("frame %d decodes to more than the %d bytes the frame index records", w.idx, fr.UncompressedSize)
			return
		case n != fr.UncompressedSize:
			w.err = fmt.Errorf("frame %d decodes to %d bytes, but the frame index records %d", w.idx, n, fr.UncompressedSize)
			return
		}
	}
	w.idx++
	w.consumed = 0
	w.magic = w.magic[:0]
	if w.h != nil {
		w.h.Reset()
	}
	w.hashing = w.idx < len(w.frames) && w.algoOK && w.frames[w.idx].Checksum != ""
}

// validateFrameTiling checks that the frame index covers the whole object with
// no gaps or overlaps: frames sorted by CompressedOffset start at 0, are
// contiguous, and end exactly at the object size (#436).
func validateFrameTiling(frames []FrameEntry, objectSize int64) error {
	sorted := make([]FrameEntry, len(frames))
	copy(sorted, frames)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].CompressedOffset < sorted[j].CompressedOffset })

	var next int64
	for i, f := range sorted {
		if f.CompressedSize <= 0 || f.UncompressedSize <= 0 {
			return fmt.Errorf("frame %d has non-positive size", i)
		}
		if f.CompressedOffset != next {
			return fmt.Errorf("frame %d starts at %d, expected %d (frames must tile the object)", i, f.CompressedOffset, next)
		}
		next += f.CompressedSize
	}
	if next != objectSize {
		return fmt.Errorf("frames cover %d bytes but the object is %d", next, objectSize)
	}
	return nil
}

// validateFrameSpans checks that the frames' uncompressed spans tile the tar
// stream: frames sorted by CompressedOffset start at uncompressed offset 0 and
// each starts where the one before it ends (#1427). The random-access restore
// slices a frame's decoded bytes at ArchiveOffset minus its uncompressed
// offset, so an offset that is off reads another file's bytes, or a header.
func validateFrameSpans(frames []FrameEntry) error {
	sorted := make([]FrameEntry, len(frames))
	copy(sorted, frames)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].CompressedOffset < sorted[j].CompressedOffset })

	var next int64
	for i, f := range sorted {
		if f.UncompressedOffset != next {
			return fmt.Errorf("frame %d starts at uncompressed offset %d, expected %d "+
				"(frames' uncompressed spans must tile the archive)", i, f.UncompressedOffset, next)
		}
		next += f.UncompressedSize
	}
	return nil
}

// entryKey identifies one stored file, or one part of a split file, within the
// object that holds it.
//
// The object is part of the key because a merged chain (#552) can hold the same
// path in more than one object (#1033). A sync keeps the base version's chunk
// while it still holds an unchanged file, and that chunk also holds the OLD copy
// of every file a later version modified. Keyed by path alone, the old copy was
// checked against the new version's entry, so a healthy chain verified CORRUPTED
// while restore, which reads each file from the object its entry names, was
// byte-identical.
type entryKey struct {
	s3Key string
	path  string
	part  int
}

// entryKeyOf returns f's entryKey.
func entryKeyOf(f *FileEntry) entryKey {
	return entryKey{s3Key: f.S3Key, path: f.Path, part: f.PartIndex}
}

// FileVerifyResult is the per-file outcome of file-level deep verification.
type FileVerifyResult struct {
	Path     string            `json:"path"`
	ChunkID  int               `json:"chunk_id"`
	Status   ChunkVerifyStatus `json:"status"` // reuses ok/mismatch/missing/unverifiable
	Expected string            `json:"expected,omitempty"`
	Actual   string            `json:"actual,omitempty"`
	// Detail explains a non-OK status in words. Needed because the same status can
	// arise for materially different reasons — a file can be unverifiable because
	// its chunk recorded no digest, or because it is a standalone direct-mode
	// object uploaded before per-file checksums were recorded (#724/#725) — and
	// "unverifiable" alone does not tell an operator which, or whether the bytes
	// are even present.
	Detail string `json:"detail,omitempty"`
}

// FileVerifyResult aggregate.
type FilesVerifyResult struct {
	Algorithm    string `json:"algorithm"`
	TotalFiles   int    `json:"total_files"`
	OK           int    `json:"ok"`
	Mismatched   int    `json:"mismatched"`
	Missing      int    `json:"missing"`
	Unverifiable int    `json:"unverifiable"`
	// CoveredByChunk counts files proven via their chunk's digest because they
	// carry no per-file checksum (#713). A pass, at chunk granularity.
	CoveredByChunk int                `json:"covered_by_chunk"`
	Archived       int                `json:"archived"` // archived and not restored (#1046)
	Files          []FileVerifyResult `json:"files"`
}

// add records one file's result in its counter. Each file's one result goes
// through here, which is what keeps the counters equal to the files reported
// (#1046).
func (r *FilesVerifyResult) add(fr FileVerifyResult) {
	switch fr.Status {
	case ChunkVerifyOK:
		r.OK++
	case ChunkVerifyMismatch:
		r.Mismatched++
	case ChunkVerifyMissing:
		r.Missing++
	case ChunkVerifyUnverifiable:
		r.Unverifiable++
	case ChunkVerifyCoveredByChunk:
		r.CoveredByChunk++
	case ChunkVerifyArchived:
		r.Archived++
	}
	r.Files = append(r.Files, fr)
}

// Passed reports a clean file-level pass: every file's stored bytes were proven,
// either by its own checksum (OK) or by its chunk's digest (CoveredByChunk, #713).
//
// CoveredByChunk counts as a pass because a matching chunk digest proves the
// bytes of every file in that chunk. Excluding it would fail every dataset
// written since #548 stopped recording per-file checksums — which is exactly the
// bug this replaced. Unverifiable still fails: that is the case where nothing
// vouches for the bytes at all.
func (r *FilesVerifyResult) Passed() bool {
	return r.Mismatched == 0 && r.Missing == 0 && r.Unverifiable == 0 && r.Archived == 0 && r.TotalFiles > 0
}

// FullyVerifiedPerFile reports whether every file was proven by its OWN
// recorded checksum, with nothing relying on chunk-granularity coverage. Lets a
// caller distinguish "proven per file" from "proven per chunk" without
// re-deriving it from the counters.
func (r *FilesVerifyResult) FullyVerifiedPerFile() bool {
	return r.Passed() && r.CoveredByChunk == 0
}

// tarNameToFileKey parses the name a split-file part is stored under: the
// archiver names part N of path "<path>.part<N>", which corresponds to
// FileEntry{Path, PartIndex}. isPart is true only for a name of exactly that
// shape, ^(.+)\.part(\d+)$, and the name is returned unchanged otherwise.
//
// The shape alone doesn't make a member a split part: "data.part2" can be a
// whole file's own name. memberEntry decides from the manifest. This used to
// take the last ".part" and Sscanf("%d") what followed, which accepts a numeric
// prefix, so "x.part1.rar" read as part 1 of "x" and a multi-volume archive's
// files were reported missing (#980).
func tarNameToFileKey(tarName string) (path string, partIndex int, isPart bool) {
	i := strings.LastIndex(tarName, ".part")
	if i <= 0 {
		return tarName, 0, false
	}
	digits := tarName[i+len(".part"):]
	if digits == "" {
		return tarName, 0, false
	}
	for j := 0; j < len(digits); j++ {
		if digits[j] < '0' || digits[j] > '9' {
			return tarName, 0, false
		}
	}
	p, err := strconv.Atoi(digits)
	if err != nil { // out of range
		return tarName, 0, false
	}
	return tarName[:i], p, true
}

// paxPartIndex is the PAX record the archiver writes on every split-file part.
const paxPartIndex = "CARGOSHIP.part_index"

// memberEntry finds the entry of the dataset that the tar member hdr of the
// chunk chunkKey holds. A member is a split part only when its name has the
// part shape (tarNameToFileKey) AND the manifest records that path as split
// (TotalParts > 1) in this chunk. Otherwise it is the whole file of its own
// name. When both readings name an entry, the archiver's PAX record decides
// (#980).
func memberEntry(chunkKey string, hdr *tar.Header, expected map[entryKey]*FileEntry) (entryKey, *FileEntry, bool) {
	wholeKey := entryKey{s3Key: chunkKey, path: hdr.Name}
	whole, isWhole := expected[wholeKey]
	isWhole = isWhole && whole.TotalParts <= 1

	var partKey entryKey
	var part *FileEntry
	isSplit := false
	if path, idx, ok := tarNameToFileKey(hdr.Name); ok {
		partKey = entryKey{s3Key: chunkKey, path: path, part: idx}
		part, isSplit = expected[partKey]
		isSplit = isSplit && part.TotalParts > 1
	}

	switch {
	case isSplit && isWhole:
		if _, pax := hdr.PAXRecords[paxPartIndex]; pax {
			return partKey, part, true
		}
		return wholeKey, whole, true
	case isWhole:
		return wholeKey, whole, true
	case isSplit:
		return partKey, part, true
	}
	return entryKey{}, nil, false
}

// VerifyFiles re-downloads each chunk, extracts every file, recomputes its
// content SHA-256, and compares to FileEntry.Checksum (#271). This is the
// end-to-end source->restore integrity check: it proves each restored file's
// bytes match what was recorded at upload, not merely that the chunk object is
// intact.
//
// A file whose FileEntry carries no checksum is reported CoveredByChunk when its
// chunk hashed byte-identical to the manifest's digest for that chunk, and only
// Unverifiable when nothing vouches for the bytes (#713). Since #548 stopped
// recording per-file checksums on framed chunks, the covered case is the norm
// rather than the exception.
func (dv *DeepVerifier) VerifyFiles(ctx context.Context) (*FilesVerifyResult, error) {
	result := &FilesVerifyResult{Algorithm: dv.manifest.ChecksumAlgorithm}

	// Index the entries each object is expected to hold by (S3Key, path,
	// partIndex), #1033.
	expected := make(map[entryKey]*FileEntry)
	for i := range dv.manifest.Files {
		f := &dv.manifest.Files[i]
		if f.IsDuplicate {
			continue // deduplicated files aren't stored in a chunk of their own
		}
		expected[entryKeyOf(f)] = f
		result.TotalFiles++
	}

	// Group files by their chunk's S3Key so we download each chunk object once,
	// and resolve the backing chunk by S3Key. #455/#554: S3Key is globally unique
	// (it embeds the upload ID), whereas (ShardID, ChunkID) repeats across shards
	// AND across the versions of a chain-merged manifest (#552), so an ID-based
	// lookup resolves the wrong object. FileEntry.S3Key equals its chunk's S3Key
	// by the manifest contract.
	chunkByKey := make(map[string]*ChunkEntry, len(dv.manifest.Chunks))
	for i := range dv.manifest.Chunks {
		chunkByKey[dv.manifest.Chunks[i].S3Key] = &dv.manifest.Chunks[i]
	}
	// #1617: the object a duplicate restores from is read too. A later
	// version that changed the original's content stores the original in an
	// object of its own, and the duplicate can then be the only entry naming
	// the one holding its content; reading only the objects that non-duplicate
	// entries name reported it MISSING, while restore wrote it intact.
	byKey := make(map[string]bool)
	// #3009: the files of each object, in manifest order, so each object's
	// files are found once. A direct upload's object is one file's, and
	// each was found by a scan of every file, which is O(N²) in its files.
	byObject := make(map[string][]int)
	for i, f := range dv.manifest.Files {
		if !f.IsDuplicate || f.S3Key != "" {
			byKey[f.S3Key] = true
		}
		byObject[f.S3Key] = append(byObject[f.S3Key], i)
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	seen := make(map[entryKey]bool)
	// #970: the SHA-256 of every file each object was found to hold, so a
	// duplicate can be checked against the bytes it would restore from.
	held := make(map[string]map[string]bool)
	// #1046: why an object could not be read in full, so a duplicate restoring
	// from it is reported for the same reason.
	failed := make(map[string]*chunkFailure)

	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		chunk := chunkByKey[key]
		if chunk == nil {
			// #724: no chunk owns this key, so the file IS the object (direct-upload
			// layout). This used to `continue`, which left the file unseen and the
			// closing sweep reported it MISSING — data loss announced for data that
			// was present and restorable.
			var dup *FileEntry
			own := false
			for _, i := range byObject[key] {
				f := &dv.manifest.Files[i]
				if f.IsDuplicate {
					if dup == nil {
						dup = f
					}
					continue
				}
				own = true
				fr := dv.verifyStandaloneObject(ctx, f)
				seen[entryKeyOf(f)] = true
				if fr.Actual != "" {
					held[key] = map[string]bool{fr.Actual: true}
				}
				if fr.Status == ChunkVerifyArchived {
					failed[key] = &chunkFailure{status: fr.Status, detail: fr.Detail}
				}
				result.add(fr)
			}
			if !own && dup != nil {
				// #1617: only duplicates name the object, so it is read for
				// them, and they report what it holds.
				dv.holdStandaloneObject(ctx, dup, held, failed)
			}
			continue
		}
		hashes := make(map[string]bool)
		fileResults, fail := dv.verifyChunkFiles(ctx, chunk, expected, seen, hashes)
		// #1046: what the walk established before a failure stands. It used to
		// be discarded, and every file of the chunk relabelled MISSING.
		for _, fr := range fileResults {
			result.add(fr)
		}
		held[key] = hashes
		if fail == nil {
			continue
		}
		failed[key] = fail
		// Each file the walk didn't reach takes the chunk's failure, once:
		// marked seen so the closing sweep doesn't count it again (#1113).
		for _, i := range byObject[key] {
			f := &dv.manifest.Files[i]
			if f.IsDuplicate || seen[entryKeyOf(f)] {
				continue
			}
			seen[entryKeyOf(f)] = true
			result.add(FileVerifyResult{Path: f.Path, ChunkID: f.ChunkID, Status: fail.status, Detail: fail.detail})
		}
	}

	// Any expected file we never saw in its chunk's tar is missing.
	for i := range dv.manifest.Files {
		f := &dv.manifest.Files[i]
		if f.IsDuplicate {
			continue
		}
		if !seen[entryKeyOf(f)] {
			result.add(FileVerifyResult{Path: f.Path, ChunkID: f.ChunkID, Status: ChunkVerifyMissing})
		}
	}

	// #970: a duplicate used to be skipped here, so verify --deep passed an
	// archive whose duplicates could not be restored. It is a file of the
	// dataset like any other, proven when the object it restores from holds a
	// file with its content hash.
	for i := range dv.manifest.Files {
		f := &dv.manifest.Files[i]
		if !f.IsDuplicate {
			continue
		}
		result.TotalFiles++
		result.add(verifyDuplicate(f, held, failed))
	}

	return result, nil
}

// verifyDuplicate checks a --enable-dedup duplicate against the content hashes
// held by the object it restores from (its S3Key, which is the original's). The
// duplicate's hash is always SHA-256 — the dedup index computes nothing else —
// so it is compared directly with the SHA-256 of what was read.
//
// An object that couldn't be read says nothing about the duplicate's content,
// so the duplicate takes that object's failure from failed rather than being
// reported as matching no file in it (#1046).
func verifyDuplicate(f *FileEntry, held map[string]map[string]bool, failed map[string]*chunkFailure) FileVerifyResult {
	hash := duplicateHash(f)
	fr := FileVerifyResult{Path: f.Path, ChunkID: f.ChunkID, Expected: hash}
	if hash == "" {
		fr.Status = ChunkVerifyUnverifiable
		fr.Detail = "duplicate records no content hash"
		return fr
	}
	hashes, ok := held[f.S3Key]
	if !ok && f.OriginalS3Key != "" {
		hashes, ok = held[f.OriginalS3Key]
	}
	fail := failed[f.S3Key]
	if fail == nil && f.OriginalS3Key != "" {
		fail = failed[f.OriginalS3Key]
	}
	switch {
	case hashes[hash]:
		fr.Status = ChunkVerifyOK
		fr.Actual = hash
		fr.Detail = fmt.Sprintf("duplicate: content found in %s", f.S3Key)
	case fail != nil:
		// The object wasn't read through, so not finding the content in what
		// was read says nothing about the duplicate.
		fr.Status = fail.status
		fr.Detail = "duplicate: " + fail.detail
	case !ok:
		fr.Status = ChunkVerifyMissing
		fr.Detail = fmt.Sprintf("duplicate: the object holding its original (%s) was not read", f.S3Key)
	default:
		fr.Status = ChunkVerifyMismatch
		fr.Detail = fmt.Sprintf("duplicate: no file in %s holds its content", f.S3Key)
	}
	return fr
}

// holdStandaloneObject reads the object dup restores from, stored as a file
// of its own (the direct-upload layout) that no other entry names, and
// records its content hash in held, or in failed why it couldn't be read, as
// verifyDuplicate reads them (#1617).
func (dv *DeepVerifier) holdStandaloneObject(ctx context.Context, dup *FileEntry, held map[string]map[string]bool,
	failed map[string]*chunkFailure) {
	f := *dup
	f.Checksum = "" // the hash is compared by verifyDuplicate
	fr := dv.verifyStandaloneObject(ctx, &f)
	switch {
	case fr.Actual != "":
		held[f.S3Key] = map[string]bool{fr.Actual: true}
	default:
		failed[f.S3Key] = &chunkFailure{status: fr.Status, detail: fr.Detail}
	}
}

// verifyStandaloneObject verifies a file stored as its OWN S3 object rather than
// inside a chunk — the direct-upload ("fast path") layout, where the manifest has
// total_chunks=0 and each FileEntry.S3Key names a distinct object (#724).
//
// Before this existed, VerifyFiles resolved files only through chunkByKey, so a
// chunk-less manifest matched nothing, no tar was ever walked, and the final
// "never seen in its chunk" sweep reported every file MISSING — announcing data
// loss for data that restored byte-identically. That is the worst available wrong
// answer from an integrity command, and it fired on the small-file workload this
// project is measured fastest at.
//
// Streams rather than buffers: a direct-mode object is usually small, but nothing
// guarantees it, and the chunked path already learned to stream (verifyChunk).
func (dv *DeepVerifier) verifyStandaloneObject(ctx context.Context, f *FileEntry) FileVerifyResult {
	fr := FileVerifyResult{Path: f.Path, ChunkID: f.ChunkID, Expected: f.Checksum}

	out, err := dv.getObject(ctx, f.S3Key)
	if err != nil {
		fr.Status = ChunkVerifyMissing
		fr.Detail = fmt.Sprintf("object %s could not be fetched: %v", f.S3Key, err)
		if class, tier, archived := archivedObject(err); archived {
			fr.Status = ChunkVerifyArchived
			fr.Detail = archivedDetail("object", f.S3Key, class, tier)
		}
		return fr
	}
	defer func() { _ = out.Body.Close() }()

	limit := objectReadLimit(f.Size)
	if cErr := checkContentLength(out.ContentLength, limit, "object "+f.S3Key); cErr != nil {
		fr.Status = ChunkVerifyMismatch
		fr.Detail = cErr.Error()
		return fr
	}

	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(out.Body, limit))
	if err != nil {
		fr.Status = ChunkVerifyMissing
		fr.Detail = fmt.Sprintf("object %s could not be read: %v", f.S3Key, err)
		return fr
	}
	fr.Actual = hex.EncodeToString(h.Sum(nil))

	// A size contradiction is detectable even with no checksum recorded, and it
	// means the stored object disagrees with the manifest — report it rather than
	// folding it into "unverifiable".
	if f.Size > 0 && n != f.Size {
		fr.Status = ChunkVerifyMismatch
		fr.Detail = fmt.Sprintf("object is %d bytes, manifest records %d", n, f.Size)
		return fr
	}

	switch {
	case f.Checksum == "":
		// Honestly unverifiable, NOT a pass: nothing recorded vouches for these
		// bytes. Unlike the chunked case (#713) there is no chunk digest to fall
		// back on. The detail says what IS established so this is not mistaken for
		// the object being absent.
		fr.Status = ChunkVerifyUnverifiable
		fr.Detail = fmt.Sprintf("object is present and %d bytes as recorded, but the manifest "+
			"stores no per-file checksum for it, so its contents cannot be confirmed "+
			"(uploads before issue #725 recorded none on this path)", n)
	case !dv.verifiableWithSHA256() && !boundBySHA256(dv.manifest, f):
		// #2775 review, round 6: a file bound to its key by its SHA-256 is
		// checked against it whatever algorithm the view records, as restore
		// checks it (boundBySHA256).
		fr.Status = ChunkVerifyUnverifiable
		fr.Detail = fmt.Sprintf("checksum algorithm %q cannot be recomputed", dv.manifest.ChecksumAlgorithm)
	case fr.Actual == f.Checksum:
		fr.Status = ChunkVerifyOK
	default:
		fr.Status = ChunkVerifyMismatch
		fr.Detail = "stored bytes do not match the per-file checksum recorded at upload"
	}
	return fr
}

// chunkIdent is a chunk's unique identity: (ShardID, ID). Chunk IDs repeat
// across shards in a multi-prefix upload, so ID alone is not unique (#455).
// Used by the validator's duplicate-chunk check; VerifyFiles resolves chunks by
// S3Key instead (#554).
type chunkIdent struct {
	shard, id int
}

// chunkFailure is why the files of a chunk could not all be checked: the
// status each file the walk didn't reach takes, and why (#1046).
type chunkFailure struct {
	status ChunkVerifyStatus
	detail string
}

// bodyReader records an error from the object body itself, so a read that
// fails in transit is told apart from bytes that don't decode (#1046).
type bodyReader struct {
	r   io.Reader
	err error
}

// Read implements io.Reader.
func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF && b.err == nil {
		b.err = err
	}
	return n, err
}

// fetchFailure is the chunkFailure for a chunk object GetObject didn't return.
func fetchFailure(s3Key string, err error) *chunkFailure {
	if class, tier, archived := archivedObject(err); archived {
		return &chunkFailure{status: ChunkVerifyArchived, detail: archivedDetail("chunk", s3Key, class, tier)}
	}
	return &chunkFailure{status: ChunkVerifyMissing, detail: fmt.Sprintf("chunk %s could not be fetched: %v", s3Key, err)}
}

// readFailure is the chunkFailure for a chunk object that was fetched but not
// read through: MISSING when the body itself failed (a dropped connection),
// CORRUPTED when the bytes that arrived are not the archive the manifest
// describes.
func readFailure(s3Key string, body *bodyReader, err error) *chunkFailure {
	if body.err != nil {
		return &chunkFailure{status: ChunkVerifyMissing, detail: fmt.Sprintf("chunk %s could not be read: %v", s3Key, body.err)}
	}
	return &chunkFailure{status: ChunkVerifyMismatch, detail: fmt.Sprintf("chunk %s is not a readable archive: %v", s3Key, err)}
}

// verifyChunkFiles downloads one chunk, walks its tar, and hashes each file
// entry, comparing it to the entry the manifest expects THIS chunk to hold. It
// marks seen keys so the caller can detect files that never appeared.
//
// The SHA-256 of every regular member it reads in full is added to hashes
// (#970), including members no entry expects: a duplicate restores from any
// member of its object whose content matches.
//
// When the chunk can't be read through, it returns the results it has and why
// it stopped (#1046).
func (dv *DeepVerifier) verifyChunkFiles(ctx context.Context, chunk *ChunkEntry, expected map[entryKey]*FileEntry, seen map[entryKey]bool, hashes map[string]bool) ([]FileVerifyResult, *chunkFailure) {
	output, err := dv.getObject(ctx, chunk.S3Key)
	if err != nil {
		return nil, fetchFailure(chunk.S3Key, err)
	}
	defer func() { _ = output.Body.Close() }()
	// CSH-SEC-003: bound the read to the chunk's declared CompressedSize (a
	// finite fallback when undeclared), so a hostile object can't stream
	// without end.
	limit := objectReadLimit(chunk.CompressedSize)
	if err := checkContentLength(output.ContentLength, limit, "chunk object "+chunk.S3Key); err != nil {
		return nil, &chunkFailure{status: ChunkVerifyMismatch, detail: err.Error()}
	}

	// #1034: the object streams through the proof hash, the decoder and the
	// tar walk. It used to be read into memory first, so verifying one large
	// file took more than twice its size in RAM. Whether the chunk is provably
	// intact (#713) is known only once the whole object has gone past, so the
	// status of files that rely on it is settled after the walk.
	src := &bodyReader{r: output.Body}
	proof := dv.newChunkProof(chunk)
	in := io.TeeReader(&limitedBody{r: bufio.NewReaderSize(src, 256<<10), max: limit,
		what: "chunk object " + chunk.S3Key}, proof)

	// #452: decode by the chunk's key extension, not the manifest's top-level
	// compression_type — a mixed upload holds both .tar.zst and plain .tar chunks.
	var decompressed io.Reader
	switch chunkCompression(chunk.S3Key, dv.manifest.CompressionType) {
	case "zstd":
		// One goroutine: the decoder reads the object in the caller's, so it
		// and the drain below never read it at once, and it reads ahead no
		// more than a frame needs.
		dec, err := zstdlimit.NewReader(in, zstd.WithDecoderConcurrency(1)) // #2303: bounded to the window CargoShip writes
		if err != nil {
			return nil, readFailure(chunk.S3Key, src, fmt.Errorf("zstd reader: %w", err))
		}
		defer dec.Close()
		decompressed = dec
	case "gzip":
		gz, err := gzip.NewReader(in)
		if err != nil {
			return nil, readFailure(chunk.S3Key, src, fmt.Errorf("gzip reader: %w", err))
		}
		defer func() { _ = gz.Close() }()
		decompressed = gz
	default: // "none" — a plain .tar chunk
		decompressed = in
	}

	results, fail := dv.walkChunkFiles(chunk, decompressed, src, expected, seen, hashes)

	// Read the rest of the object (what follows the tar's end, or what a
	// failed walk left) so the proof covers all of it. It is read raw, not
	// decoded: the proof is over the stored bytes, and decoding whatever
	// follows the tar's end would let a hostile chunk make verify decompress
	// without end. Not after a body failure: there is nothing more to read.
	if src.err == nil {
		if _, err := io.Copy(io.Discard, in); err != nil && fail == nil {
			fail = readFailure(chunk.S3Key, src, err)
		}
	}
	covered := src.err == nil && proof.proven()
	for i := range results {
		if results[i].Status != chunkVerifyPending {
			continue
		}
		// #713: no per-file checksum was recorded (the #548 framed-chunk case).
		// A chunk whose bytes matched the digest the manifest recorded for it
		// proves this file's bytes too.
		results[i].Status = ChunkVerifyUnverifiable
		if covered {
			results[i].Status = ChunkVerifyCoveredByChunk
		}
	}
	return results, fail
}

// chunkVerifyPending marks, inside walkChunkFiles, a file whose status rests
// on its chunk's digest, which is known only once the whole object is read.
// It never leaves verifyChunkFiles.
const chunkVerifyPending ChunkVerifyStatus = "pending"

// walkChunkFiles walks a chunk's tar stream and checks each member against the
// entry the manifest expects the chunk to hold (verifyChunkFiles). A file with
// no checksum of its own is returned as chunkVerifyPending.
func (dv *DeepVerifier) walkChunkFiles(chunk *ChunkEntry, decompressed io.Reader, src *bodyReader, expected map[entryKey]*FileEntry, seen map[entryKey]bool, hashes map[string]bool) ([]FileVerifyResult, *chunkFailure) {
	var results []FileVerifyResult
	// #436: count uncompressed tar bytes so we can confirm each file's data begins
	// exactly at its recorded archive_offset. After tr.Next() reads a header, the
	// counter equals the file's data start — the same point the archiver recorded.
	// #2701: the decode is bounded by what the chunk's entry records it holds.
	cr := &countingReader{r: decodeBounded(decompressed, dv.bounds.of(dv.manifest, chunk.S3Key))}
	tr := tar.NewReader(cr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return results, readFailure(chunk.S3Key, src, fmt.Errorf("tar read: %w", err))
		}
		dataOffset := cr.n // data starts here, right after the header
		if hdr.Name == ".padding" {
			continue // synthetic padding entry, not a real file
		}
		k, entry, isExpected := memberEntry(chunk.S3Key, hdr, expected)
		if !isExpected || seen[k] {
			// #1033: no entry of the dataset is stored here under this name. On a
			// chain this is the superseded copy of a file a later version
			// modified, whose current entry names another object. It is not a
			// file of the dataset, so it is not judged, but a duplicate may
			// restore from it (#970). A second member of an entry already judged
			// is treated the same way, so the file is counted once (#1046):
			// restore takes the first.
			if hdr.Typeflag == tar.TypeReg {
				// Bounded by the member's own declared size: the tar reader stops
				// there anyway, and CopyN also reports a truncated member as an
				// error, so its hash is not recorded (Semgrep decompression-bomb).
				h := sha256.New()
				if _, err := io.CopyN(h, tr, hdr.Size); err == nil {
					hashes[hex.EncodeToString(h.Sum(nil))] = true
				}
			}
			continue
		}
		seen[k] = true
		path, exp := entry.Path, entry.Checksum

		// #436: when a frame index is present, the recorded archive_offset must
		// match where the file actually sits in the tar stream, or random-access
		// restore would read the wrong bytes.
		if len(chunk.Frames) > 0 {
			if wantOff := entry.ArchiveOffset; wantOff != dataOffset {
				results = append(results, FileVerifyResult{
					Path: path, ChunkID: chunk.ID, Expected: exp, Status: ChunkVerifyMismatch,
				})
				continue
			}
		}

		// #1040: the member must hold exactly the bytes the manifest records for
		// the entry. Restore refuses a member whose size disagrees, so passing it
		// here certified an archive restore can't read. Archives written before
		// #910 can hold such members: the manifest kept the scan's size while
		// the header took the size archived.
		if detail := memberSizeMismatch(hdr.Size, entry); detail != "" {
			results = append(results, FileVerifyResult{
				Path: path, ChunkID: chunk.ID, Expected: exp, Status: ChunkVerifyMismatch,
				Detail: detail,
			})
			continue
		}

		// Hash exactly the file's declared size via CopyN. The bound guards
		// against a decompression bomb (a malicious manifest/chunk can't stream
		// unbounded data through us) and surfaces a truncated entry as a
		// mismatch. tar.Reader already caps reads at the entry boundary.
		hasher := sha256.New()
		if _, err := io.CopyN(hasher, tr, hdr.Size); err != nil {
			// Short entry (fewer bytes than declared), or the body failed while
			// it streamed. Record it and keep going so the report still covers
			// the remaining files.
			f := readFailure(chunk.S3Key, src, fmt.Errorf("read %s: %w", path, err))
			results = append(results, FileVerifyResult{
				Path: path, ChunkID: chunk.ID, Expected: exp, Status: f.status, Detail: f.detail,
			})
			continue
		}
		actual := hex.EncodeToString(hasher.Sum(nil))
		hashes[actual] = true

		fr := FileVerifyResult{Path: path, ChunkID: chunk.ID, Expected: exp, Actual: actual}
		switch {
		case exp == "" && dv.verifiableWithSHA256():
			fr.Status = chunkVerifyPending // covered by the chunk's digest, or not
		case exp == "" || !dv.verifiableWithSHA256():
			fr.Status = ChunkVerifyUnverifiable // CSH-SEC-005: unrecomputable algorithm is not a pass
		case actual == exp:
			fr.Status = ChunkVerifyOK
		default:
			fr.Status = ChunkVerifyMismatch
		}
		results = append(results, fr)
	}
	return results, nil
}
