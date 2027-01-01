// Package manifest provides selective file restoration from CargoShip archives
// using hash-based addressing and LRU chunk caching (Issue #189).
package manifest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/internal/zstdlimit"
)

// DefaultChunkCacheSize is the default maximum in-memory cache size for
// downloaded S3 chunks (10 GB): NewChunkCache's for a size of 0 or less, and
// `cargoship shell`'s for --cache-gb 0.
const DefaultChunkCacheSize = int64(10 * 1024 * 1024 * 1024)

// RestoreStats tracks the outcome of a restore operation (Issue #189).
type RestoreStats struct {
	// Restored is the number of files successfully written to disk.
	Restored int64
	// Failed is the number of files that could not be restored.
	Failed int64
	// Bytes is the total number of bytes written to disk.
	Bytes int64
	// ChunksDownloaded is the number of distinct S3 objects fetched.
	ChunksDownloaded int64
	// Skipped is the number of files not restored because a file already
	// existed at the destination and the policy is ExistingSkip (#915).
	Skipped int64
	// Errors holds the reasons behind Failed, at most maxRecordedErrors of them,
	// so a failed restore says why instead of only how many (#905).
	Errors []string
	// Superseded is the number of files not restored because a NEWER version's
	// file restores to the same path on this destination: a rename that changed
	// only case or Unicode normalization, onto a filesystem that ignores the
	// difference (#1043), or, on Windows, only trailing dots and spaces
	// (#1621).
	Superseded int64
	// SupersededPaths names them, as "old (by new)", at most maxRecordedErrors.
	SupersededPaths []string
	// Slashed names each target no file is named as written, found with its
	// `\` read as separators in a version whose `\` isn't one, at most
	// maxRecordedErrors (#1886 review round 2): a POSIX name may hold a `\`,
	// so the restore says which file it took the target for. Each is "target
	// as path", path where the file is written under the destination
	// (SlashedTargets).
	Slashed []string
	// CopiesLeftOut is the number of copies a restore didn't write of files
	// that one version records under two or more spellings of a Windows
	// source root, as a v0.51.1 dataset prune compacted a chain whose root
	// changed case, because it wrote another copy of each at its place: a
	// newer version's, one of the same bytes, or the one --keep-copy names
	// (#1972).
	CopiesLeftOut int64
	// Copies names them, at most maxRecordedErrors, each as "path: left out
	// for the copy written, and why".
	Copies []string
	// KeptGone is how many of Failed failed, unread, with ErrKeptGone: files
	// --skip-existing kept when the objects the restore reads were judged
	// (SetKeptTargets), and that had gone since (#2475).
	KeptGone int64
	// Canceled is how many of Failed a restore's cancellation stopped, as a
	// signal stops restore and download (#2619): those that failed, once
	// the restore's context was cancelled (canceled), because their S3 read
	// didn't arrive in full. Their GET or its body was cut (s3Body): it
	// ended at the cancellation, a closed or reset connection, an
	// unexpected EOF, or a clean end short of the length the answer
	// declared, or, when it declared none, the size the manifest records;
	// and the cut reached the failure, whatever a decoder or tar made of
	// it. Or the cancellation stopped them before their read. A command
	// takes the restore for stopped by the signal only when every file it
	// failed failed so (#2646 review): one that failed on its own keeps its
	// exit code. The #2646 review's fifth round: a failure of a read that
	// arrived in full never counts, whenever it is recorded, nor a timeout
	// of any kind, an S3 error, a refusal, or the guard's verdict on the
	// data's storage. The sixth round: nor a failure of the bytes that
	// arrived before a cut, as a decoder reading ahead is cut after a
	// member fails its checksum. In doubt, a failure is the file's own.
	Canceled int64
	// canceled is whether the restore's context is cancelled (batchRestore):
	// nil for a RestoreStats a caller built.
	canceled func() bool

	// errorFiles[i] is how many of Failed Errors[i] is the reason for: one
	// for a file, each file of a chunk for the chunk's (FailedUnnamed).
	errorFiles []int64
}

// FailedUnnamed is how many of Failed the first n of Errors don't give the
// reason for: the files the rest of Errors fail, and those failed past the
// maxRecordedErrors reasons it keeps. A reason recorded for a chunk counts
// each of the chunk's files, and one recorded without a count (a
// RestoreStats a caller built) counts one. A restore's error lists the first
// few reasons and counts the rest with it (#2108 review): it counted only
// the kept reasons it didn't list, so of 30 refused files it listed 5 and
// said 15 more.
func (s *RestoreStats) FailedUnnamed(n int) int64 {
	named := int64(0)
	for i := range min(n, len(s.Errors)) {
		if i < len(s.errorFiles) {
			named += s.errorFiles[i]
		} else {
			named++
		}
	}
	return max(s.Failed-named, 0)
}

// maxRecordedErrors caps RestoreStats.Errors so a restore of a huge, broken
// archive doesn't hold a reason for every file.
const maxRecordedErrors = 20

// chunkCacheEntry is a single node in the ChunkCache doubly-linked list.
type chunkCacheEntry struct {
	key  string
	data []byte
	elem *list.Element // pointer back to the list element for O(1) removal
}

// ChunkCache is a thread-safe LRU cache for downloaded S3 chunk data, bounded
// by total byte size. Storing a chunk that exceeds maxSize is silently skipped.
// (Issue #189)
type ChunkCache struct {
	mu       sync.Mutex
	maxSize  int64
	currSize int64
	items    map[string]*chunkCacheEntry
	order    *list.List // front = most-recently used; back = least-recently used
}

// NewChunkCache creates a ChunkCache bounded by maxSize bytes. A non-positive
// maxSize falls back to DefaultChunkCacheSize.
func NewChunkCache(maxSize int64) *ChunkCache {
	if maxSize <= 0 {
		maxSize = DefaultChunkCacheSize
	}
	return &ChunkCache{
		maxSize: maxSize,
		items:   make(map[string]*chunkCacheEntry),
		order:   list.New(),
	}
}

// get returns the cached data for key and moves the entry to the MRU position.
// Returns nil when key is absent, or c is nil: an extractor that keeps no
// cache (#2008).
func (c *ChunkCache) get(key string) []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.items[key]
	if !ok {
		return nil
	}
	c.order.MoveToFront(entry.elem)
	return entry.data
}

// put stores data under key. If the entry already exists, it is updated in
// place. Otherwise, LRU entries are evicted until there is room, then the new
// entry is inserted at the MRU position. A chunk larger than maxSize is not
// cached, and a nil c caches nothing (#2008).
func (c *ChunkCache) put(key string, data []byte) {
	if c == nil {
		return
	}
	size := int64(len(data))
	if size > c.maxSize {
		return // too large to cache
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.items[key]; ok {
		c.currSize -= int64(len(existing.data))
		existing.data = data
		c.currSize += size
		c.order.MoveToFront(existing.elem)
		return
	}
	// Evict LRU entries until there is room.
	for c.currSize+size > c.maxSize {
		back := c.order.Back()
		if back == nil {
			break
		}
		victim := back.Value.(*chunkCacheEntry)
		c.currSize -= int64(len(victim.data))
		c.order.Remove(back)
		delete(c.items, victim.key)
	}
	entry := &chunkCacheEntry{key: key, data: data}
	entry.elem = c.order.PushFront(entry)
	c.items[key] = entry
	c.currSize += size
}

// Len returns the number of entries currently in the cache: 0 for a nil one.
func (c *ChunkCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// Size returns the total byte size of all cached entries: 0 for a nil cache.
func (c *ChunkCache) Size() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currSize
}

// SelectiveExtractor provides hash-based and DVC-aware selective file
// restoration from CargoShip archives. The files a call restores from one
// object share its one download; an extractor made with a cache
// (NewSelectiveExtractor) also keeps objects for later calls. (Issue #189)
type SelectiveExtractor struct {
	manifest *Manifest
	query    *ManifestQuery
	s3Client S3Downloader
	// cache keeps objects for later calls; nil keeps none (#2008).
	cache *ChunkCache

	// concurrency bounds how many chunk groups BatchRestore fetches and
	// extracts at once; 0 means DefaultRestoreConcurrency. Set with
	// SetConcurrency.
	concurrency int

	// buffered is the bytes the extractor's groups hold in memory at once,
	// each an object it reads whole (objectReader) or a frame's compressed
	// and decoded bytes (restoreFrameGroup), bounded by maxBufferedBytes
	// (#2024); bufferedPeak is the most it has held. bufferCap, when above
	// 0, replaces maxBufferedBytes, for a test.
	buffered     atomic.Int64
	bufferedPeak atomic.Int64
	bufferCap    int64
	// bufMu guards bufFreed, which is closed, and replaced, each time a
	// group gives back bytes it reserved, to wake the frame groups waiting
	// for room (waitBuffer).
	bufMu    sync.Mutex
	bufFreed chan struct{}

	// sawWholeChunks, when set (by a test), is given each BatchRestore call's
	// wholeChunks once the call's groups are done.
	sawWholeChunks func(*wholeChunks)

	// atWrite, when set (by a test), stands in for aliasedAtWrite, the
	// check of a name as its file is written and of a file already there
	// (#2105), so a refusal can be pinned where no name opens another file.
	// It returns an *aliasedWriteError, or nil.
	atWrite func(root *os.Root, rel string) error

	// probe, when set (by a test), stands in for shortNamesProbe in
	// BatchRestore, so a restore can be pinned on a volume the probe finds
	// makes no short names, though it keeps the ones it made (#2112 review).
	probe func(root *os.Root, destDir string) func() (bool, error)

	// caseProbe, when set (by a test), stands in for caseInsensitive, so a
	// collision can be pinned on a destination whose probe fails (#2128
	// review).
	caseProbe func(root *os.Root) (bool, error)

	// normProbe, when set (by a test), stands in for
	// normalizationInsensitive, as caseProbe does for caseInsensitive
	// (#2128 review).
	normProbe func(root *os.Root) (bool, error)

	// probed are the answers of the probes of each destination a restore
	// asked them of (ProbeDestination, restoreSelection), by its directory
	// (filepath.Clean), taken once and kept, so that a restore's pre-flight
	// and BatchRestore select the files it writes by the same answers
	// (#3185). probedMu guards it.
	probedMu sync.Mutex
	probed   map[string]*destAnswers

	// failing, when set (by a test), is called as a chunk's extraction
	// fails, or a file of its walk fails alone (walkState.fail, #3165),
	// before its decoder stops, which reads the chunk ahead of the
	// extraction: a signal landing then, after the failure, cuts that read
	// (#2646 review, sixth round).
	failing func()

	// warn is where a restore says what it left at its destination that it
	// couldn't undo, as a probe's file it couldn't remove (#2490): nil is
	// os.Stderr, and a test sets it.
	warn io.Writer

	// errMu guards RestoreStats.Errors, which concurrent chunk groups append to,
	// and the warnings of the temporary files their failures left (warnTempsLeft).
	errMu sync.Mutex

	// pubs is what the publishes into each destination, by its root's
	// name, share (publishes, #2615, the #2640 review), while a restore
	// there runs (holdPublishes); pubsMu guards it.
	pubsMu sync.Mutex
	pubs   map[string]*heldPublishes
	// publish, when a test sets it, is what the publishes do in place of the
	// kernel and the filesystem (publishHooks), as atWrite stands in for the
	// write-time check.
	publish publishHooks

	// keys is where the manifest's objects are (objectKeys), built on first
	// use; keysMu guards it.
	keysMu sync.Mutex
	keys   *ObjectKeys

	// bounds is the bound on the decode of each of the manifest's chunks
	// (#2701), built on first use.
	bounds chunkBounds

	// verify enables restore-time integrity checking: each restored file's
	// content is hashed and compared to the manifest's recorded checksum, and a
	// mismatch fails that file rather than writing corrupt bytes (#270). On by
	// default; disable with SetVerify(false). Files with no recorded checksum
	// are restored without a check, and one recorded under an algorithm this
	// build can't recompute is refused (CSH-SEC-005). A file bound by its
	// SHA-256, a merged file or a duplicate read where a direct upload before
	// v0.52.0 stored it, is checked against it with verification off too,
	// whatever algorithm the manifest records (digestMismatch, the #2775
	// review, round 5).
	verify bool

	// flatten writes each restored file at destDir/<basename> instead of the
	// default dataset-relative layout (#287). Useful for targeted single-file
	// restores. Set with SetFlatten(true).
	flatten bool

	// offersFlatten is whether a refusal may offer --flatten: SetFlatten was
	// called, as by the commands that have it (restore, download), and not by
	// shell or browse (#2092 review).
	offersFlatten bool

	// existing says what to do about a file already at a destination path
	// (#915). The zero value refuses the whole restore.
	existing ExistingFilePolicy

	// newestNameWins restores only the newer version's file when names from
	// different versions differ only in case, Unicode normalization or, on
	// Windows, trailing dots and spaces (#1621), and the destination can't
	// tell them apart (#1043). Off, such a restore is
	// refused (#1433). Set with SetNewestNameWins(true).
	newestNameWins bool

	// keepCopies are the recorded paths of the copies to write of files one
	// version records under two spellings of its source root (#1972). Set
	// with SetKeepCopies.
	keepCopies []string

	// kept are the targets --skip-existing kept when the caller judged the
	// objects the restore reads (SetKeptTargets, #2475).
	kept map[string]bool

	// bucket overrides the bucket objects are fetched from. Empty means use
	// manifest.Bucket, which is the historical behavior.
	//
	// The manifest records the bucket it was written to, so an archive copied or
	// replicated elsewhere carried a stale name and every fetch went to the
	// ORIGINAL bucket — silently, since the caller had already been asked for a
	// bucket in the S3 URL and had no reason to think it was ignored (#335). Set
	// with SetBucket to the bucket the manifest was actually read from.
	bucket string

	// prefix, when prefixSet, is the prefix the manifest was read from, which
	// object keys are resolved against instead of manifest.Prefix (#1032).
	prefix    string
	prefixSet bool

	// reading is how the manifest's paths are read (readingOf), built on
	// first use by readingOnce: under a root of "." or none it takes every
	// path the manifest records (#1886 review round 2).
	readingOnce sync.Once
	reading     pathReading
}

// NewSelectiveExtractor creates a SelectiveExtractor. maxCacheSize bounds, in
// bytes, the objects it keeps in memory for later calls, as a caller that
// reads from one archive again and again wants (`cargoship shell`); 0 or less
// keeps none. Restore-time checksum verification is enabled by default.
//
// #2008: 0 meant a 10 GB cache, and a restore makes one call. A call reads
// each object it needs once, so the cache saved it nothing, and it kept every
// object the call read whole: memory that grew with the restore, up to 10 GB.
func NewSelectiveExtractor(manifest *Manifest, s3Client S3Downloader, maxCacheSize int64) *SelectiveExtractor {
	se := &SelectiveExtractor{
		manifest: manifest,
		query:    NewManifestQuery(manifest),
		s3Client: s3Client,
		verify:   true,
	}
	if maxCacheSize > 0 {
		se.cache = NewChunkCache(maxCacheSize)
	}
	return se
}

// SetVerify toggles restore-time checksum verification. It returns the receiver
// for chaining. Disabling it restores the pre-#270 behavior (write whatever S3
// returns); use only when throughput matters more than catching corruption.
func (se *SelectiveExtractor) SetVerify(v bool) *SelectiveExtractor {
	se.verify = v
	return se
}

// SetBucket overrides the bucket objects are fetched from, for callers that know
// where the archive actually lives — normally the bucket the manifest was just
// read from. Passing "" keeps the manifest's own recorded bucket.
//
// Without this, a copied, replicated, or renamed archive fetches from the bucket
// baked in at upload time: the restore either 404s or, worse, succeeds against a
// stale original that the user believed they had moved away from (#335).
// Returns the receiver for chaining.
func (se *SelectiveExtractor) SetBucket(bucket string) *SelectiveExtractor {
	se.bucket = bucket
	return se
}

// SetPrefix resolves object keys against prefix — the prefix the manifest was
// read from — instead of the prefix recorded inside it. "" is a real prefix (an
// archive at the bucket root), so every call takes effect. Returns the receiver
// for chaining.
//
// The prefix half of #335: an archive copied to a new prefix carries the
// original's prefix in its manifest, so a restore from the copy fetched the
// ORIGINAL's objects, succeeding against data the user believed they had moved
// or reporting a 404 for data that was right there (#1032).
func (se *SelectiveExtractor) SetPrefix(prefix string) *SelectiveExtractor {
	se.prefix, se.prefixSet = prefix, true
	return se
}

// objectBucket returns the bucket to fetch from: the explicit override when set,
// otherwise the manifest's recorded bucket.
func (se *SelectiveExtractor) objectBucket() string {
	if se.bucket != "" {
		return se.bucket
	}
	return se.manifest.Bucket
}

// ExistingFilePolicy says what a restore does about a file already at a
// destination path (#915).
type ExistingFilePolicy int

const (
	// ExistingRefuse refuses the whole restore, listing the conflicts, and writes
	// nothing. The default: restoring into a working copy used to replace newer
	// local edits with the backed-up version, silently.
	ExistingRefuse ExistingFilePolicy = iota
	// ExistingOverwrite replaces existing files (atomically, #907).
	ExistingOverwrite
	// ExistingSkip keeps existing files and restores the rest.
	ExistingSkip
)

// SetExisting sets the policy for files already at the destination. Returns
// the receiver for chaining.
func (se *SelectiveExtractor) SetExisting(p ExistingFilePolicy) *SelectiveExtractor {
	se.existing = p
	return se
}

// ErrKeptGone is the reason a file fails, unread, that --skip-existing kept
// when the objects a restore reads were judged (SetKeptTargets), and that
// was gone from the destination by the time it would be read (#2475), or
// that the restore can no longer see there (#2509 review, I1). One
// replaced by anything that isn't a regular file fails with the refusal of
// what is there instead (#2301).
var ErrKeptGone = errors.New("not read, as --skip-existing kept the file at its path when the objects this restore " +
	"reads were judged, and it is no longer there to keep, so its object may not have been judged")

// SetKeptTargets records targets, those of a BatchRestore call that
// --skip-existing kept (SkippedTargets) when the caller judged the objects
// the call reads, which needn't include the objects only they need. The call
// reads none of them: one it no longer keeps, as the file at its path has
// gone since, fails, unread, with ErrKeptGone, as its object may not have
// been judged (#2475), and one replaced by a symlink or a directory fails,
// unread, with its refusal (#2301). Before, the call decided again which files it keeps,
// and read the object of one gone since. A file at a target's path since is
// kept, as before, and read from nothing. Returns the receiver for chaining.
func (se *SelectiveExtractor) SetKeptTargets(targets []string) *SelectiveExtractor {
	se.kept = make(map[string]bool, len(targets))
	for _, t := range targets {
		se.kept[t] = true
	}
	return se
}

// SetFlatten toggles flat restore layout (destDir/<basename> per file) instead
// of the default dataset-relative layout. Returns the receiver for chaining.
// Handy for targeted restores where the caller just wants the file(s) in one
// directory. Two files with the same basename are refused (#908). A caller
// sets it, either way, when it has a --flatten for a refusal to offer.
func (se *SelectiveExtractor) SetFlatten(f bool) *SelectiveExtractor {
	se.flatten, se.offersFlatten = f, true
	return se
}

// SetNewestNameWins sets whether a restore whose files include names from
// different versions that this destination can't tell apart (they differ
// only in case, Unicode normalization or, on Windows, trailing dots and
// spaces) restores the newer version's file
// and leaves the older out, counted as superseded (#1043). Without it the
// restore is refused with ErrSupersededNames before anything is written
// (#1433): such a pair is a rename, or two files, and this can't tell which.
// Returns the receiver for chaining.
func (se *SelectiveExtractor) SetNewestNameWins(b bool) *SelectiveExtractor {
	se.newestNameWins = b
	return se
}

// SetConcurrency sets how many chunk groups (a chunk, or one direct-mode
// object) BatchRestore downloads and extracts at once. n <= 0 restores the
// default, DefaultRestoreConcurrency. Returns the receiver for chaining.
func (se *SelectiveExtractor) SetConcurrency(n int) *SelectiveExtractor {
	se.concurrency = n
	return se
}

// poolSize is the BatchRestore worker count.
func (se *SelectiveExtractor) poolSize() int {
	if se.concurrency > 0 {
		return se.concurrency
	}
	return DefaultRestoreConcurrency
}

// checksumMismatch reports whether restore-time verification is active for this
// entry and the given content fails it. It returns false (no mismatch, restore
// the bytes) only when verification is off or the entry has no recorded
// checksum. When the entry HAS a checksum recorded under an algorithm this build
// cannot recompute it fails CLOSED — returns true (CSH-SEC-005): the file is
// unverifiable, and with verification on we refuse it rather than silently
// writing unchecked bytes, so a manifest declaring an unknown algorithm cannot
// disable integrity checking. Callers must NOT pre-gate on the algorithm; route
// every checksummed entry through here so the fail-closed decision is honored.
func (se *SelectiveExtractor) checksumMismatch(entry *FileEntry, content []byte) bool {
	sum := sha256.Sum256(content)
	return se.digestMismatch(entry, sum[:])
}

// digestMismatch is checksumMismatch for content already hashed: sum is its
// SHA-256. The streaming paths hash bytes on their way to disk and decide with
// this before committing the file (#1034).
//
// #2689 review round 5: a file of an upload a prune before v0.52.0 merged
// into the version, read where a direct upload before v0.52.0 stored it
// (FileEntry.ancestorKey), is checked with verification off too. Its SHA-256
// is what binds it to the dataset (markCompactedAncestors). #2745: so is a
// --enable-dedup duplicate read by the key of another file of its upload
// there (FileEntry.dupKey).
//
// #2775 review, round 5: such a bound entry is checked against its SHA-256
// whatever algorithm the manifest read records. Its binding was judged by
// the SHA-256 the version that recorded it records, and a merged view takes
// the newest version's algorithm: under another, the entry's own bytes were
// refused as unverifiable.
func (se *SelectiveExtractor) digestMismatch(entry *FileEntry, sum []byte) bool {
	bound := boundBySHA256(se.manifest, entry)
	if (!se.verify && !bound) || entry.Checksum == "" {
		return false
	}
	if !bound && !canRecomputeChecksum(se.manifest.ChecksumAlgorithm) {
		return true // unverifiable algorithm: fail closed
	}
	return hex.EncodeToString(sum) != entry.Checksum
}

// boundBySHA256 reports whether f, a file of m, is bound to its key by its
// SHA-256: a merged file of a compacted version read where a direct upload
// before v0.52.0 stored it (FileEntry.ancestorKey), or an --enable-dedup
// duplicate read by the key of another file of its upload (FileEntry.dupKey,
// ownDuplicateKey). Its binding was judged by the SHA-256 the version that
// recorded it records, so every reader checks it against that SHA-256
// whatever algorithm m records (#2775 review, rounds 5 and 6): restore
// (digestMismatch) and verify --deep (DeepVerifier.verifyStandaloneObject).
// Such a file is a direct object read whole, never a chunk's member, so no
// frame or chunk check reads one.
func boundBySHA256(m *Manifest, f *FileEntry) bool {
	return f.ancestorKey || f.dupKey || ownDuplicateKey(m, f)
}

// restorePath maps a manifest FileEntry.Path to a destination path under
// destDir. By default it lays the file out relative to the manifest's
// SourcePath (the upload root), so `/home/u/project/data/a.txt` uploaded from
// root `/home/u/project` restores to `destDir/data/a.txt` — the intuitive,
// dataset-relative layout for full and targeted restores alike (#287). When
// se.flatten is set, the file lands at destDir/<basename>. In all cases the
// result is guaranteed to stay inside destDir (#282): manifests store absolute
// source paths and a crafted manifest could contain `..`, so leading
// slashes/volume and `.`/`..` segments are stripped and containment verified.
// On Windows a path it can't create is refused too (unwritableName).
func (se *SelectiveExtractor) restorePath(destDir, entryPath string) (string, error) {
	clean, err := se.restoreSegments(entryPath)
	if err != nil {
		return "", err
	}
	// #2092 review, L1: on Windows a Linux or macOS name's backslash would
	// be read as a separator (restoreSegments slashes it).
	if !se.windowsSource(entryPath) {
		if err := backslashUnwritable(entryPath, len(clean), se.offersFlatten); err != nil {
			return "", err
		}
	}

	out := filepath.Join(append([]string{destDir}, clean...)...)

	// Belt-and-suspenders: confirm the result is within destDir.
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return "", err
	}
	absOut, err := filepath.Abs(out)
	if err != nil {
		return "", err
	}
	if absOut != absDest && !strings.HasPrefix(absOut, absDest+string(filepath.Separator)) {
		return "", fmt.Errorf("%w %q: path escapes destination", errRefusingToRestore, entryPath)
	}
	// #2072: a name this destination can't create is refused before anything
	// is written for it, with the reason.
	if err := unwritableName(destDir, out, entryPath, se.offersFlatten); err != nil {
		return "", err
	}
	return out, nil
}

// RestoreRelativePath returns the path, in slash form and relative to the
// output directory, at which a restore of m writes the file the manifest
// records as entryPath, in the default layout (not --flatten). It fails, as
// the restore does, when entryPath has no safe path component. The shell
// browses these paths, so what it shows is where get writes a file, a Windows
// archive's `\`-separated paths included (#1620). It reads every path m
// records to judge one under a root of "." or none (#1886 review round 2),
// so for many paths use RestoreRelativePathFunc.
func RestoreRelativePath(m *Manifest, entryPath string) (string, error) {
	return RestoreRelativePathFunc(m)(entryPath)
}

// RestoreRelativePathFunc returns RestoreRelativePath for m, judging how m's
// paths are read once, for each path of m it is called with.
func RestoreRelativePathFunc(m *Manifest) func(entryPath string) (string, error) {
	se := &SelectiveExtractor{manifest: m}
	return func(entryPath string) (string, error) {
		clean, err := se.restoreSegments(entryPath)
		if err != nil {
			return "", err
		}
		return strings.Join(clean, "/"), nil
	}
}

// restoreSegments returns the path components, under the destination, that
// restorePath writes entryPath at.
func (se *SelectiveExtractor) restoreSegments(entryPath string) ([]string, error) {
	rel := se.relativeEntryPath(entryPath)

	if se.flatten {
		rel = filepath.Base(filepath.FromSlash(rel))
	}

	// Sanitize: slash-normalize, drop volume/leading slash and `.`/`..` segs.
	rel = filepath.ToSlash(rel)
	rel = strings.TrimPrefix(rel, filepath.VolumeName(entryPath))
	if se.windowsSource(entryPath) {
		rel = trimDrive(rel) // VolumeName knows drives only on Windows
	}
	rel = strings.TrimLeft(rel, "/")
	var clean []string
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		clean = append(clean, seg)
	}
	if len(clean) == 0 {
		return nil, fmt.Errorf("%w %q: no safe path components", errRefusingToRestore, entryPath)
	}
	return clean, nil
}

// restoreModTime stamps a restored file with the modification time the manifest
// recorded at upload. Archival restores should reproduce the source tree, not
// the time of the restore. A failure here is deliberately non-fatal: the file
// content is already correct on disk, and refusing the restore over a timestamp
// would be worse than an imprecise timestamp. (#311)
func restoreModTime(root *os.Root, relPath string, modTime time.Time) {
	if modTime.IsZero() {
		return
	}
	_ = root.Chtimes(relPath, modTime, modTime)
}

// destRoot opens destDir as an os.Root, the containment boundary every restore
// write goes through (#341).
//
// restorePath's own check is LEXICAL — it strips volume names, leading slashes
// and `.`/`..` segments and confirms the joined result is textually under
// destDir. That closes the crafted-manifest traversal of #282, but neither
// filepath.Abs nor filepath.Clean resolves symlinks, so a lexically-contained
// path can still escape the *filesystem* when a component inside destDir is a
// pre-existing symlink pointing elsewhere (CWE-59). With
// `destDir/cache -> /etc`, an ordinary entry `cache/passwd` passes containment
// and the OS follows the link. The hostile input is the destination's shape, not
// the manifest — a world-writable staging dir, a shared scratch mount, or an
// unpacked tarball that shipped its own symlinks is enough.
//
// os.Root resolves every component with openat(2) relative to a held directory
// descriptor and refuses any component that leaves the root. That also closes
// the TOCTOU window a check-then-write approach leaves open: a `Lstat` walk can
// verify a parent is a real directory and have it replaced with a symlink before
// the write lands, whereas os.Root re-validates at each open. It is the standard
// library's answer to exactly this class, and it behaves consistently across all
// the platforms goreleaser builds (linux, darwin, windows).
func destRoot(destDir string) (*os.Root, error) {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return nil, fmt.Errorf("create destination directory: %w", err)
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return nil, fmt.Errorf("open destination directory: %w", err)
	}
	return root, nil
}

// destRelPath converts the absolute output path restorePath produced back into a
// slash-separated path relative to destDir, for use with os.Root's methods
// (which take root-relative names). restorePath has already guaranteed lexical
// containment, so a failure here means a caller passed mismatched paths.
func destRelPath(destDir, outPath string) (string, error) {
	rel, err := filepath.Rel(destDir, outPath)
	if err != nil {
		return "", fmt.Errorf("relativize %q against %q: %w", outPath, destDir, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w %q: path escapes destination", errRefusingToRestore, outPath)
	}
	return filepath.ToSlash(rel), nil
}

// prepareParents creates the parent directories of relPath inside root, walking
// one component at a time and refusing any that already exists as a symlink. An
// ordinary pre-existing directory is reused as usual.
//
// root.MkdirAll would not be enough. os.Root refuses a symlink that leaves the
// root — the escape this issue is about — but a symlink pointing to another path
// *inside* destDir is still followed, so `dest/cache -> real` would silently
// divert `cache/config.txt` into `real/`. That is a correctness failure rather
// than an escape: a restore must reproduce the paths the manifest recorded.
func prepareParents(root *os.Root, relPath string) error {
	dir := path.Dir(relPath)
	if dir == "." || dir == "/" || dir == "" {
		return nil
	}
	var cur string
	for _, comp := range strings.Split(dir, "/") {
		if comp == "" || comp == "." {
			continue
		}
		if cur == "" {
			cur = comp
		} else {
			cur += "/" + comp
		}

		fi, err := root.Lstat(cur)
		if err == nil {
			if err := componentRefusal(cur, fi); err != nil {
				return err
			}
			continue
		}
		if err := root.Mkdir(cur, 0755); err != nil && !os.IsExist(err) {
			return fmt.Errorf("mkdir %s: %w", cur, err)
		}
	}
	return nil
}

// componentRefusal is prepareParents' refusal of a write under cur, a
// directory of a restore path inside the root, when fi, what Lstat finds
// there, is a symlink or isn't a directory, or nil.
func componentRefusal(cur string, fi os.FileInfo) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w under %s: path component is a symlink", errRefusingToRestore, cur)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w under %s: path component is not a directory", errRefusingToRestore, cur)
	}
	return nil
}

// leafRefusal is createAtomic's refusal of a write of relPath, inside the
// root, when fi, what Lstat finds there, is a symlink or a directory, or
// nil. A file is written over a directory only by renaming it there, which
// fails once the whole file is written (#2193).
func leafRefusal(relPath string, fi os.FileInfo) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w %s: destination path is a symlink", errRefusingToRestore, relPath)
	}
	if fi.IsDir() {
		return fmt.Errorf("%w %s: destination path is a directory", errRefusingToRestore, relPath)
	}
	return nil
}

// keptGone is nil where entry, a file the caller saw --skip-existing keep
// (SetKeptTargets) and that the existing-file policy didn't keep now, has
// gone from its path in root, under destDir, since (#2475). #2509 review,
// round 2, L1: an Lstat of the path that fails otherwise, as it does once a
// directory of it lost its search bit, doesn't say the file is gone, and a
// retry that finds the same can't restore it, so the file fails with that
// error, which marks a job failed. One there again by now is counted gone
// too: it was gone when the policy looked, and a retry judges it afresh.
func (se *SelectiveExtractor) keptGone(root *os.Root, destDir string, entry *FileEntry) error {
	out, err := se.restorePath(destDir, entry.Path)
	if err != nil {
		return err
	}
	rel, err := destRelPath(destDir, out)
	if err != nil {
		return err
	}
	if _, err := root.Lstat(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("not read, as --skip-existing kept the file at its path when the objects this restore "+
			"reads were judged, and whether it is still there can't be told: %w", err)
	}
	return nil
}

// keptRefusal is --skip-existing's refusal to keep fi, what Lstat finds at
// relPath inside the root, as the file restored there, or nil (#2301). Only
// a regular file is kept. A symlink or a directory is refused as a write
// over it is (leafRefusal), and anything else that isn't a regular file (a
// FIFO, a socket, a device) too: none of them is the file, so keeping one
// counted the file "Kept (existing)" and exited 0 with no copy of it.
func keptRefusal(relPath string, fi os.FileInfo) error {
	if err := leafRefusal(relPath, fi); err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w %s: destination path is not a regular file", errRefusingToRestore, relPath)
	}
	return nil
}

// blockedPath is the refusal of a write of rel, a slash path inside root,
// that the destination as it is refuses, or nil (#2193): a directory of its
// path that is a symlink or not a directory (componentRefusal), and, under
// policy ExistingOverwrite, a symlink or a directory at rel itself
// (leafRefusal). #2301: under ExistingSkip, anything at rel but a regular
// file (keptRefusal), which is kept. Under ExistingRefuse, anything at rel
// is the existing-file policy's (checkExisting), which refuses the whole
// restore. A directory that isn't there yet is made as the file is written,
// and holds nothing, so nothing under it is looked at. An Lstat that fails
// otherwise is the write's to report.
func blockedPath(root *os.Root, rel string, policy ExistingFilePolicy) error {
	names := strings.Split(rel, "/")
	for i := 1; i < len(names); i++ {
		cur := path.Join(names[:i]...)
		fi, err := root.Lstat(cur)
		if err != nil {
			return nil
		}
		if err := componentRefusal(cur, fi); err != nil {
			return err
		}
	}
	fi, err := root.Lstat(rel)
	if err != nil {
		return nil
	}
	switch policy {
	case ExistingOverwrite:
		return leafRefusal(rel, fi)
	case ExistingSkip:
		return keptRefusal(rel, fi)
	default:
		return nil
	}
}

// blockedTargets is #2193's refusals of a restore of entries to destDir, by
// the index of each entry it refuses: one whose path the destination, inside
// root, refuses a write of as it is (blockedPath), with the error the write
// would fail with, after the file's recorded path, as a frame's restore
// gives it (restoreFile). The restore fetched the file's chunk, or a
// Glacier restore paid for its retrieval, and then failed it, and the files
// after it in its chunk. Entries refused already, by done, aren't asked
// again.
func (se *SelectiveExtractor) blockedTargets(root *os.Root, destDir string, entries []*FileEntry,
	done map[int]error) map[int]error {
	refused := map[int]error{}
	for i, e := range entries {
		if e == nil || done[i] != nil {
			continue
		}
		out, err := se.restorePath(destDir, e.Path)
		if err != nil {
			continue
		}
		rel, err := destRelPath(destDir, out)
		if err != nil {
			continue
		}
		if err := blockedPath(root, rel, se.existing); err != nil {
			refused[i] = fmt.Errorf("%s: %w", e.Path, err)
		}
	}
	return refused
}

// atomicFile is a restore target being written. The bytes go to a temporary file
// in the destination's directory, which replaces the destination only once it is
// complete and synced (#907).
//
// Restore used to open the destination itself with O_TRUNC and remove it when the
// write failed. Restoring over an existing file from a truncated chunk, onto a full
// disk, or through a crash therefore first emptied the user's file and then
// deleted it: the restore failed AND the local copy was gone. Now a failure removes
// only the temporary file, and the existing file is untouched until a complete
// replacement is ready.
type atomicFile struct {
	root *os.Root
	rel  string      // destination, relative to root
	tmp  string      // temporary file, relative to root
	mode os.FileMode // permission bits the file gets at commit (#974)
	f    *os.File
	// check is the extractor's atWrite, for a test; nil is aliasedAtWrite.
	check func(root *os.Root, rel string) error
	// noReplace makes the publish refuse to replace what is at the
	// destination (renameNoReplace, #2615): set for a restore whose policy
	// keeps what is there (SelectiveExtractor.restoring).
	noReplace bool
	// published is what the restore's publishes into a's root share
	// (renameNoReplace): the locks a publish without the kernel's no-replace
	// rename holds from its look at the name to its rename, so the
	// publishes into one directory take that path one at a time, and the
	// filesystems there that have no such rename.
	published *publishes
	// dev is the filesystem the temporary file is on (deviceOf), which a
	// publish without the kernel's no-replace rename records that
	// filesystem's answer by (publishes).
	dev device
	// finished is set once finish has closed the temporary file, so a file
	// a publish refused can be committed as another name (commitAs).
	finished bool
	// discarded is set once discard has removed the temporary file, or said
	// it couldn't, so a later abort says nothing again (#2533).
	discarded bool
}

// defaultRestoreMode is the mode of a restored file when nothing records one and
// it replaces no existing file.
const defaultRestoreMode os.FileMode = 0o644

// archivedPerm returns the permission bits of an archived mode, with setuid,
// setgid and sticky dropped: a restore must not mint a setuid binary from an
// archive.
func archivedPerm(mode int64) os.FileMode {
	return os.FileMode(mode & 0o777)
}

// restoreMode picks the permission bits for a restored file. When recorded is
// set, they are the archived mode's bits, 0000 included: a tar header always
// records the mode, and a direct-upload entry does since v0.47.0 (#1241). A
// recorded 0 used to count as "no mode", so a 0000 file such as /etc/shadow
// restored as 0644, readable by every user (#1342). With no recorded mode (a
// direct upload before v0.47.0, or a frame whose member header lies in an
// earlier frame), they are the bits of the regular file being replaced, so an
// --overwrite doesn't widen a 0600 file to 0644 (#974), else
// defaultRestoreMode.
func restoreMode(root *os.Root, relPath string, mode int64, recorded bool) os.FileMode {
	if recorded {
		return archivedPerm(mode)
	}
	if fi, err := root.Lstat(relPath); err == nil && fi.Mode().IsRegular() {
		return fi.Mode().Perm()
	}
	return defaultRestoreMode
}

// restoreTempPrefix starts every restore temporary file's name.
const restoreTempPrefix = ".cargoship-restore-"

// isRestoreTemp is whether name is a restore temporary file's, as
// createAtomic names one: restoreTempPrefix, 24 lower-case hex digits and
// ".tmp".
func isRestoreTemp(name string) bool {
	hexPart, ok := strings.CutPrefix(name, restoreTempPrefix)
	if !ok {
		return false
	}
	hexPart, ok = strings.CutSuffix(hexPart, ".tmp")
	if !ok || len(hexPart) != 24 {
		return false
	}
	for _, c := range hexPart {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// maxStaleTempsNamed is how many stale temporary files warnStaleTemps names;
// it counts the rest.
const maxStaleTempsNamed = 5

// warnStaleTemps names, on se's warnings, the restore temporary files
// already in the directories that the restore of entries writes to, before
// it writes any (#2619). A restore or download stopped as it wrote a file,
// as a Ctrl-C ended one before v0.55.0, left that file's temporary file, its
// bytes part-written or whole, and a rerun said nothing of it, so a later
// upload or sync of the destination stored it. Each is left as it is: a
// restore running into the same directory now may be writing it.
//
// It looks in the directory of each file restored and at the top of the
// destination, where a duplicate's scratch file is written, and not in
// others: a restore of other files there left those.
//
// #2646 review: it leaves out every name the manifest holds a file under,
// wherever it holds it (heldTempNames). #2619 let a sync store a temporary
// file, so an upload made before the fix can hold one, which a restore wrote
// at its path; the warning named that, the user's file, as one to delete.
func (se *SelectiveExtractor) warnStaleTemps(root *os.Root, destDir string, entries []*FileEntry) {
	dirs := []string{"."}
	seen := map[string]bool{".": true}
	for _, e := range entries {
		if e == nil {
			continue
		}
		out, err := se.restorePath(destDir, e.Path)
		if err != nil {
			continue
		}
		rel, err := destRelPath(destDir, out)
		if err != nil {
			continue
		}
		if d := path.Dir(rel); !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	var named []string
	var held map[string]bool
	n := 0
	for _, d := range dirs {
		for _, name := range restoreTempsIn(root, d) {
			if held == nil {
				held = se.heldTempNames()
			}
			if held[name] {
				continue
			}
			n++
			if len(named) < maxStaleTempsNamed {
				named = append(named, fmt.Sprintf("%q", filepath.Join(root.Name(), filepath.FromSlash(path.Join(d, name)))))
			}
		}
	}
	if n == 0 {
		return
	}
	list := strings.Join(named, ", ")
	if n > len(named) {
		list += fmt.Sprintf(" and %d more", n-len(named))
	}
	_, _ = fmt.Fprintf(se.warnings(), "⚠️  %d temporary file(s) of a restore or download are already in the "+
		"directories this one writes to: %s. A restore or download stopped as it wrote a file leaves one, holding that "+
		"file's bytes, whole or part-written. The upload holds no file under these names, and this one leaves them as "+
		"they are. Unless one is a file of yours, delete them once no restore or download into %s is running, so "+
		"that an upload or sync of the directory doesn't store them\n", n, list, destDir)
}

// heldTempNames is the names, in restore temporary files' form
// (isRestoreTemp), that the manifest holds a file under, in any directory
// (#2646 review). A name is a path's last element after either separator, so
// that one whose `\` the restore takes for a separator is held too.
func (se *SelectiveExtractor) heldTempNames() map[string]bool {
	held := map[string]bool{}
	for i := range se.manifest.Files {
		name := se.manifest.Files[i].Path
		if j := strings.LastIndexAny(name, `/\`); j >= 0 {
			name = name[j+1:]
		}
		if isRestoreTemp(name) {
			held[name] = true
		}
	}
	return held
}

// restoreTempsIn is the names of the restore temporary files in dir, inside
// root (isRestoreTemp). A directory that isn't there, or can't be read, has
// none: the restore says why it can't write there as it writes.
func restoreTempsIn(root *os.Root, dir string) []string {
	f, err := root.Open(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var temps []string
	for {
		names, err := f.Readdirnames(1024)
		for _, name := range names {
			if isRestoreTemp(name) {
				temps = append(temps, name)
			}
		}
		if err != nil {
			sort.Strings(temps)
			return temps
		}
	}
}

// createAtomic starts writing relPath inside root, refusing to write through a
// symlink at the leaf, or over a directory there (leafRefusal, #2193). The
// file gets mode's permission bits when it is committed.
//
// os.Root alone already refuses a leaf symlink that points outside the root —
// the escape #341 is about. The extra Lstat rejects a leaf symlink pointing
// *inside* the root too, because a restore should write the file it was asked to
// write rather than whatever a link at that path names. That second case is a
// correctness guard, not a containment one, and it has an unavoidable TOCTOU
// window. Containment does not depend on it: os.Root re-validates every component
// at open time, and the final rename replaces the link itself rather than
// following it.
//
// The temporary file is created 0600, so a file being restored is never more
// readable than its final mode while it is written (#974). Its name has a fixed
// length rather than embedding the basename: the longer name pushed a legal
// 220–255 byte basename past NAME_MAX, and the restore failed with ENAMETOOLONG
// (#977).
func createAtomic(root *os.Root, relPath string, mode os.FileMode) (*atomicFile, error) {
	if fi, err := root.Lstat(relPath); err == nil {
		if err := leafRefusal(relPath, fi); err != nil {
			return nil, err
		}
	}
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, fmt.Errorf("create %s: temporary name: %w", relPath, err)
	}
	dir, _ := path.Split(relPath)
	tmp := dir + restoreTempPrefix + hex.EncodeToString(suffix[:]) + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", relPath, err)
	}
	return &atomicFile{root: root, rel: relPath, tmp: tmp, mode: mode & os.ModePerm, f: f, dev: deviceOf(f)}, nil
}

// Write implements io.Writer.
func (a *atomicFile) Write(p []byte) (int, error) { return a.f.Write(p) }

// commit applies the file's mode, syncs and closes the temporary file, checking
// both, then renames it over the destination. On any failure the temporary
// file is removed and the destination is left as it was.
//
// A chmod failure is not fatal, like restoreModTime's: the content is correct,
// and the file is left 0600, never wider than intended. Some network and FUSE
// filesystems refuse chmod outright.
func (a *atomicFile) commit() error {
	if err := a.finish(); err != nil {
		return err
	}
	return a.publish()
}

// finish does commit's first half: it applies the mode, then syncs and closes
// the temporary file, so the file can wait, holding no descriptor, to be
// published or aborted (#978). On failure the temporary file is removed.
func (a *atomicFile) finish() error {
	if a.finished {
		// #2615: refused as it was published, it is committed as another
		// name, with that one's mode.
		_ = a.root.Chmod(a.tmp, a.mode)
		return nil
	}
	_ = a.f.Chmod(a.mode)
	if err := a.f.Sync(); err != nil {
		return withLeft(fmt.Errorf("write %s: sync: %w", a.rel, err), a.abort())
	}
	if err := a.f.Close(); err != nil {
		return withLeft(fmt.Errorf("write %s: close: %w", a.rel, err), a.discard())
	}
	a.finished = true
	return nil
}

// publish does commit's second half: it renames the finished temporary file
// over the destination. On failure the temporary file is removed. A name
// that opens another file, as that file's 8.3 short name, is refused before
// anything is written for it (aliasedTargets, #2071), and again here, for a
// file another process made meanwhile (aliasedAtWrite, #2105 item 4).
func (a *atomicFile) publish() error {
	if err := a.tryPublish(); err != nil {
		if isWriteRefusal(err) {
			return withLeft(err, a.discard())
		}
		return err
	}
	return nil
}

// tryPublish is publish, but for a file the write-time check refuses
// (refusalAt): that one is left finished, unpublished, for the caller to read
// another file's bytes from and then abort (#2105 review, L1).
func (a *atomicFile) tryPublish() error {
	if err := a.refusalAt(a.rel); err != nil {
		return err
	}
	return a.rename()
}

// rename renames the finished temporary file over the destination. On
// failure the temporary file is removed, or the failure names it as left
// (discard, #2533): a directory that refuses the rename, as an ACL that
// lets a file be made and none be removed does, refuses the remove too.
//
// #2615: with noReplace, something at the destination, or at a name its
// directory takes as the same one, refuses the rename, and that file alone
// fails, as one the write-time check refuses does (aliasedWriteError): it
// is left finished, for the caller to read another file's bytes from and
// then abort (tryPublish), or to commit as another name (commitAs). So
// does a look at the name that failed (errLookFailed).
func (a *atomicFile) rename() error {
	if !a.noReplace {
		if err := a.root.Rename(a.tmp, a.rel); err != nil {
			return withLeft(fmt.Errorf("write %s: %w", a.rel, err), a.discard())
		}
		return nil
	}
	err := renameNoReplace(a.root, a.published, a.dev, a.tmp, a.rel)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrExist):
		return &aliasedWriteError{takenRefusal(a.rel)}
	case errors.Is(err, errLookFailed):
		// The #2640 review's third round, item 2: a look at the name that
		// failed, as an ESTALE or a timeout on NFS or SMB, fails this file
		// alone, as a refusal does, so a chunk's files after it are still
		// written. It failed them all.
		return &aliasedWriteError{fmt.Errorf("write %s: %w", a.rel, err)}
	}
	return withLeft(fmt.Errorf("write %s: %w", a.rel, err), a.discard())
}

// takenRefusal is the refusal of a write of rel, as its file is published,
// over what is at its name then, which the restore didn't find there when it
// checked the destination (#2615).
func takenRefusal(rel string) error {
	return fmt.Errorf("refusing to restore %s: something is at that name now, which wasn't when the restore checked "+
		"the destination: another file of the restore whose name the directory takes as the same one, as a directory "+
		"or volume under the destination that ignores case or Unicode normalization does, or one written there since; "+
		"it is left as it is. Restore the files to a new directory on a filesystem that keeps both names, or "+
		"restore each with --file to a directory of its own", rel)
}

// refusalAt is the write-time check of rel, inside a's root (aliasedAtWrite,
// #2105 item 4, or a test's check): an *aliasedWriteError, or nil.
func (a *atomicFile) refusalAt(rel string) error {
	if a.check != nil {
		return a.check(a.root, rel)
	}
	return aliasedAtWrite(a.root, rel)
}

// isWriteRefusal is whether err is the write-time check's refusal of one
// file (aliasedWriteError), which fails that file alone.
func isWriteRefusal(err error) bool {
	var aliased *aliasedWriteError
	return errors.As(err, &aliased)
}

// commitAs commits the file to rel, inside the same root, instead of the
// destination it was created for, with mode's permission bits. Like
// createAtomic it refuses a symlink or a directory at rel (leafRefusal). A
// rel it refuses so, or that the write-time check refuses (refusalAt), is
// refused before anything else, and a is left as it was, to be committed as
// another name or aborted (#2105 review, L1). The #3179 review, round 2, B:
// a symlink there removed a, and a directory there failed its rename, which
// removed it too, so the next duplicate it was for had no bytes to be
// written from.
func (a *atomicFile) commitAs(rel string, mode os.FileMode) error {
	if fi, err := a.root.Lstat(rel); err == nil {
		if err := leafRefusal(rel, fi); err != nil {
			return err
		}
	}
	if err := a.refusalAt(rel); err != nil {
		return err
	}
	a.rel, a.mode = rel, mode&os.ModePerm
	if err := a.finish(); err != nil {
		return err
	}
	return a.rename()
}

// abort discards the temporary file, and returns nil, or what it left
// (discard). The destination is never touched.
func (a *atomicFile) abort() error {
	_ = a.f.Close()
	return a.discard()
}

// discard removes the temporary file. When it can't, it returns a
// *tempLeft, the error that names the file as left there: where it is,
// escaped, why, and when it can be deleted (#2533). A directory whose ACL
// lets a file be made and none be removed (macOS), or with the append-only
// attribute (Linux), refused the rename and then the remove, and the file's
// bytes were left under a .cargoship-restore-<hex>.tmp name, unsaid, as a
// probe's file was (#2490). The same ACL or attribute usually keeps the
// user from deleting it too. One already gone, as after it was renamed into
// place, is nothing left; so is one discard has already tried to remove, and
// named, if it was left.
func (a *atomicFile) discard() error {
	if a.discarded {
		return nil
	}
	a.discarded = true
	err := a.root.Remove(a.tmp)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return &tempLeft{path: filepath.Join(a.root.Name(), filepath.FromSlash(a.tmp)), why: errOf(err)}
}

// tempLeft is what discard left: the temporary file at path, which it
// couldn't remove, for why. Said in a file's failure, it says the file's
// bytes are there, and not that they are the file's: discarded after a
// checksum mismatch, they aren't (#2552 review, N2).
type tempLeft struct {
	path string
	why  error
}

func (l *tempLeft) Error() string {
	return fmt.Sprintf("its temporary file %q, holding the bytes written for it (not a restored copy), is left there, "+
		"as it couldn't be removed (%v): %s", l.path, l.why, deleteLeftOnce)
}

// withLeft is err, a file's failure, and then left, what discarding its
// temporary file left there (discard), when it left one; left is said, not
// wrapped, so it doesn't change what err is (leftBehind).
func withLeft(err, left error) error {
	if left == nil {
		return err
	}
	if err == nil {
		return left
	}
	return &leftBehind{err: err, left: left}
}

// leftBehind is withLeft's error: err, and then left, which is said in it,
// and found by tempsLeftIn, but isn't unwrapped, so errors.Is and As judge
// err alone.
type leftBehind struct{ err, left error }

func (e *leftBehind) Error() string { return e.err.Error() + "; " + e.left.Error() }

// Unwrap returns err, the failure.
func (e *leftBehind) Unwrap() error { return e.err }

// tempsLeftIn returns, after out, each temporary file err says is left
// there (withLeft), however deep in it.
func tempsLeftIn(err error, out []*tempLeft) []*tempLeft {
	switch e := err.(type) {
	case nil:
	case *tempLeft:
		out = append(out, e)
	case *leftBehind:
		out = tempsLeftIn(e.left, tempsLeftIn(e.err, out))
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			out = tempsLeftIn(inner, out)
		}
	case interface{ Unwrap() error }:
		out = tempsLeftIn(e.Unwrap(), out)
	}
	return out
}

// warnTempsLeft says on the restore's warnings each temporary file err, a
// failure, says is left there. The #3179 review, round 3, finding 2: a
// failure's entry of RestoreStats.Errors said it, and a failure no entry
// records whole, as those a walk's summary folds in (moreNotRestored), and
// those past the entries' cap (maxRecordedErrors), said it nowhere.
func (se *SelectiveExtractor) warnTempsLeft(err error) {
	left := tempsLeftIn(err, nil)
	if len(left) == 0 {
		return
	}
	se.errMu.Lock() // groups fail concurrently
	defer se.errMu.Unlock()
	for _, l := range left {
		_, _ = fmt.Fprintf(se.warnings(), "⚠️  Couldn't remove %q, a temporary file holding bytes the restore wrote "+
			"(not a restored copy), so it is left there (%v): %s\n", l.path, l.why, deleteLeftOnce)
	}
}

// writeContained writes data to relPath inside root with mode's permission
// bits, atomically and with the same symlink refusal as createAtomic.
func writeContained(root *os.Root, relPath string, data []byte, mode os.FileMode) error {
	a, err := createAtomic(root, relPath, mode)
	if err != nil {
		return err
	}
	return a.writeAll(data)
}

// writeAll writes data to a, then commits it.
func (a *atomicFile) writeAll(data []byte) error {
	if _, err := a.Write(data); err != nil {
		return withLeft(fmt.Errorf("write %s: %w", a.rel, err), a.abort())
	}
	return a.commit()
}

// restoring returns a, a file of se's restore, with the checks its publish
// takes: the write-time check (atWrite, #2105 item 4), and, unless se
// replaces what is at the destination (--overwrite), a rename that replaces
// nothing there (noReplace, #2615). The policy's check of the destination
// runs once, before anything is written (checkExisting), so a file at the
// name since, as another file of the restore whose name a directory under
// the destination takes as the same one, was replaced, and both counted as
// restored.
func (se *SelectiveExtractor) restoring(a *atomicFile) *atomicFile {
	a.check = se.atWrite
	a.noReplace = se.existing != ExistingOverwrite
	a.published = se.publishesOf(a.root)
	return a
}

// heldPublishes is what the publishes into a destination share, and how
// many restores there hold it.
type heldPublishes struct {
	*publishes
	restores int
}

// holdPublishes makes what se's publishes into root share (publishes), or
// holds what another restore there made, for a restore into root, and
// returns the func that lets go of it as the restore returns. The last to
// let go drops it (the #2640 review's second round, item 3): the extractor
// kept it for its life, a long `cargoship shell` session's.
func (se *SelectiveExtractor) holdPublishes(root *os.Root) (release func()) {
	name := root.Name()
	se.pubsMu.Lock()
	defer se.pubsMu.Unlock()
	if se.pubs == nil {
		se.pubs = map[string]*heldPublishes{}
	}
	h := se.pubs[name]
	if h == nil {
		h = &heldPublishes{publishes: &publishes{publishHooks: se.publish}}
		se.pubs[name] = h
	}
	h.restores++
	return func() {
		se.pubsMu.Lock()
		defer se.pubsMu.Unlock()
		if h.restores--; h.restores == 0 {
			delete(se.pubs, name)
		}
	}
}

// publishesOf is what se's publishes into root share (holdPublishes). A
// write outside a restore that holds it shares nothing.
func (se *SelectiveExtractor) publishesOf(root *os.Root) *publishes {
	se.pubsMu.Lock()
	defer se.pubsMu.Unlock()
	if h := se.pubs[root.Name()]; h != nil {
		return h.publishes
	}
	return &publishes{publishHooks: se.publish}
}

// relativeEntryPath returns entryPath, in slash form, relative to the
// manifest's SourcePath (the upload root) when it sits under it; otherwise it
// returns entryPath in slash form (the sanitizer in restorePath still makes it
// destDir-safe). This is what makes the default layout dataset-relative rather
// than rooted at "/".
//
// The root is slashed as the path is: a Windows writer's relative root,
// "data", says nothing of its OS, but `data\sub\y.txt` under it does (#1836).
// Its case is folded too (pathReading.folds), as the root rule folds it, so
// a chain merged from versions that spell the root two ways, `C:\Data` and
// `c:\data`, restores each file at its place under the root (#1826). A
// prune places each file so too (restoredAt).
func (se *SelectiveExtractor) relativeEntryPath(entryPath string) string {
	return se.paths().relative(entryPath)
}

// windowsSourcePath reports whether p is an absolute Windows path: a drive
// letter and separator (`C:\`, `C:/`), or a UNC path (`\\server\share`).
func windowsSourcePath(p string) bool {
	return (hasDrive(p) && len(p) > 2 && (p[2] == '\\' || p[2] == '/')) || strings.HasPrefix(p, `\\`)
}

// hasDrive reports whether p starts with a drive letter and colon ("C:").
func hasDrive(p string) bool {
	return len(p) >= 2 && p[1] == ':' && ('a' <= p[0] && p[0] <= 'z' || 'A' <= p[0] && p[0] <= 'Z')
}

// windowsSource reports whether entryPath was written from a Windows source,
// as the root rule judges it (pathReading): by the manifest's SourcePath, by
// entryPath itself, or under a root of "." or none by every path the
// manifest records (#1836, #1886 review round 2). Only an absolute Windows
// root counted, so a Windows writer's relative root's `\` paths restored
// flat on POSIX.
func (se *SelectiveExtractor) windowsSource(entryPath string) bool {
	return se.paths().windowsFile(entryPath)
}

// paths is how se reads its manifest's paths (readingOf), judged once.
func (se *SelectiveExtractor) paths() pathReading {
	se.readingOnce.Do(func() { se.reading = readingOf(se.manifest.SourcePath, se.manifest.Files) })
	return se.reading
}

// slashPath returns a manifest path in slash form (#1047). An archive written
// on Windows can record `\`-separated names, and there `\` can only be a
// separator: Windows forbids it in a name. On Unix, though, `\` is an ordinary
// filename character, which filepath.ToSlash rightly leaves alone, so such an
// archive restored every file flat, with the whole Windows path as its name.
// Paths from any other source keep their `\`.
func (se *SelectiveExtractor) slashPath(p string) string {
	if se.windowsSource(p) {
		return strings.ReplaceAll(p, `\`, "/")
	}
	return filepath.ToSlash(p)
}

// trimDrive removes a leading drive letter ("C:") from a Windows path in slash
// form.
func trimDrive(p string) string {
	if hasDrive(p) {
		return p[2:]
	}
	return p
}

// ChunkKeysForPaths returns the deduplicated set of S3 chunk keys that contain
// the requested file paths. Unknown paths are silently skipped. Use this to
// obtain the keys for a Glacier pre-flight check before calling BatchRestore.
//
// Keys are returned in RESOLVED form — the real object key within the bucket,
// as a restore fetches it. Manifests record S3Key relative to the
// manifest Prefix, so the raw value addresses no object in a prefixed archive
// and a pre-flight HeadObject on it 404s (#334).
//
// Targets are resolved with the same matching BatchRestore uses, so the keys
// returned describe exactly what a subsequent restore will download. Resolving
// them differently is how the pre-flight check came to silently pass on
// basename targets while the restore itself succeeded on a different set (#334).
func (se *SelectiveExtractor) ChunkKeysForPaths(paths []string) []string {
	seen := make(map[string]struct{})
	var keys []string
	for _, p := range paths {
		entry := se.resolveEntry(p)
		if entry == nil || entry.S3Key == "" {
			continue // #3163: a file with no key is in no object (ErrNotStored)
		}
		key := se.resolveKey(entry.S3Key)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	return keys
}

// RefusedTarget is a target of a restore that the restore fails before it
// fetches anything for it, with the refusal it fails with.
type RefusedTarget struct {
	Target string // as the restore was given it
	Path   string // the path the manifest records for it
	Err    error  // the refusal, which names the file and why
}

// UnwritableTargets returns each of targets, resolved as BatchRestore resolves
// them, that BatchRestore fails before it fetches anything for it, with the
// refusal it fails it with: one whose path under destDir the destination
// can't create (#2072), and one written through a name of the 8.3 alias form
// that opens another file or directory already there (#2071 step 3,
// aliasedTargets; #2112). Only Windows refuses either. #2193: and, on any
// platform, one whose path the destination refuses a write of
// (blockedTargets): a directory of it that is a regular file or a symlink,
// or under --overwrite a symlink or a directory at the file's own path, or
// under --skip-existing anything there but a regular file (#2301). A
// restore asks it before it requests a Glacier retrieval, which is paid, so
// that it requests none of a chunk that only such files need (#2104). The
// second and third are asked of the destination as it is then (aliasedThere,
// blockedThere). #3163: and, first, one the manifest records no object for
// (notStored), whose read named the key the read prefix alone names: the
// other checks don't see it (stored), as BatchRestore's don't. A copy the
// restore leaves out for a stored one (#902, #1972) isn't refused so: it is
// left out (copiesLeftOut), as BatchRestore leaves it out first. A target
// that names no file is BatchRestore's to report. #3185: nor is one whose
// name a newer version's supersedes under --newest-name-wins, which the
// restore doesn't write: the restore's selection is made first (fetched),
// by the answers of its probes of destDir (ProbeDestination).
func (se *SelectiveExtractor) UnwritableTargets(targets []string, destDir string) []RefusedTarget {
	all := se.resolveEntries(targets)
	return se.unwritableOf(targets, destDir, all, se.fetched(destDir, all))
}

// unwritableOf is UnwritableTargets of targets, resolved as all, judging
// only entries, those of all the restore writes (fetched, RetrievedTargets).
func (se *SelectiveExtractor) unwritableOf(targets []string, destDir string, all, entries []*FileEntry) []RefusedTarget {
	aliased := se.aliasedThere(destDir, stored(entries))
	blocked := se.blockedThere(destDir, stored(entries), aliased)
	leftOut := se.copiesLeftOut(all)
	var refused []RefusedTarget
	for i, target := range targets {
		e := entries[i]
		if e == nil {
			continue
		}
		var unwritable *unwritableError
		if err := notStored(e); err != nil && !leftOut[e.Path] {
			refused = append(refused, RefusedTarget{Target: target, Path: e.Path, Err: err})
		} else if _, err := se.restorePath(destDir, e.Path); errors.As(err, &unwritable) {
			refused = append(refused, RefusedTarget{Target: target, Path: e.Path, Err: err})
		} else if err := aliased[i]; err != nil {
			refused = append(refused, RefusedTarget{Target: target, Path: e.Path, Err: err})
		} else if err := blocked[i]; err != nil {
			refused = append(refused, RefusedTarget{Target: target, Path: e.Path, Err: err})
		}
	}
	return refused
}

// refusedUnfetched is the first refusal of these that batchRestore fails
// entry with before it fetches anything for it, or nil. #2072: a name the
// destination can't create fails, with the reason, and isn't fetched. Found
// as a chunk's stream wrote it, it stopped the stream, and failed the files
// after it too. Then aliased, its refusal as a name Windows opens as
// another's (#2071 step 3), and merged, a merged file's whose read couldn't
// tell it is the dataset's (CompactedRootRefused).
func (se *SelectiveExtractor) refusedUnfetched(destDir string, entry *FileEntry, aliased, merged error) error {
	var unwritable *unwritableError
	if _, err := se.restorePath(destDir, entry.Path); errors.As(err, &unwritable) {
		return err
	}
	if aliased != nil {
		return aliased
	}
	return merged
}

// notStored refuses e when the manifest records no object for it: its S3Key
// is empty (#3163). It names no data, of a chunk or of its own, so nothing
// can restore it. A read of it named the object at the read prefix's own
// key, and under --no-verify wrote whatever was there, a folder marker's 0
// bytes too, as the file. A nil e, a target that names no file, isn't
// refused here.
func notStored(e *FileEntry) error {
	if e == nil || e.S3Key != "" {
		return nil
	}
	return fmt.Errorf("%s: %w (its s3_key is empty), so nothing holds its data", e.Path, ErrNotStored)
}

// copiesLeftOut is the paths of the copies a restore of entries leaves out
// of the files it holds under two or more spellings of their source root
// (decideCopies, #1972), or none when it refuses them, which CheckKeepCopies
// reports.
func (se *SelectiveExtractor) copiesLeftOut(entries []*FileEntry) map[string]bool {
	left, err := se.decideCopies(se.placesOfCopies(entries))
	if err != nil || len(left) == 0 {
		return nil
	}
	out := make(map[string]bool, len(left))
	for _, c := range left {
		out[c.path] = true
	}
	return out
}

// stored returns entries, by index, with nil for each that notStored
// refuses, for the passes that decide by what is at a file's path at the
// destination: the existing-file policy, aliases and blocked paths. A file
// the manifest records no object for writes nothing, and is decided first,
// as not stored, by the pre-flight, a dry run and the restore alike, so none
// of those passes sees it (the #3175 review, round 1). Under
// --skip-existing the restore kept such a file that was there, as a kept
// target (SetKeptTargets) it was called gone, and under the default policy
// a file at its path refused the whole restore, where the pre-flight
// refused only that file. Which of a path's names is its file is decided
// before (outputCollisions): of a version's two copies, the one never
// stored is left out for the stored one (#902, #1972).
func stored(entries []*FileEntry) []*FileEntry {
	out := make([]*FileEntry, len(entries))
	for i, e := range entries {
		if notStored(e) == nil {
			out[i] = e
		}
	}
	return out
}

// SkippedTargets returns each of targets, resolved as BatchRestore resolves
// them, that BatchRestore keeps at destDir rather than restores, under
// --skip-existing (ExistingSkip): a regular file is already at its path
// (checkExisting). Anything else there, a directory or a symlink, is
// refused, not kept (#2301): UnwritableTargets returns it. A restore's Glacier pre-flight leaves the chunks only they
// need out of the retrieval it requests, which is paid (#2234), as it leaves
// out those only UnwritableTargets need: it requested and paid for a chunk
// whose every file it then kept. One UnwritableTargets refuses isn't kept, as
// BatchRestore fails it first. It is asked of the destination as it is then,
// and writes nothing: a destDir that isn't there holds nothing to keep. Under
// any other policy it returns none. #3163: nor is one the manifest records
// no object for (notStored), which BatchRestore fails first, whatever is at
// its path (stored, the #3175 review, round 1). #3185: nor is one whose
// name a newer version's supersedes, which the restore doesn't write
// (fetched), as UnwritableTargets leaves it.
func (se *SelectiveExtractor) SkippedTargets(targets []string, destDir string) []string {
	if se.existing != ExistingSkip || len(targets) == 0 {
		return nil
	}
	return se.keptOf(targets, destDir, se.fetched(destDir, se.resolveEntries(targets)))
}

// keptOf is SkippedTargets of targets, judging only entries, those of them,
// by index, the restore writes (fetched, RetrievedTargets).
func (se *SelectiveExtractor) keptOf(targets []string, destDir string, entries []*FileEntry) []string {
	if se.existing != ExistingSkip || len(targets) == 0 {
		return nil
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	skip, _, err := se.existingDecided(root, destDir, stored(entries))
	if err != nil {
		return nil
	}
	var kept []string
	for i, target := range targets {
		if skip[i] {
			kept = append(kept, target)
		}
	}
	return kept
}

// blockedThere is blockedTargets of entries under destDir, by index, but the
// ones done refuses, for a restore's pre-flight (UnwritableTargets, #2193),
// of the destination as it is when asked. It writes nothing: a destDir that
// isn't there holds nothing to refuse a write under.
func (se *SelectiveExtractor) blockedThere(destDir string, entries []*FileEntry, done map[int]error) map[int]error {
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	return se.blockedTargets(root, destDir, entries, done)
}

// aliasedThere is aliasedTargets of entries under destDir, by index, for a
// restore's pre-flight (UnwritableTargets, #2112). It is of the destination
// as it is when asked, and writes nothing there, a dry run's included: a
// destDir that isn't there holds nothing to alias, so it is opened, not made
// (destRoot), and one that can't be opened is BatchRestore's to refuse.
//
// It doesn't probe the volume (makesShortNames), which writes a file
// (assumedShortNames).
func (se *SelectiveExtractor) aliasedThere(destDir string, entries []*FileEntry) map[int]error {
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	return se.aliasedTargets(root, destDir, entries, assumedShortNames())
}

// assumedShortNames is step 3's answer, in the pre-flight (aliasedThere) and
// the restore (BatchRestore), to whether the destination's volume makes 8.3
// short names: yes, on Windows, without the probe, which writes a file there
// and finds none on a volume that stopped making them (#2112 review). That
// costs only the work the probe would spare, an Lstat and a directory
// listing for each name of the 8.3 form. A name that opens something not
// listed under it is an alias whether or not the volume still makes them.
// Elsewhere it is nil, as shortNamesProbe is, since no restore there asks.
func assumedShortNames() func() (bool, error) {
	if runtime.GOOS != "windows" {
		return nil
	}
	return func() (bool, error) { return true, nil }
}

// ChunkKeysForDVCStage returns the S3 chunk keys for all files in a DVC stage.
func (se *SelectiveExtractor) ChunkKeysForDVCStage(stage string) []string {
	return se.ChunkKeysForPaths(se.DVCStagePaths(stage))
}

// ChunkKeysForCommit returns the S3 chunk keys for all files in a git commit.
func (se *SelectiveExtractor) ChunkKeysForCommit(commit string) []string {
	return se.ChunkKeysForPaths(se.CommitPaths(commit))
}

// DVCStagePaths returns the recorded paths of the files in a DVC stage, the
// targets BatchRestoreByDVCStage restores, so a restore can check them
// (CheckKeepCopies) before it requests or writes anything.
func (se *SelectiveExtractor) DVCStagePaths(stage string) []string {
	return entryPaths(se.query.FindFilesByDVCStage(stage))
}

// CommitPaths returns the recorded paths of the files of a git commit, the
// targets BatchRestoreByCommit restores.
func (se *SelectiveExtractor) CommitPaths(commit string) []string {
	return entryPaths(se.query.FindFilesByCommit(commit))
}

// entryPaths returns the path of each of entries.
func entryPaths(entries []*FileEntry) []string {
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.Path
	}
	return paths
}

// AllChunkKeys returns the resolved S3 object keys for every chunk in the
// manifest. Use this for a full-archive Glacier pre-flight check. As with
// ChunkKeysForPaths, keys are resolved rather than raw (#334).
func (se *SelectiveExtractor) AllChunkKeys() []string {
	keys := make([]string, 0, len(se.manifest.Chunks))
	for _, c := range se.manifest.Chunks {
		keys = append(keys, se.resolveKey(c.S3Key))
	}
	return keys
}

// StoredBytes returns the stored size the manifest records for the objects at
// keys, given as ChunkKeysForPaths and AllChunkKeys return them (resolved): a
// chunk's CompressedSize, or a direct-upload file's Size. Each object counts
// once, and a key the manifest doesn't record adds nothing.
//
// #1119: the restore dry run compared the manifest's RAW chunk keys with these
// RESOLVED ones, which differ under any prefix, and never looked at direct
// objects, so it reported 0 bytes for a prefixed or a direct archive.
func (se *SelectiveExtractor) StoredBytes(keys []string) int64 {
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	counted := make(map[string]bool, len(keys))
	add := func(s3Key string, size int64) int64 {
		k := se.resolveKey(s3Key)
		if !want[k] || counted[k] {
			return 0
		}
		counted[k] = true
		return size
	}
	var total int64
	chunks := make(map[string]bool, len(se.manifest.Chunks))
	for i := range se.manifest.Chunks {
		c := &se.manifest.Chunks[i]
		chunks[c.S3Key] = true
		total += add(c.S3Key, c.CompressedSize)
	}
	for i := range se.manifest.Files {
		if f := &se.manifest.Files[i]; !chunks[f.S3Key] {
			total += add(f.S3Key, f.Size)
		}
	}
	return total
}

// resolveKey maps a manifest-recorded S3Key to the object key within the
// bucket, under the prefix set by SetPrefix or else the manifest's own. Single
// place so the pre-flight and download paths cannot drift apart again (#334).
func (se *SelectiveExtractor) resolveKey(s3Key string) string {
	return se.objectKeys().Key(s3Key)
}

// objectKeys returns where the manifest's objects are, read from readPrefix.
func (se *SelectiveExtractor) objectKeys() *ObjectKeys {
	se.keysMu.Lock()
	defer se.keysMu.Unlock()
	if se.keys == nil || se.keys.readPrefix != se.readPrefix() {
		se.keys = NewObjectKeys(se.manifest, se.readPrefix())
	}
	return se.keys
}

// readPrefix is the prefix object keys resolve under: SetPrefix's, else the
// manifest's.
func (se *SelectiveExtractor) readPrefix() string {
	if se.prefixSet {
		return se.prefix
	}
	return se.manifest.Prefix
}

// AlternateObjectKeys returns the other locations of the object at key, a key
// from ChunkKeysForPaths or AllChunkKeys, in the order the downloads try them
// (ObjectKeys.Alternates), for a caller that must find it with another S3
// call: the Glacier pre-flight's HeadObject (#1105, #1637). The download paths
// try them all themselves (getStoredObject).
func (se *SelectiveExtractor) AlternateObjectKeys(key string) []string {
	return se.objectKeys().Alternates(key)
}

// getObject fetches the object the manifest key s3Key names, or the byte range
// rng of it when rng is non-nil, at a legacy location if need be
// (getStoredObject). An archived object that isn't restored fails with what
// to do (archivedReads, #2047).
func (se *SelectiveExtractor) getObject(ctx context.Context, s3Key string, rng *string) (*s3.GetObjectOutput, error) {
	return getStoredObject(ctx, archivedReads{se.s3Client}, &s3.GetObjectInput{
		Bucket: aws.String(se.objectBucket()),
		Key:    aws.String(se.resolveKey(s3Key)),
		Range:  rng,
	}, se.objectKeys())
}

// ExtractFileByHash locates a file by its MD5 ContentHash and extracts it to
// destDir, preserving the original directory structure. It downloads only the
// containing S3 chunk and scans the tar archive for the matching entry.
// (Issue #189)
func (se *SelectiveExtractor) ExtractFileByHash(ctx context.Context, hash, destDir string) (*RestoreStats, error) {
	entry, ok := se.query.FindFileByHash(hash)
	if !ok {
		return nil, fmt.Errorf("no file with content hash %q in manifest", hash)
	}
	return se.BatchRestore(ctx, []string{entry.Path}, destDir)
}

// BatchRestore restores the files identified by targets (file paths as recorded
// in the manifest) to destDir. Files are grouped by their S3 chunk key so that
// each distinct chunk is downloaded at most once. An extractor made with a
// cache (NewSelectiveExtractor) also serves later calls from it; one made
// without keeps no object past the group that read it (#2008).
// (Issue #189)
// chunkGroup collects the files that live in one S3 object (one download).
type chunkGroup struct {
	s3Key string
	files []*FileEntry
	// direct: the object is a direct upload's raw file, not a chunk (#1106).
	direct bool
}

// BatchRestore restores the files identified by targets to destDir, as
// described above (batchRestore).
//
// It returns the restore's stats or its error, never both: an error is the
// refusal of the whole restore, or a destination it can't write to, before
// it read a file, and every file it failed after that, the cancellation's
// among them (RestoreStats.Canceled), is in the stats. A command's warning
// of the files a signal stopped, and the state a restore jobs download
// saves its job in, both follow the stats (#2683 review, seventh round), so
// they can't disagree for a restore that returned an error.
func (se *SelectiveExtractor) BatchRestore(ctx context.Context, targets []string, destDir string) (*RestoreStats, error) {
	stats, err := se.batchRestore(ctx, targets, destDir, false)
	if err != nil {
		return nil, err
	}
	return stats, nil
}

// batchRestore is BatchRestore. With refusalOnly it makes only the
// decisions BatchRestore makes before it writes anything, and returns their
// refusal of the whole restore, if any (RestoreRefusal, #2128).
func (se *SelectiveExtractor) batchRestore(ctx context.Context, targets []string, destDir string,
	refusalOnly bool) (*RestoreStats, error) {
	stats := &RestoreStats{canceled: func() bool { return errors.Is(ctx.Err(), context.Canceled) }}
	if len(targets) == 0 {
		return stats, nil
	}

	// Group FileEntry pointers by S3 key (one S3 key == one chunk download).
	chunkMap := make(map[string]*chunkGroup)
	// Files restored by random access, grouped by the frame that holds them
	// (#1036), in the order first requested.
	frameMap := make(map[frameKey]*frameGroup)
	var frameGroups []*frameGroup

	// #341: every write below goes through this root, so a symlinked component
	// inside destDir is refused rather than followed.
	root, err := destRoot(destDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	defer se.holdPublishes(root)()

	// Chunks by S3Key. A file whose S3Key is a chunk's lives in that chunk, and
	// the chunk's frame index serves random access (#436). Any other file was
	// stored as its own object by a direct upload: that object IS the raw file,
	// not a tar.zst chunk, so its bytes are written as they are (#228).
	//
	// #1106: decided per file, not per manifest. A merged chain whose base was
	// chunked and whose delta went direct has both kinds, and treating the whole
	// manifest as chunked opened every direct object as a tar ("magic number
	// mismatch"). Deep verify draws the same line (#724).
	chunkByKey := make(map[string]*ChunkEntry, len(se.manifest.Chunks))
	for i := range se.manifest.Chunks {
		chunkByKey[se.manifest.Chunks[i].S3Key] = &se.manifest.Chunks[i]
	}

	// #2702: a file named more than once, by one name or by two (a suffix
	// and its full path), is one file of the restore, so its later names
	// are left out: it is written once, and counted once. It was grouped
	// once a name, so its frame or object wrote it, then refused it as
	// something already at its name and failed the restore, and under
	// --skip-existing it was counted kept once a name. DistinctTargets
	// leaves out the same names (namedFiles), and the commands pass its
	// targets. The #2714 review, round 2: a repeat is dropped from targets
	// here, so no pass below sees one: a nil entry there is a name of no
	// file.
	entries := make([]*FileEntry, 0, len(targets))
	resolveErrs := make([]error, 0, len(targets))
	distinct := make([]string, 0, len(targets))
	named := make(namedFiles, len(targets))
	for _, target := range targets {
		e, slashed, rerr := se.resolveTarget(target)
		if named.again(e) {
			continue
		}
		distinct, entries, resolveErrs = append(distinct, target), append(entries, e), append(resolveErrs, rerr)
		if slashed && len(stats.Slashed) < maxRecordedErrors {
			stats.Slashed = append(stats.Slashed, se.slashedNote(target, destDir, e))
		}
	}
	targets = distinct
	// #908: refuse before writing anything if two different files would land on
	// the same output path, so one can't silently replace the other. #1043: an
	// older version's name for a newer version's file is superseded instead.
	// #1972: of one file under two spellings of the root, one copy is written.
	// #3185: by the answers its pre-flight selected by (restoreSelection).
	superseded, copies, err := se.restoreSelection(root, destDir, entries)
	if err != nil {
		return nil, err
	}
	if len(superseded) > 0 && !se.newestNameWins {
		return nil, supersededError(superseded)
	}
	var leftOut map[string]bool
	for _, c := range copies {
		if leftOut == nil {
			leftOut = make(map[string]bool, len(copies))
		}
		leftOut[c.path] = true
		stats.CopiesLeftOut++
		if len(stats.Copies) < maxRecordedErrors {
			stats.Copies = append(stats.Copies, c.note)
		}
	}
	// A copy left out is at the place of the one written, which is checked.
	// #3163: a file the manifest records no object for takes no part in the
	// existing-file policy (stored, the #3175 review).
	active := withoutSuperseded(stored(entries), superseded)
	// #2071 step 3: a name that opens what is already there, through its
	// 8.3 alias, fails before anything is written for it. #2105 items 2 and
	// 3: it is decided first, so the existing-file policy doesn't take the
	// alias for a file of that name: --skip-existing kept it, and the
	// default refused the restore, naming it. #2112 review: it asks on any
	// Windows volume, as the pre-flight does (assumedShortNames), and not
	// the probe, which finds no short names on a volume that stopped making
	// them but keeps the ones it made. Under --overwrite, such a file was
	// fetched, from a chunk the pre-flight left out, and failed as a GET.
	// Step 1 still asks the probe, and only of a restore holding a pair.
	//
	// #2193: and one whose path the destination refuses a write of as it
	// is, a directory of it that is a file or a symlink, or under
	// --overwrite a symlink or a directory at the file's own path. It was
	// fetched, and then failed, as were the files after it in its chunk, so
	// the pre-flight (UnwritableTargets) left it out of a Glacier retrieval,
	// and its GET would fail. It is refused before the existing-file policy
	// too, which leaves it to this, as it leaves an alias: through a symlink,
	// the policy found the file the link leads to. #2301: and under
	// --skip-existing anything at the file's path but a regular file, which
	// the policy kept as the file: the restore exited 0 with no copy of it.
	//
	// #915: then decide about files already at the destination before
	// writing any (existingDecided). It adds any alias step 3 didn't find
	// (#2105 review, L2).
	skip, aliased, err := se.existingDecided(root, destDir, active)
	if err != nil {
		return nil, err
	}
	if refusalOnly {
		return stats, nil // #2128: the restore isn't refused
	}
	se.warnStaleTemps(root, destDir, active)
	// #2689 review round 12, 2: a merged file whose read couldn't tell it is
	// the dataset's fails, unread, with why (CompactedRootRefused), and the
	// others are restored. restore jobs download refused the whole job for
	// it, and the job's retrieval, paid for, could expire unused.
	merged := make(map[string]error)
	for _, r := range se.CompactedRootRefused(targets) {
		merged[r.Target] = r.Err
	}

	for i, target := range targets {
		entry := entries[i]
		if entry != nil && superseded[entry.Path] != "" {
			stats.Superseded++
			if len(stats.SupersededPaths) < maxRecordedErrors {
				stats.SupersededPaths = append(stats.SupersededPaths, fmt.Sprintf("%s (by %s)", entry.Path, superseded[entry.Path]))
			}
			continue
		}
		if entry != nil && leftOut[entry.Path] {
			continue // #1972: counted in CopiesLeftOut
		}
		// #3163: a file the manifest records no object for fails, named,
		// before anything is fetched, whatever the verify setting, and before
		// the policies that keep or refuse a file at its path, as the
		// pre-flight decides it (the #3175 review). It was read as a direct
		// upload's object, at the key the read prefix alone names.
		if err := notStored(entry); err != nil {
			se.noteFailure(stats, 1, err)
			continue
		}
		if skip[i] {
			stats.Skipped++
			continue
		}
		if entry == nil {
			if resolveErrs[i] != nil {
				se.noteFailure(stats, 1, resolveErrs[i])
			} else {
				se.noteFailure(stats, 1, fmt.Errorf("%s: not found in manifest", target))
			}
			continue
		}
		if err := se.refusedUnfetched(destDir, entry, aliased[i], merged[target]); err != nil {
			se.noteFailure(stats, 1, err)
			continue
		}
		// #2475: a file kept when the caller judged the objects this reads
		// (SetKeptTargets), and no longer there to keep, fails, unread, as
		// its object may not have been judged. #2509 review, I1: after the
		// refusals above, so a symlink or a directory there since is refused
		// as such (#2301), as a retry can't restore it, not called gone.
		// Round 2, L1: and one whose path can't be looked at is refused
		// with that error (keptGone), not called gone either.
		if se.kept[target] {
			if err := se.keptGone(root, destDir, entry); err != nil {
				se.noteFailure(stats, 1, fmt.Errorf("%s: %w", target, err))
				continue
			}
			stats.KeptGone++
			se.noteFailure(stats, 1, fmt.Errorf("%s: %w", target, ErrKeptGone))
			continue
		}
		// #436: fetch and decode just the frame that holds all of this file, when
		// the chunk carries a frame index and one frame does (a file may span
		// several, #3140); otherwise fall through to the whole-chunk group below.
		// A direct object has no chunk, so frameFor declines it. #1036: files
		// that share a frame share one fetch.
		chunk := chunkByKey[entry.S3Key]
		if fr := se.frameFor(entry, chunk); fr != nil {
			k := frameKey{s3Key: chunk.S3Key, offset: fr.CompressedOffset}
			g, ok := frameMap[k]
			if !ok {
				g = &frameGroup{chunk: chunk, frame: fr}
				frameMap[k] = g
				frameGroups = append(frameGroups, g)
			}
			g.files = append(g.files, entry)
			continue
		}
		key := entry.S3Key
		if _, ok := chunkMap[key]; !ok {
			chunkMap[key] = &chunkGroup{s3Key: key, direct: chunk == nil}
		}
		chunkMap[key].files = append(chunkMap[key].files, entry)
	}

	// Download + extract each chunk group concurrently (#472). Serially, a
	// direct-upload restore (one S3 object per file → one group per file) ran at
	// ~1.2 MB/s regardless of file count — each GET waited on the previous one's
	// round trip. Groups are independent (distinct S3 keys, distinct output
	// paths), the chunk cache is already mutex-guarded, and *os.Root writes are
	// safe for concurrent use, so a bounded pool is sufficient. Stats are updated
	// atomically.
	groups := make([]*chunkGroup, 0, len(chunkMap))
	for _, grp := range chunkMap {
		groups = append(groups, grp)
	}
	sem := make(chan struct{}, se.poolSize())
	var wg sync.WaitGroup
	// Frame groups share the pool: each is one ranged GET for its own files.
	// #1621: in chunk order, so a chunk that a Range-ignoring endpoint
	// returned whole is held only while its own frames are restored (see
	// wholeChunks).
	sort.SliceStable(frameGroups, func(i, j int) bool {
		a, b := frameGroups[i], frameGroups[j]
		if a.chunk.S3Key != b.chunk.S3Key {
			return a.chunk.S3Key < b.chunk.S3Key
		}
		return a.frame.CompressedOffset < b.frame.CompressedOffset
	})
	shared := newWholeChunks(frameGroups, se.releaseBuffer)
	for _, g := range frameGroups {
		g := g
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			// Deferred calls run last first, so the group lets go of its
			// chunk (shared.done) before it frees its slot. That keeps the
			// chunks held to one more than the groups in flight
			// (wholeChunks). In the other order, a group started in the slot
			// could hold its chunk while this one's is still held, two more
			// than the groups in flight.
			defer func() { <-sem }()
			defer shared.done(g.chunk.S3Key)
			se.restoreFrameGroup(ctx, g, shared, root, destDir, stats)
		}()
	}
	for _, grp := range groups {
		grp := grp
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			se.restoreGroup(ctx, grp, root, destDir, stats)
		}()
	}
	wg.Wait()
	if se.sawWholeChunks != nil {
		se.sawWholeChunks(shared)
	}

	return stats, nil
}

// checkExisting applies the existing-file policy (#915). It returns the indexes
// of entries to skip, or, under ExistingRefuse, an error naming the files that
// already exist. aliased are the entries #2071 step 3 refuses
// (aliasedTargets): what their path opens is another file's, through its 8.3
// short name, so no file of their name is there (#2105 items 2 and 3). It
// returns them too, with the ones it refuses the same way. #2301: under
// ExistingSkip it keeps only a regular file, and refuses anything else at a
// file's path (keptRefusal) with them, as blockedTargets does first.
//
// #2105 review, L2: step 3 asked only a volume the probe found makes short
// names, but one that stopped making them keeps those it made, and a name of
// the 8.3 form can open one. So a path that opens something is asked, by the
// write-time check (writeCheck), whether it opens it through an alias: then
// it fails with that refusal, rather than being kept, or refused as a file of
// its name. Step 3 asks on any Windows volume now (#2112 review), and this
// asks again, as the policy decides, by Windows' own lookup.
func (se *SelectiveExtractor) checkExisting(root *os.Root, destDir string, entries []*FileEntry,
	aliased map[int]error) (map[int]bool, map[int]error, error) {
	if se.existing == ExistingOverwrite {
		return nil, aliased, nil // each file is checked as it is written
	}
	skip := map[int]bool{}
	var conflicts []string
	n := 0
	seen := map[string]bool{}
	for i, e := range entries {
		if e == nil || aliased[i] != nil {
			continue
		}
		out, err := se.restorePath(destDir, e.Path)
		if err != nil {
			continue
		}
		rel, err := destRelPath(destDir, out)
		if err != nil {
			continue
		}
		fi, err := root.Lstat(rel)
		if err != nil {
			continue
		}
		if err := se.writeCheck(root, rel); err != nil {
			if aliased == nil {
				aliased = map[int]error{}
			}
			aliased[i] = err
			continue
		}
		if se.existing == ExistingSkip {
			// #2301: only a regular file is kept. blockedTargets refuses
			// anything else before this is asked; this holds without it.
			if err := keptRefusal(rel, fi); err != nil {
				if aliased == nil {
					aliased = map[int]error{}
				}
				aliased[i] = fmt.Errorf("%s: %w", e.Path, err)
				continue
			}
			skip[i] = true
			continue
		}
		if seen[rel] {
			continue
		}
		seen[rel] = true
		n++
		if len(conflicts) < maxListedCollisions {
			conflicts = append(conflicts, rel)
		}
	}
	if n > 0 {
		return nil, nil, fmt.Errorf("%w: %d file(s) already exist at the destination and would be replaced "+
			"(%s); re-run with --overwrite to replace them or --skip-existing to keep them", ErrExistingFiles, n, strings.Join(conflicts, ", "))
	}
	return skip, aliased, nil
}

// existingDecided is the existing-file policy's decision (checkExisting) of
// entries restored to destDir, which root holds, after #2071 step 3
// (aliasedTargets) and the writes the destination refuses (blockedTargets,
// #2193), whose entries it leaves to them: those it keeps, under
// --skip-existing; those refused, by index; and its refusal of the whole
// restore, under the default policy. BatchRestore decides so before it
// writes anything, and SkippedTargets and DryRunRefusal as it would.
func (se *SelectiveExtractor) existingDecided(root *os.Root, destDir string, entries []*FileEntry) (map[int]bool,
	map[int]error, error) {
	refused := se.aliasedTargets(root, destDir, entries, assumedShortNames())
	for i, err := range se.blockedTargets(root, destDir, entries, refused) {
		if refused == nil {
			refused = map[int]error{}
		}
		refused[i] = err
	}
	return se.checkExisting(root, destDir, entries, refused)
}

// withoutSuperseded is entries, by index, with nil for each one superseded
// holds (outputCollisions, #1043), which a restore doesn't write.
func withoutSuperseded(entries []*FileEntry, superseded map[string]string) []*FileEntry {
	if len(superseded) == 0 {
		return entries
	}
	active := make([]*FileEntry, len(entries))
	for i, e := range entries {
		if e == nil || superseded[e.Path] == "" {
			active[i] = e
		}
	}
	return active
}

// writeCheck is the write-time check of rel, inside root (aliasedAtWrite,
// #2105 item 4), or a test's atWrite.
func (se *SelectiveExtractor) writeCheck(root *os.Root, rel string) error {
	if se.atWrite != nil {
		return se.atWrite(root, rel)
	}
	return aliasedAtWrite(root, rel)
}

// ErrExistingFiles is returned (wrapped) when a restore is refused because
// files already exist at the destination (#915). Nothing has been written, so
// the restore can simply be retried with a policy.
var ErrExistingFiles = errors.New("refusing to restore")

// maxListedCollisions caps how many collisions the refusal names.
const maxListedCollisions = 10

// ErrSupersededNames is returned (wrapped) when a restore is refused because
// files from different versions have names the destination can't tell apart,
// and SetNewestNameWins is off (#1433). Nothing has been written, so the
// restore can be retried elsewhere or with --newest-name-wins.
var ErrSupersededNames = errors.New("refusing to restore")

// ErrOutputCollision is returned (wrapped) when a restore is refused because
// two of its files restore to one path at the destination (#908): with
// --flatten, or on a destination that ignores case, Unicode normalization or
// trailing dots and spaces, or that makes 8.3 short names. It is also
// returned when one file restores at a path that others restore under
// (#2235). Nothing has been written, and no flag lifts it: the restore can
// be retried to separate directories, or without --flatten (#2128 review).
// Beside ErrProbeFailed, it is also returned under --newest-name-wins for an
// older name a newer one supersedes only by an answer a failed probe
// assumed (supersededOnAGuess, #3185 round 2).
var ErrOutputCollision = errors.New("refusing to restore")

// ErrProbeFailed is wrapped, beside ErrOutputCollision, by a collision
// refusal each of whose collisions rests on an answer the restore assumed
// about its destination because the probe that asks failed (#2128 review):
// that it ignores case (caseInsensitive) or Unicode normalization
// (normalizationInsensitive), as the platform's filesystems do, or that its
// volume makes 8.3 short names (makesShortNames). The probe writes a file
// there, so a destination briefly full or read-only fails it. Once it can be
// written, a restore's probe may answer otherwise, and find no collision.
// It is wrapped so too by the refusal, under --newest-name-wins, of older
// names a newer one supersedes only by such an answer (#3185 round 2).
var ErrProbeFailed = errors.New("the destination couldn't be probed")

// supersededError is the refusal for superseded, older names mapped to the
// newer names that would replace them (#1433). An older version's name and a
// newer version's that differ only in case or normalization are a rename
// without --track-deletes, but they are just as likely two files: with
// --track-deletes a rename leaves a tombstone, so a pair that survives is two
// files. Restoring the newer one only left the other out with exit 0.
func supersededError(superseded map[string]string) error {
	return fmt.Errorf("%w: %d file(s) from an older version have a name this destination can't tell apart from a newer "+
		"version's file (they differ only in %s): %s. Each pair is a rename, or two files, "+
		"and only one of them can be written here; restore to a destination that tells them apart to keep both, "+
		"or re-run with --newest-name-wins to restore the newer one only", ErrSupersededNames, len(superseded),
		SupersededDifference, supersededPairs(superseded))
}

// supersededPairs names the pairs of superseded, older names mapped to the
// newer names that replace them, in the older's order: the first
// maxListedCollisions of them, and how many more.
func supersededPairs(superseded map[string]string) string {
	olds := slices.Sorted(maps.Keys(superseded))
	pairs := make([]string, 0, min(len(olds), maxListedCollisions)+1)
	for _, old := range olds {
		if len(pairs) == maxListedCollisions {
			pairs = append(pairs, fmt.Sprintf("and %d more", len(olds)-maxListedCollisions))
			break
		}
		pairs = append(pairs, fmt.Sprintf("%s (older) and %s (newer)", old, superseded[old]))
	}
	return strings.Join(pairs, "; ")
}

// checkOutputCollisions returns an error naming the collisions if two different
// manifest entries would restore to the same output path (#908).
//
// --flatten reduces every entry to its basename, so src/a/config.txt and
// src/b/config.txt both became config.txt. Nothing checked, and the concurrent
// group pool assumed distinct outputs: restore could report both files restored
// with one on disk, fail on a racing create, or let the second overwrite the
// first. The same happens without --flatten on a case-insensitive filesystem
// (macOS, Windows) for README and readme from a case-sensitive source, so paths
// are compared case-folded when destDir's filesystem ignores case. Parts of one
// split file share a path legitimately and are not collisions.
//
// #981: likewise for Unicode normalization. A manifest from Linux can hold
// café composed (NFC) and decomposed (NFD), two names there but one file on
// macOS's APFS and HFS+, so paths are also compared in NFC when destDir's
// filesystem treats the two forms as one.
//
// #1043: two names that differ only in case or normalization, from DIFFERENT
// versions of a merged chain, are a rename across versions (Readme.md, then
// README.md), not two files: the newer version's name wins, as MergeChain
// resolves one path, and the older is returned as superseded, mapped to the
// name that replaced it. Two such names from one version are two files on the
// source and still a collision.
//
// #1972: but two paths at one place under two spellings of a Windows root
// (fileOf), `//SRV/share/x.txt` and `//srv/share/x.txt`, are one file, as
// a v0.51.1 dataset prune compacted a chain whose root changed case into a
// version that holds it twice. They restore to one path on every
// destination, and were refused as two files, with a hint that didn't help.
// decideCopies writes one copy, or refuses with ErrTwoCopies, and copies are
// the ones the restore leaves out.
//
// #1621 item 1: and for the name the destination opens. Windows drops a
// name's trailing dots and spaces, so report.txt and report.txt., two files
// on a Linux or macOS source, are one file there (rootName).
//
// #2235 item 1: and a file that other files restore under, d beside d/x.txt,
// which a manifest can hold (PathTypeCollisions, #2195). They are compared
// by their output paths as the destination opens them, as two files at one
// path are, not by their stored paths, as PathTypeCollisions compares a
// whole manifest's. Only the files restored are, under --flatten by their
// basenames, and on a destination that ignores case D beside d/x.txt is one.
func (se *SelectiveExtractor) checkOutputCollisions(root *os.Root, destDir string, entries []*FileEntry) (superseded map[string]string,
	copies []leftOutCopy, err error) {
	return se.collisionsProbing(root, destDir, entries, se.shortNamesProbe(root, destDir))
}

// collisionsProbing is checkOutputCollisions with shortNames, the restore's
// probe of its volume's 8.3 short names (shortNamesProbe, or a test's
// SelectiveExtractor.probe). Only step 1 asks it, of a restore that holds a
// pair of names (#2112 review). It probes whether the destination ignores
// case (caseInsensitive, or a test's SelectiveExtractor.caseProbe) and
// Unicode normalization. When each collision it refuses holds only by an
// answer a failed probe assumed, the refusal is a *probeFailedError, which
// wraps ErrProbeFailed beside ErrOutputCollision (#2128 review).
func (se *SelectiveExtractor) collisionsProbing(root *os.Root, destDir string, entries []*FileEntry,
	shortNames func() (bool, error)) (superseded map[string]string, copies []leftOutCopy, err error) {
	return se.collisionsAnswered(destDir, entries, se.askProbes(root), shortNames)
}

// destAnswers are the answers of the probes of a restore's destination
// (askProbes): whether it ignores case (fold) and Unicode normalization
// (foldNorm), with why each was assumed when its probe failed (foldErr,
// normErr), and, once a restore holding a pair asked it, whether its volume
// makes 8.3 short names (short).
type destAnswers struct {
	fold, foldNorm   bool
	foldErr, normErr error
	short            *shortAnswer
}

// shortAnswer is the answer of a probe of whether a volume makes 8.3 short
// names, and why it was assumed, if it was (shortNamesProbe).
type shortAnswer struct {
	makes bool
	err   error
}

// answered is whether a's probes of case and Unicode normalization both
// answered: neither answer was assumed as its probe failed. Only answers so
// given are kept (restoreSelection, #3185 round 2).
func (a *destAnswers) answered() bool {
	return a.foldErr == nil && a.normErr == nil
}

// askProbes asks whether the destination root holds ignores case
// (caseInsensitive, or a test's SelectiveExtractor.caseProbe) and Unicode
// normalization (normalizationInsensitive, or normProbe). Each probe
// removes the file it made there.
func (se *SelectiveExtractor) askProbes(root *os.Root) *destAnswers {
	warn := se.warnings()
	probeCase := func(root *os.Root) (bool, error) { return caseInsensitive(root, warn) }
	if se.caseProbe != nil {
		probeCase = se.caseProbe
	}
	probeNorm := func(root *os.Root) (bool, error) { return normalizationInsensitive(root, warn) }
	if se.normProbe != nil {
		probeNorm = se.normProbe
	}
	a := &destAnswers{}
	a.fold, a.foldErr = probeCase(root)
	a.foldNorm, a.normErr = probeNorm(root)
	return a
}

// shortNames is the probe of 8.3 short names for a restore to a's
// destination: one that gives a's answer, once one was asked there, or
// else live, which it keeps the answer of when asked, if the probe gave it
// (#3185 round 2): an answer it assumed, as it failed, is asked again by the
// next restore there. Nil where live is nil and none was asked: off
// Windows, or for a pre-flight, which has no root to probe, and whose
// selection short names don't change (outputCollisions supersedes no name
// by them).
func (a *destAnswers) shortNames(live func() (bool, error)) func() (bool, error) {
	switch {
	case a.short != nil:
		return func() (bool, error) { return a.short.makes, a.short.err }
	case live == nil:
		return nil
	}
	return func() (bool, error) {
		if a.short != nil {
			return a.short.makes, a.short.err
		}
		makes, err := live()
		if err == nil {
			a.short = &shortAnswer{makes: makes}
		}
		return makes, err
	}
}

// collisionsAnswered is collisionsProbing for a destination whose probes
// gave a.
func (se *SelectiveExtractor) collisionsAnswered(destDir string, entries []*FileEntry, a *destAnswers,
	shortNames func() (bool, error)) (superseded map[string]string, copies []leftOutCopy, err error) {
	fold, foldErr, foldNorm, normErr := a.fold, a.foldErr, a.foldNorm, a.normErr
	var shortAsked bool
	var shortErr error // why shortNames assumed the volume makes them
	asked := shortNames
	if shortNames != nil {
		asked = func() (bool, error) {
			makes, err := shortNames()
			shortAsked = true
			if makes && err != nil {
				shortErr = err
			}
			return makes, err
		}
	}
	superseded, copies, err = se.outputCollisions(destDir, entries, fold, foldNorm, asked,
		assumedAnswers{fold: fold && foldErr != nil, foldNorm: foldNorm && normErr != nil})
	if !errors.Is(err, ErrOutputCollision) {
		if guessed := se.supersededOnAGuess(destDir, entries, a, superseded); err == nil && guessed != nil {
			return nil, nil, guessed
		}
		return superseded, copies, err
	}
	// #2128 review: a collision that holds only by an answer assumed because
	// its probe failed may not hold once the destination can be written, so
	// a check of a job leaves the job pending for it. They are asked again
	// with each assumed answer the one that needs no probe: a destination
	// that keeps case and normalization, and makes no short names. That
	// asks no probe again: shortNames is used again only as it answered.
	probeFailed := &probeFailedError{err: err}
	if fold && foldErr != nil {
		fold = false
		probeFailed.assume("it ignores case", foldErr)
	}
	if foldNorm && normErr != nil {
		foldNorm = false
		probeFailed.assume("it ignores Unicode normalization", normErr)
	}
	if shortErr != nil {
		probeFailed.assume("its volume makes 8.3 short names", shortErr)
	}
	if len(probeFailed.probes) == 0 {
		return nil, nil, err
	}
	answered := shortNames
	if !shortAsked || shortErr != nil {
		answered = nil
	}
	if _, _, definite := se.outputCollisions(destDir, entries, fold, foldNorm, answered, assumedAnswers{}); errors.Is(definite,
		ErrOutputCollision) {
		return nil, nil, err // one holds whatever the probes would answer
	}
	return nil, nil, probeFailed
}

// supersededOnAGuess refuses a restore to destDir, under --newest-name-wins,
// of entries of which a newer version's name supersedes an older one there
// only by an answer a's probes assumed as they failed (#3185 round 2): asked
// again with each such answer the one that needs no probe, as the #2128
// check of a collision asks (collisionsAnswered), the older name isn't
// superseded. The restore left it out, with its chunk, on that guess, and
// exited 0. No assumed answer drops a file now: the refusal is a
// *probeFailedError, so a check of a job leaves the job pending for it, and
// a restore there once its probes can answer decides by their answers. Nil
// where the names superseded are so whatever the probes answer, or none
// are.
//
// Round 3: and only where the guess decides what is written: a pair whose
// names the restore would write neither of, as --skip-existing keeps both
// in a read-only destination that holds them, is left as the guess has it
// (decidedByGuess). v0.57.0 exited 0 there, writing nothing, and round 2
// refused it on every retry.
func (se *SelectiveExtractor) supersededOnAGuess(destDir string, entries []*FileEntry, a *destAnswers,
	superseded map[string]string) error {
	fold, foldNorm := a.fold && a.foldErr == nil, a.foldNorm && a.normErr == nil
	if !se.newestNameWins || len(superseded) == 0 || fold == a.fold && foldNorm == a.foldNorm {
		return nil
	}
	sure, _, _ := se.outputCollisions(destDir, entries, fold, foldNorm, nil, assumedAnswers{})
	guessed := maps.Clone(superseded)
	maps.DeleteFunc(guessed, func(old, _ string) bool { return sure[old] != "" })
	if guessed = se.decidedByGuess(destDir, entries, guessed); len(guessed) == 0 {
		return nil
	}
	refused := &probeFailedError{err: fmt.Errorf("%w: %d file(s) from an older version have a name a newer version's "+
		"file supersedes at this destination only by what the restore assumed of it, and the restore would write one "+
		"of the pair: %s. Under --newest-name-wins an older name is left out only where the destination is known to "+
		"make the pair one file; make the destination writable, so its probe can answer, and restore again, or "+
		"restore the names of each pair separately", ErrOutputCollision, len(guessed), supersededPairs(guessed))}
	if a.fold != fold {
		refused.assume("it ignores case", a.foldErr)
	}
	if a.foldNorm != foldNorm {
		refused.assume("it ignores Unicode normalization", a.normErr)
	}
	return refused
}

// decidedByGuess is the pairs of guessed, older names mapped to the newer
// names that supersede them only by a guess (supersededOnAGuess), of which
// a restore of entries to destDir would write at least one name (writes):
// those the guess decides what is written of (#3185 round 3).
func (se *SelectiveExtractor) decidedByGuess(destDir string, entries []*FileEntry, guessed map[string]string) map[string]string {
	if len(guessed) == 0 {
		return nil
	}
	names := make(map[string]bool, 2*len(guessed))
	for old, by := range guessed {
		names[old], names[by] = true, true
	}
	named := make([]*FileEntry, len(entries))
	for i, e := range entries {
		if e != nil && names[e.Path] {
			named[i] = e
		}
	}
	written := se.writes(destDir, named)
	maps.DeleteFunc(guessed, func(old, by string) bool { return !written[old] && !written[by] })
	return guessed
}

// writes is the paths of entries a restore to destDir would write, each
// judged alone, as its pre-flight judges a file (#3185 round 3): one the
// manifest records an object for (notStored), whose name the destination
// can create, that isn't a copy the restore leaves out (#1972), and that
// the existing-file policy, of the destination as it is then, neither keeps
// nor refuses, alone or with the whole restore (existingDecided). A
// destDir that isn't there holds nothing to keep or refuse.
func (se *SelectiveExtractor) writes(destDir string, entries []*FileEntry) map[string]bool {
	leftOut := se.copiesLeftOut(entries)
	root, err := os.OpenRoot(destDir)
	if err == nil {
		defer func() { _ = root.Close() }()
	}
	written := make(map[string]bool)
	for _, e := range stored(entries) {
		if e == nil || leftOut[e.Path] {
			continue
		}
		var unwritable *unwritableError
		if _, err := se.restorePath(destDir, e.Path); errors.As(err, &unwritable) {
			continue
		}
		if root != nil {
			skip, refused, err := se.existingDecided(root, destDir, []*FileEntry{e})
			if err != nil || skip[0] || refused[0] != nil {
				continue
			}
		}
		written[e.Path] = true
	}
	return written
}

// probeFailedError is a collision refusal, err, each of whose collisions
// holds only by an answer a restore assumed about its destination because
// the probe that asks failed (ErrProbeFailed, #2128 review), or the refusal
// of names superseded only by such an answer (supersededOnAGuess, #3185
// round 2): assumed says what, and probes why.
type probeFailedError struct {
	err     error // wraps ErrOutputCollision
	assumed []string
	probes  []error
}

// assume records that the restore assumed what, as its probe failed with
// probe.
func (e *probeFailedError) assume(what string, probe error) {
	e.assumed = append(e.assumed, fmt.Sprintf("%s: %v", what, probe))
	e.probes = append(e.probes, probe)
}

func (e *probeFailedError) Error() string {
	return fmt.Sprintf("%v; %v, so the restore assumed %s", e.err, ErrProbeFailed, strings.Join(e.assumed, "; and "))
}

func (e *probeFailedError) Unwrap() []error {
	return append([]error{e.err, ErrProbeFailed}, e.probes...)
}

// shortNamesProbe is whether the volume of destDir, which root holds, makes
// 8.3 short names (makesShortNames), asked once a restore and only when
// asked (#2071), and why the answer is assumed, if it is. It is nil off
// Windows, where no restore asks.
func shortNamesProbe(root *os.Root, destDir string, warn io.Writer) func() (bool, error) {
	if runtime.GOOS != "windows" {
		return nil
	}
	return askedOnce(func() (bool, error) { return makesShortNames(root, destDir, warn) })
}

// shortNamesProbe is shortNamesProbe, saying on se's warnings what its
// probe left (#2490).
func (se *SelectiveExtractor) shortNamesProbe(root *os.Root, destDir string) func() (bool, error) {
	return shortNamesProbe(root, destDir, se.warnings())
}

// warnings is where se says what a restore left at its destination that it
// couldn't undo (warn, #2490).
func (se *SelectiveExtractor) warnings() io.Writer {
	if se.warn == nil {
		return termsafe.Stderr()
	}
	return se.warn
}

// askedOnce is probe, asked the first time it is asked and only then: its
// answer, and why the answer is assumed, if it is, every time (#2128
// review). The second is what lets a collision that rests on an assumed
// answer be told from one that doesn't (collisionsProbing).
func askedOnce(probe func() (bool, error)) func() (bool, error) {
	var probed, yes bool
	var assumed error
	return func() (bool, error) {
		if !probed {
			probed = true
			yes, assumed = probe()
		}
		return yes, assumed
	}
}

// assumedAnswers says which of the answers outputCollisions is given about a
// destination a restore assumed, as the probe that asks failed (#2128 delta
// review): that it ignores case (fold), or Unicode normalization
// (foldNorm). Whether it makes 8.3 short names says so itself, by the error
// its shortNames returns.
type assumedAnswers struct{ fold, foldNorm bool }

// ignores says that a destination ignores what, or, when assumed, that it
// is assumed to.
func ignores(assumed bool, what string) string {
	if assumed {
		return "is assumed to ignore " + what
	}
	return "ignores " + what
}

// aliasedTargets is #2071 step 3 for a restore of entries to destDir, by
// the index of each entry it refuses (dirNames.aliasedTarget): one written
// through a name of the 8.3 alias form that opens another file or
// directory already there. Step 1, the pairs of names in the restore
// (shortAliasPairs), covers an alias one of its own files gets. Only a
// restore on Windows asks, when shortNames reports the volume makes short
// names, and only of an entry with a name of that form (#2093 review, L2).
// Its callers pass assumedShortNames, and no probe: what a name opens is
// compared with its directory's listing, which is exact on any volume, and
// one that stopped making short names keeps those it made (#2112 review). Each
// directory it looks in is read once. It runs before the existing-file
// policy (checkExisting), which leaves the entries it refuses to it (#2105
// items 2 and 3).
func (se *SelectiveExtractor) aliasedTargets(root *os.Root, destDir string, entries []*FileEntry,
	shortNames func() (bool, error)) map[int]error {
	if shortNames == nil {
		return nil
	}
	rels := map[int]string{}
	for i, e := range entries {
		if e == nil {
			continue
		}
		out, err := se.restorePath(destDir, e.Path)
		if err != nil {
			continue
		}
		if rel, err := destRelPath(destDir, out); err == nil && hasAliasForm(rel) {
			rels[i] = rel
		}
	}
	if len(rels) == 0 {
		return nil
	}
	if makes, _ := shortNames(); !makes {
		return nil
	}
	names := newDirNames(root)
	refused := map[int]error{}
	for _, i := range slices.Sorted(maps.Keys(rels)) {
		if err := names.aliasedTarget(rels[i]); err != nil {
			refused[i] = err
		}
	}
	return refused
}

// outputCollisions is checkOutputCollisions for a destination that ignores
// case when fold, and Unicode normalization when foldNorm, and that makes
// 8.3 short names when shortNames, if set, reports so. The error
// shortNames returns, why its answer is assumed, is collisionsProbing's;
// assumed says which of fold and foldNorm are, so that the refusal doesn't
// state them as fact (#2128 delta review).
//
// #2017 review round 3: each entry was compared with the first to claim its
// path on the destination. On one that ignores case, a copy of x.txt was
// compared with X.txt, another file recorded before x.txt's copies, so the
// copies weren't found. The restore then said a --keep-copy of one named no
// copy, which wasn't so, counted a collision for each copy, and exited 2:
// with X.txt recorded last, it exited 1 for the one collision. Each file is
// now found first, by its path under the destination as the source records
// it (fileAt), as placesOfCopies finds a file's copies, and the paths are
// folded only between files. The copies decided are placesOfCopies', so a
// restore refuses a --keep-copy only as CheckKeepCopies does.
func (se *SelectiveExtractor) outputCollisions(destDir string, entries []*FileEntry, fold, foldNorm bool, shortNames func() (bool, error),
	assumed assumedAnswers) (superseded map[string]string, copies []leftOutCopy, err error) {
	type file struct {
		out    string
		paths  []string // its entries' recorded paths, each once: its copies
		depth  int      // the newest chain depth among its entries
		stored bool     // whether an entry of it was stored (#902)
	}
	var files []*file
	byFile := make(map[fileAt]*file, len(entries))
	var collisions []string
	n := 0
	// #1621 item 1: an output path is compared as the path the destination
	// opens (rootName), which on Windows drops a name's trailing dots and
	// spaces. Compared as written, report.txt and report.txt. were two
	// files, and the second replaced the first.
	//
	// #2192: its case is folded as the destination folds it (folding), and
	// so it is when the pair is asked whether normalization alone made it one
	// path.
	folding := destFolding(fold, foldNorm)
	key := func(out string, c caseFolding, foldNorm bool) string {
		return foldedKey(rootName(destDir, out), c, foldNorm)
	}
	var byCase, byNorm, byTrim bool // whether the destination's folding made a pair one path
	// #1993 review round 2: the destination is named only for a pair it
	// makes one path, not one that a root's case or --flatten does.
	folded := func(aOut, bOut string) {
		byCase = byCase || fold && key(aOut, keepsCase, foldNorm) != key(bOut, keepsCase, foldNorm)
		byNorm = byNorm || foldNorm && key(aOut, folding, false) != key(bOut, folding, false)
		byTrim = byTrim || foldedKey(aOut, folding, foldNorm) != foldedKey(bOut, folding, foldNorm)
	}
	collide := func(a, b, aOut, bOut string) {
		n++
		if len(collisions) < maxListedCollisions {
			rel, _ := filepath.Rel(destDir, bOut)
			collisions = append(collisions, fmt.Sprintf("%s and %s both restore to %s", a, b, rel))
		}
		folded(aOut, bOut)
	}
	for _, e := range entries {
		if e == nil {
			continue
		}
		out, err := se.restorePath(destDir, e.Path)
		if err != nil {
			continue // fails on its own later, with its own reason
		}
		k := fileAt{out, se.fileOf(e.Path)}
		f := byFile[k]
		if f == nil {
			f = &file{out: out, paths: []string{e.Path}, depth: e.chainDepth, stored: e.S3Key != ""}
			byFile[k] = f
			files = append(files, f)
			continue
		}
		f.stored = f.stored || e.S3Key != ""
		if slices.Contains(f.paths, e.Path) {
			continue // parts of one split file, or one file named twice
		}
		s := slashed(true, e.Path)
		if i := slices.IndexFunc(f.paths, func(p string) bool { return slashed(true, p) == s }); i >= 0 {
			collide(f.paths[i], e.Path, out, out) // a separator variant of one path (#1004): two files
			continue
		}
		f.paths = append(f.paths, e.Path) // #1972: a copy under another spelling of the root
		f.depth = min(f.depth, e.chainDepth)
	}
	owner := make(map[string]*file, len(files))
	for _, f := range files {
		k := key(f.out, folding, foldNorm)
		prev, seen := owner[k]
		switch {
		case !seen:
			owner[k] = f
		case prev.out != f.out && prev.depth != f.depth:
			// A rename across versions: the newer name wins.
			older, newer := f, prev
			if f.depth < prev.depth {
				older, newer = prev, f
				owner[k] = f
			}
			if superseded == nil {
				superseded = make(map[string]string)
			}
			for _, p := range older.paths {
				superseded[p] = newer.paths[0]
			}
		default:
			collide(prev.paths[0], f.paths[0], prev.out, f.out)
		}
	}
	// A name superseded by one that was itself superseded points at the winner.
	for old, by := range superseded {
		for superseded[by] != "" && superseded[by] != old {
			by = superseded[by]
		}
		superseded[old] = by
	}
	// #2235 item 1: and a file that other files restore under. No scan
	// finds a file at a path and under it, but a manifest can hold one there
	// and others under it (PathTypeCollisions, #2195). They passed, and the
	// restore wrote one where the other goes, and failed the other partway,
	// after fetching its chunk. A file never stored (#902) fails on its own,
	// before anything is written for it, so it holds no directory and needs
	// none.
	type under struct {
		files int
		first string // the first file under it, in path order
	}
	unders := map[*file]*under{}
	for _, f := range files {
		if !f.stored || owner[key(f.out, folding, foldNorm)] != f {
			continue
		}
		rel, err := filepath.Rel(destDir, f.out)
		if err != nil {
			continue
		}
		for r := filepath.Dir(rel); r != "." && r != string(filepath.Separator); r = filepath.Dir(r) {
			dir := filepath.Join(destDir, r)
			at := owner[key(dir, folding, foldNorm)]
			if at == nil || !at.stored {
				continue
			}
			u := unders[at]
			if u == nil {
				u = &under{first: f.paths[0]}
				unders[at] = u
			}
			u.files++
			u.first = min(u.first, f.paths[0])
			folded(at.out, dir)
		}
	}
	for _, at := range slices.SortedFunc(maps.Keys(unders), func(a, b *file) int { return strings.Compare(a.paths[0], b.paths[0]) }) {
		n++
		if len(collisions) < maxListedCollisions {
			rel, _ := filepath.Rel(destDir, at.out)
			collisions = append(collisions, fmt.Sprintf("%s restores as a file at %s, and %d other file(s) restore under it (%s among them)",
				at.paths[0], rel, unders[at].files, unders[at].first))
		}
	}
	// #2071: and two names in one directory that a volume making 8.3 short
	// names opens as one file, by the alias it gives the longer. The volume
	// is asked only when the names hold such a pair.
	var byShort, shortAssumed bool
	if shortNames != nil {
		outputs := make(map[string]string, len(owner))
		for _, f := range owner {
			if rel, err := filepath.Rel(destDir, rootName(destDir, f.out)); err == nil {
				outputs[f.paths[0]] = filepath.ToSlash(rel)
			}
		}
		var pairs [][2]storedName
		if pairs = shortAliasPairs(outputs); len(pairs) > 0 {
			var why error
			byShort, why = shortNames()
			shortAssumed = byShort && why != nil // #2128 delta review
		}
		if !byShort {
			pairs = nil
		}
		for _, p := range pairs {
			n++
			switch {
			case len(collisions) >= maxListedCollisions:
			case p[1].stored == "": // restoreTempName
				collisions = append(collisions, fmt.Sprintf("%s restores under a name of the restore's own "+
					"temporary files there, as Windows opens %q as the 8.3 short name of one (%s<hex>.tmp)",
					p[0].stored, p[0].name, restoreTempPrefix))
			default:
				collisions = append(collisions, fmt.Sprintf("%s and %s restore under one name there, as Windows "+
					"opens %q as the 8.3 short name of %q", p[0].stored, p[1].stored, p[0].name, p[1].name))
			}
		}
	}
	copies, copiesErr := se.decideCopies(se.placesOfCopies(entries))
	if n == 0 && copiesErr == nil {
		return superseded, copies, nil
	}
	var collided error
	if n > 0 {
		hint := "restore them to separate directories"
		if se.flatten {
			hint += " or without --flatten"
		}
		// #2128 delta review: an answer assumed, as its probe failed, isn't
		// stated as fact.
		if byShort {
			makes := "makes"
			if shortAssumed {
				makes = "is assumed to make"
			}
			hint += "; the destination volume " + makes + " 8.3 short names (Windows): restore on Linux or macOS, " +
				"or to a volume that makes none"
		}
		if byCase {
			hint += "; the destination filesystem " + ignores(assumed.fold, "case")
		}
		if byNorm {
			hint += "; the destination filesystem " + ignores(assumed.foldNorm, "Unicode normalization (NFC/NFD)")
		}
		if byTrim {
			hint += "; the destination ignores trailing dots and spaces in a name (Windows)"
		}
		collided = fmt.Errorf("%w: %d output path collision(s), so a file would be silently lost (%s): %s",
			ErrOutputCollision, n, hint, strings.Join(collisions, "; "))
	}
	return nil, nil, errors.Join(copiesErr, collided)
}

// outputKey is the form in which checkOutputCollisions compares output paths
// on a destination that ignores case when foldCase, and Unicode
// normalization when foldNorm: two paths it opens as one file have one key,
// and two it keeps apart don't (#2192). Its case is folded as such a
// destination folds it (destFolding).
func outputKey(out string, foldCase, foldNorm bool) string {
	return foldedKey(out, destFolding(foldCase, foldNorm), foldNorm)
}

// caseFolding is how a destination that ignores case compares two names
// (#2192). They were lower-cased (strings.ToLower), which maps neither ſ
// (U+017F) to s nor ς (final sigma) to σ. A case-insensitive APFS volume
// opens each pair as one file, so two such files restored into one, the
// later replacing the earlier, and the restore reported both restored and
// exited 0. ToLower also maps İ (U+0130) to i, which APFS and NTFS both keep
// apart, so a restore of İ.txt and i.txt was refused there though it works.
// Folding more than the destination does refuses restores that work; less
// loses a file.
type caseFolding int

const (
	// keepsCase compares names as they are.
	keepsCase caseFolding = iota

	// foldsFully is Unicode's full case folding (CaseFolding.txt, statuses C
	// and F, not the Turkic T) of a name in NFD, Unicode's canonical caseless
	// match (D145): a destination that ignores case and normalization
	// together, as a case-insensitive APFS volume does. Apple's File System
	// Reference (j_drec_hashed_key_t) says such a volume takes a name in NFD,
	// case-folded, but not which folding, so it was measured: full. It folds
	// ß and ẞ to ss, ﬁ to fi and ŉ to ʼn, and doesn't fold ı to i, or İ to i.
	// On macOS 27.2's APFS, each character beyond ASCII and each that simple
	// folding, full folding or Unicode's case mappings relate it to (3140
	// pairs) open as one file exactly when this gives them one key;
	// strings.ToLower got 172 of them wrong.
	// TestOutputKey_FoldsAsTheDestinationDoes measures foldPairs on the
	// volume the test runs on. HFS+ folds by its own table (TN1150), one
	// character to one, so ß.txt and ss.txt, two files there, are refused as
	// one.
	foldsFully

	// upcases maps each UTF-16 code unit of a name through an upcase table, as
	// NTFS does with its volume's $UpCase and exFAT with its up-case table: a
	// destination that ignores case but not normalization (upcase). A
	// character outside the BMP is two code units, which no table maps, so
	// 𐐀 and 𐐨 are two names there.
	upcases
)

// destFolding is how a destination that ignores case when fold, and Unicode
// normalization when foldNorm, folds case. One that ignores normalization
// as well folds as APFS does (foldsFully); one that keeps it, as NTFS does
// (upcases).
func destFolding(fold, foldNorm bool) caseFolding {
	switch {
	case !fold:
		return keepsCase
	case foldNorm:
		return foldsFully
	default:
		return upcases
	}
}

// foldedKey is out with its case folded by c, and in NFC when foldNorm. A
// name full case folding is asked of, by foldsFully, is in NFD first when
// foldNorm, as canonical caseless matching takes it: without foldNorm it is
// folded as it is, which outputCollisions asks to tell whether case alone
// made a pair one path.
func foldedKey(out string, c caseFolding, foldNorm bool) string {
	switch c {
	case foldsFully:
		if foldNorm {
			out = norm.NFD.String(out)
		}
		out = fullFold(out)
	case upcases:
		out = upcase(out)
	}
	if foldNorm {
		out = norm.NFC.String(out)
	}
	return out
}

// fullFold is s under Unicode's full case folding (cases.Fold), each
// character then spelled as one member of its class under simple folding
// (foldClass). cases.Fold takes Ꭰ (U+13A0) to ꭰ (U+AB70) and ꭰ back to Ꭰ,
// which APFS opens as one file, so two of its results for one name could
// differ. Bytes that aren't UTF-8 are kept as they are.
func fullFold(s string) string {
	s = cases.Fold().String(s)
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && n <= 1 {
			b.WriteString(s[:n])
		} else {
			b.WriteRune(foldClass(r))
		}
		s = s[n:]
	}
	return b.String()
}

// foldClass is the character that stands for r's class under Unicode's
// simple case folding (unicode.SimpleFold): its least member that isn't a
// combining mark. U+0345, which folds to ι, is the one mark in such a class,
// and canonical ordering would move it among a name's other marks. A mark
// whose class holds no other character is itself.
func foldClass(r rune) rune {
	rep := rune(-1)
	for f := r; ; {
		if !unicode.In(f, unicode.M) && (rep < 0 || f < rep) {
			rep = f
		}
		if f = unicode.SimpleFold(f); f == r {
			break
		}
	}
	if rep < 0 {
		return r
	}
	return rep
}

// simpleUpcase maps each character of name in the BMP by Unicode's simple
// uppercase mapping, which has one character for each (unicode.ToUpper),
// where that is in the BMP too. Bytes that aren't UTF-8 are kept as they
// are. It is upcase where the destination's own table can't be read.
func simpleUpcase(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for len(name) > 0 {
		r, n := utf8.DecodeRuneInString(name)
		switch u := unicode.ToUpper(r); {
		case r == utf8.RuneError && n <= 1, r > 0xFFFF || u > 0xFFFF:
			b.WriteString(name[:n])
		default:
			b.WriteRune(u)
		}
		name = name[n:]
	}
	return b.String()
}

// normalizationInsensitive reports whether the filesystem holding root treats a
// name's composed (NFC) and decomposed (NFD) forms as one name, by creating a
// probe under the NFD form and looking it up under the NFC one. macOS's APFS
// and HFS+ do. If the probe can't be created it assumes the platform default:
// darwin's filesystems do, others don't. Then assumed is why (#2128 review).
// A probe it can't remove is said on warn (removeProbe, #2490).
func normalizationInsensitive(root *os.Root, warn io.Writer) (insensitive bool, assumed error) {
	var suffix [probeHexDigits / 2]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return runtime.GOOS == "darwin", fmt.Errorf("normalization probe: %w", err)
	}
	nfd, nfc := normProbeNames(suffix) // #2888: names IsRestoreTempName knows
	f, err := root.OpenFile(nfd, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return runtime.GOOS == "darwin", fmt.Errorf("normalization probe: %w", err)
	}
	_ = f.Close()
	defer removeProbe(root, nfd, "ignores Unicode normalization", warn)
	_, err = root.Stat(nfc)
	return err == nil, nil
}

// caseInsensitive reports whether the filesystem holding root ignores case, by
// creating a probe file and looking it up under a different case. If the probe
// can't be created it assumes the platform default, and assumed is why
// (#2128 review). A probe it can't remove is said on warn (removeProbe,
// #2490).
func caseInsensitive(root *os.Root, warn io.Writer) (insensitive bool, assumed error) {
	var suffix [probeHexDigits / 2]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return platformCaseInsensitive(), fmt.Errorf("case probe: %w", err)
	}
	name := caseProbeName(suffix) // #2888: a name IsRestoreTempName knows
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return platformCaseInsensitive(), fmt.Errorf("case probe: %w", err)
	}
	_ = f.Close()
	defer removeProbe(root, name, "ignores case", warn)
	_, err = root.Stat(strings.ToLower(name))
	return err == nil, nil
}

// removeProbe removes name, the file a probe created in the directory root
// holds to check whether the destination does what what says (as "ignores
// case"), and says on warn when it can't, naming the file left there,
// escaped, and why (#2490). A directory that lets a file be made in it and
// none be removed, as under an ACL on macOS or with the append-only
// attribute on Linux, leaves it, and the probe left it without a word. The
// same ACL or attribute usually stops the user too, and root on Linux, so
// it says when the file can be deleted (the #2523 review). The answer the
// probe found stands: it was found before the remove.
func removeProbe(root *os.Root, name, what string, warn io.Writer) {
	if err := root.Remove(name); err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  Couldn't remove %q, created to check whether the destination %s, so it is left "+
			"there (%v): %s\n", filepath.Join(root.Name(), name), what, errOf(err), deleteLeftOnce)
	}
}

// deleteLeftOnce is when what a probe, or a check of a restore's
// destination, left there can be deleted: the ACL or attribute that kept
// it from being removed usually keeps the user from it too (the #2523
// review).
const deleteLeftOnce = "delete it once the ACL or attributes of the directory that holds it allow it"

// platformCaseInsensitive is the usual default: macOS and Windows filesystems
// ignore case, Linux ones don't.
func platformCaseInsensitive() bool {
	return runtime.GOOS == "darwin" || runtime.GOOS == "windows"
}

// DefaultRestoreConcurrency bounds how many chunk groups BatchRestore downloads
// and extracts in parallel unless SetConcurrency says otherwise. Enough to hide
// per-request latency (the direct-upload win) without holding too many
// decompressed chunks in memory at once.
const DefaultRestoreConcurrency = 16

// errIntegrity is what an integrityError is (errors.Is): a failure of the
// bytes a restore read against what the manifest records.
var errIntegrity = errors.New("the stored data doesn't match the manifest")

// integrityError is a failure of the bytes a restore read against what the
// manifest records: a checksum or a size that doesn't match, or a checksum it
// can't recompute. Its message is the failure's own.
type integrityError struct{ error }

// Unwrap returns the failure.
func (e *integrityError) Unwrap() error { return e.error }

// Is reports whether target is errIntegrity.
func (e *integrityError) Is(target error) bool { return target == errIntegrity }

// ErrNotStored is the refusal of a file the manifest records no object for:
// its S3Key is empty, so nothing names its data (#3163). A failed run's
// entry records one (#902), and so does a duplicate whose original
// Builder.PatchDuplicateLocations didn't find stored.
var ErrNotStored = errors.New("the manifest records no object for it")

// errRefusingToRestore starts each refusal of a file for its path or for
// what is at its name at the destination: one that escapes the destination,
// a symlink, a directory or another file where the file goes, a name Windows
// would open as another's.
var errRefusingToRestore = errors.New("refusing to restore")

// ownFailure is whether err fails a file on its own, whatever else is going
// on, and so is never the cancellation's (RestoreStats.Canceled, the #2646
// review's third round, item 3): the bytes read don't match the manifest
// (errIntegrity, errNotInFrame), the manifest records no object for it
// (ErrNotStored, #3163), the restore refused the file's path or what is at
// its name (errRefusingToRestore, a refusal as it is written, a name Windows
// can't create), or the guard refused the data's storage (trustRefusal). A failure recorded just after a Ctrl-C counted as the
// cancellation's whatever its error, so a checksum mismatch made restore
// exit 130, to be run again with --skip-existing, the integrity failure only
// in the cause.
func ownFailure(err error) bool {
	var unwritable *unwritableError
	return errors.Is(err, errIntegrity) || errors.Is(err, errNotInFrame) || errors.Is(err, errRefusingToRestore) ||
		errors.Is(err, ErrNotStored) || isWriteRefusal(err) || errors.As(err, &unwritable) || trustRefusal(err)
}

// trustRefusal is whether err holds the guard's refusal of the data a read
// wrote (ManifestStorageGuard.FailReads): a verdict on the manifest or the
// data's storage, or a check that couldn't run for a reason other than the
// cancellation, which stopped it.
func trustRefusal(err error) bool {
	for _, verdict := range []error{ErrManifestDowngrade, ErrManifestKeyNotTrusted, ErrUploadIDMismatch, ErrEncryptedManifest,
		ErrDataStoredOver, ErrDataOutsideRecordedKey, ErrDataObjectMissing} {
		if errors.Is(err, verdict) {
			return true
		}
	}
	return (errors.Is(err, ErrManifestUnchecked) || errors.Is(err, ErrAliasUnresolved)) && !errors.Is(err, context.Canceled)
}

// noteFailure counts n files as failed and records why. Every failure path goes
// through here so Failed and its reasons can't drift apart. Safe for concurrent
// use.
//
// The files count as the cancellation's (RestoreStats.Canceled) only when
// the restore's context was cancelled as the failure is recorded, and their
// read didn't arrive in full (signalsFailure): err holds their S3 read's
// cut (cutReadError, which the body fails the read with, s3Body), or the
// cancellation stopped them before it. The #2646 review's fifth round: the
// error's shape decided, so a timeout, or a stored object truncated whose
// size the manifest doesn't record, found just after a Ctrl-C, made the
// command exit 130, and a direct object whose body a cancellation ended
// cleanly, short, exited 1 as an integrity failure. The sixth round: whether
// the body was cut by the time the failure was recorded decided, so a
// member's checksum failure, with a decoder reading ahead cut by a Ctrl-C
// after it, made the command exit 130.
func (se *SelectiveExtractor) noteFailure(stats *RestoreStats, n int64, err error) {
	if n <= 0 {
		return
	}
	atomic.AddInt64(&stats.Failed, n)
	if stats.canceled != nil && stats.canceled() && signalsFailure(err) {
		atomic.AddInt64(&stats.Canceled, n)
	}
	if err == nil {
		return
	}
	se.warnTempsLeft(err)
	se.errMu.Lock()
	if len(stats.Errors) < maxRecordedErrors {
		for len(stats.errorFiles) < len(stats.Errors) {
			stats.errorFiles = append(stats.errorFiles, 1) // as FailedUnnamed counts one
		}
		stats.Errors = append(stats.Errors, err.Error())
		stats.errorFiles = append(stats.errorFiles, n)
	}
	se.errMu.Unlock()
}

// restoreGroup downloads one chunk group (unless cached) and writes its files,
// updating stats atomically. Safe to call concurrently across distinct groups.
func (se *SelectiveExtractor) restoreGroup(ctx context.Context, grp *chunkGroup, root *os.Root, destDir string, stats *RestoreStats) {
	r, done, err := se.objectReader(ctx, grp.s3Key, stats)
	if err != nil {
		se.noteFailure(stats, int64(len(grp.files)), err)
		return
	}
	defer done()

	var restored int
	var written int64
	if grp.direct {
		// One S3 object == one file; write the raw bytes. #2105 review, L1:
		// a file refused as it is written fails alone, as in a chunk.
		var refused []error
		restored, written, err = se.writeDirectFiles(r, grp.files, root, destDir, &refused)
		if len(refused) > 0 {
			err = &writeRefusals{refused: refused, rest: err}
		}
	} else {
		restored, written, err = se.extractFromChunk(r, grp.s3Key, grp.files, root, destDir)
	}
	atomic.AddInt64(&stats.Restored, int64(restored))
	atomic.AddInt64(&stats.Bytes, written)
	if err != nil {
		se.noteGroupFailure(stats, int64(len(grp.files))-int64(restored), err)
	}
}

// noteGroupFailure counts n files of a group, those it didn't restore, as
// failed with err. The files that failed one by one (writeRefusals: refused
// as they were written, #2105 item 4, or on a walk, a member that doesn't
// match the manifest, #3165) are counted one by one, each with its own
// reason, and the rest with what failed them, in one entry of
// RestoreStats.Errors. When that stopped a walk, the entry names a few of
// the files it left (writeRefusals.left, leftUnrestored), where they were
// counted under it unnamed (#3165). The #3179 review, round 1, 3: one entry,
// not one a file, which filled the entries' cap (maxRecordedErrors), so
// another chunk's failure wasn't recorded.
//
// The #3179 review, round 2, C: so a walk's files that failed one by one
// take maxWalkEntries entries, one a file, and those after them one more
// (moreNotRestored): a chunk of files whose members don't match their
// checksums filled the cap the same way. Round 3: the temporary file each
// failure left is said on the warnings (warnTempsLeft), those of the
// failures the one more folds in too.
func (se *SelectiveExtractor) noteGroupFailure(stats *RestoreStats, n int64, err error) {
	var refusals *writeRefusals
	if !errors.As(err, &refusals) {
		se.noteFailure(stats, n, err)
		return
	}
	own := refusals.refused
	if refusals.walked != "" && len(own) > maxWalkEntries {
		own = own[:maxWalkEntries]
	}
	for _, r := range own {
		se.noteFailure(stats, 1, r)
	}
	if more := refusals.refused[len(own):]; len(more) > 0 {
		for _, r := range more[1:] { // the first is the summary's cause, which noteFailure says
			se.warnTempsLeft(r)
		}
		se.noteFailure(stats, int64(len(more)), moreNotRestored(refusals.walked, more, refusals.files[len(own):]))
	}
	rest, cause := n-int64(len(refusals.refused)), refusals.rest
	if cause != nil && len(refusals.left) > 0 {
		cause = leftUnrestored(cause, rest, refusals.left)
	}
	se.noteFailure(stats, rest, cause)
}

// maxWalkEntries is how many entries of RestoreStats.Errors a walk of a
// chunk takes for the files it failed one by one, one a file, before those
// after them share one more (moreNotRestored).
const maxWalkEntries = 3

// moreNotRestored is the one entry of RestoreStats.Errors for the files a
// walk of the chunk at key failed one by one past its maxWalkEntries: errs,
// their failures, of files, in the walk's order. It counts them, names up to
// three, in order of their paths, and gives the first's cause.
func moreNotRestored(key string, errs []error, files []*FileEntry) error {
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Path)
	}
	sort.Strings(names)
	const show = 3
	if len(names) <= show {
		return fmt.Errorf("%s: %d more file(s) not restored: %s (first cause: %w)", key, len(errs),
			strings.Join(names, ", "), errs[0])
	}
	return fmt.Errorf("%s: %d more file(s) not restored, among them %s (first cause: %w)", key, len(errs),
		strings.Join(names[:show], ", "), errs[0])
}

// leftUnrestored is cause, what stopped a walk, saying that it left n files
// unrestored, naming up to three of left, those files, in order of their
// paths.
func leftUnrestored(cause error, n int64, left []*FileEntry) error {
	names := make([]string, 0, len(left))
	for _, f := range left {
		names = append(names, f.Path)
	}
	sort.Strings(names)
	const show = 3
	if len(names) <= show && int64(len(names)) == n {
		return fmt.Errorf("%w: %d file(s) not restored: %s", cause, n, strings.Join(names, ", "))
	}
	return fmt.Errorf("%w: %d file(s) not restored, among them %s", cause, n, strings.Join(names[:min(show, len(names))], ", "))
}

// maxBufferedObject is the largest object restore reads into memory, and so
// the largest it can cache. A larger one is decoded and written as it streams
// in (#1034): one big file makes one big chunk, and holding it — then the file
// again, to hash it — took 1.37 GB of memory to restore a 400 MiB file, so a
// file that uploaded fine could not be restored on an ordinary host.
const maxBufferedObject = 64 << 20

// maxBufferedBytes caps the bytes a restore's groups hold in memory at once,
// across all of them (#2024): four objects of maxBufferedObject. Each of up
// to DefaultRestoreConcurrency groups read its object of 64 MiB or less
// whole, so a restore of large unframed chunks held about 16 of them, 1 GiB
// and more, which a 2 GB host can't spare. A group whose object would take
// the restore past the cap streams it instead, as it streams a larger one.
//
// #2033 review round 2: a frame group's frame, its compressed bytes and the
// bytes they decode to, counts against the same cap, and the group waits for
// room (waitBuffer), since a frame can't stream. The cap bounds what the
// groups read and decode into, not the decoders' or the SDK's own buffers.
const maxBufferedBytes = 4 * maxBufferedObject

// reserveBuffer reserves n of the bytes the extractor's groups may hold in
// memory (maxBufferedBytes, #2024), and reports whether it could; a group
// that can't streams its object instead. releaseBuffer gives them back.
func (se *SelectiveExtractor) reserveBuffer(n int64) bool {
	limit := se.bufferLimit()
	for {
		cur := se.buffered.Load()
		if cur+n > limit {
			return false
		}
		if se.buffered.CompareAndSwap(cur, cur+n) {
			se.notePeak(cur + n)
			return true
		}
	}
}

// bufferLimit is the cap on the bytes the extractor's groups hold in memory
// at once: maxBufferedBytes, or bufferCap when a test sets one.
func (se *SelectiveExtractor) bufferLimit() int64 {
	if se.bufferCap > 0 {
		return se.bufferCap
	}
	return maxBufferedBytes
}

// decodeStart is how much of a frame's recorded decoded size, size, its
// decode allocates at once, with reserved bytes of the cap, limit, held for
// the frame (#2033 review round 2, Low 2). A reservation within the cap
// bounds the recorded size, so all of it is allocated at once, the one
// buffer the frame needs. A frame reserved alone, past the cap, records a
// size nothing bounds, and a crafted manifest sets it (#1430), so its buffer
// starts at maxBufferedObject and grows as the decode goes.
func decodeStart(size, reserved, limit int64) int64 {
	if reserved <= limit {
		return size
	}
	return min(size, maxBufferedObject)
}

// reserveAlone reserves n when nothing else is reserved, however much it is
// (#2033 review round 2): a frame larger than the cap runs alone.
func (se *SelectiveExtractor) reserveAlone(n int64) bool {
	if !se.buffered.CompareAndSwap(0, n) {
		return false
	}
	se.notePeak(n)
	return true
}

// notePeak records v as bufferedPeak when it is the most held yet.
func (se *SelectiveExtractor) notePeak(v int64) {
	for peak := se.bufferedPeak.Load(); v > peak && !se.bufferedPeak.CompareAndSwap(peak, v); {
		peak = se.bufferedPeak.Load()
	}
}

// waitBuffer reserves n, waiting while the restore's groups hold too much
// for it (#2033 review round 2). A frame group waits where a whole object
// streams, since #439 checks a frame's bytes before they are decoded, so a
// frame can't stream. n more than the cap is reserved once nothing else is.
// When ctx ends first, it returns ctx's error, having reserved nothing.
//
// No group waits while it holds a reservation, and every holder gives its
// bytes back after bounded work, so a wait ends: either another group holds
// bytes it will give back, waking this one, or nothing is held and this one
// goes ahead.
func (se *SelectiveExtractor) waitBuffer(ctx context.Context, n int64) error {
	for {
		se.bufMu.Lock()
		if se.bufFreed == nil {
			se.bufFreed = make(chan struct{})
		}
		freed := se.bufFreed // taken before the try, so a give-back after it wakes this wait
		se.bufMu.Unlock()
		if se.reserveBuffer(n) || se.reserveAlone(n) {
			return nil
		}
		select {
		case <-freed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// releaseBuffer gives back n reserved bytes, and wakes the groups waiting
// for room.
func (se *SelectiveExtractor) releaseBuffer(n int64) {
	if n == 0 {
		return
	}
	se.buffered.Add(-n)
	se.bufMu.Lock()
	if se.bufFreed != nil {
		close(se.bufFreed)
		se.bufFreed = nil
	}
	se.bufMu.Unlock()
}

// objectReader returns a reader over the object at s3Key and a func to call
// when done with it (#1034). The bytes come from the cache, when the
// extractor keeps one; or from a download held in memory (and cached, by an
// extractor that keeps a cache), when the object turns out to be at most
// maxBufferedObject and the restore's groups hold less than maxBufferedBytes
// (#2024); or else straight from the response body. Either way the read is
// bounded and checked as openChunkStream describes, so a body that is cut
// short or runs past its bound fails the read in progress and the file being
// written is discarded.
func (se *SelectiveExtractor) objectReader(ctx context.Context, s3Key string, stats *RestoreStats) (io.Reader, func(), error) {
	if data := se.cache.get(s3Key); data != nil {
		return bytes.NewReader(data), func() {}, nil
	}
	body, size, err := se.openChunkStream(ctx, s3Key)
	if err != nil {
		return nil, nil, err
	}
	// #2024: an object of unreported size reserves the most it can buffer.
	reserve := size
	if size < 0 {
		reserve = maxBufferedObject + 1
	}
	if size > maxBufferedObject || !se.reserveBuffer(reserve) {
		atomic.AddInt64(&stats.ChunksDownloaded, 1)
		return body, func() { _ = body.Close() }, nil
	}
	release := func() { se.releaseBuffer(reserve) }
	// Small, or of unreported size: read up to the buffering limit, and keep
	// (and cache) the bytes when that turns out to be the whole object.
	head, err := readHead(body, size)
	if err != nil {
		_ = body.Close()
		release()
		return nil, nil, fmt.Errorf("read S3 body %q: %w", s3Key, err)
	}
	atomic.AddInt64(&stats.ChunksDownloaded, 1)
	if int64(len(head)) <= maxBufferedObject {
		_ = body.Close()
		se.cache.put(s3Key, head)
		return bytes.NewReader(head), release, nil
	}
	return io.MultiReader(bytes.NewReader(head), body), func() { _ = body.Close(); release() }, nil
}

// readHead reads body, an object of size bytes (-1 when unreported), up to
// maxBufferedObject+1 bytes. #2024: of a reported size it reads into one
// buffer of that size, where io.ReadAll grew its buffer as it read, so a
// group held about twice its object; it reads on past the size only if the
// body runs on, as io.ReadAll would have.
func readHead(body io.Reader, size int64) ([]byte, error) {
	if size < 0 {
		return io.ReadAll(io.LimitReader(body, maxBufferedObject+1))
	}
	head := make([]byte, size)
	if _, err := io.ReadFull(body, head); err != nil {
		return nil, err
	}
	rest, err := io.ReadAll(io.LimitReader(body, maxBufferedObject+1-size))
	if err != nil {
		return nil, err
	}
	if len(rest) > 0 {
		head = append(head, rest...)
	}
	return head, nil
}

// openChunkStream opens the object at s3Key and returns its body and reported
// size (-1 when unreported). The body fails a read it was cut at with a
// cutReadError (s3Body), against its reported size or, when it reports none,
// the size the manifest records for the object (recordedObjectSize), and so
// does a GET that fails as a cut one does (the #2646 review's fifth round).
//
// CSH-SEC-003: the read is bounded as readLimit says. #905: an object SHORTER than the manifest's
// trusted size is refused too: a truncated or empty object (e.g. an upload
// retry that re-sent a drained stream, #901) otherwise decodes to fewer
// entries than the manifest promises. A reported size outside those bounds is
// refused before any byte is read, and the body itself fails a read that
// passes the limit, or a clean end short of the trusted size.
func (se *SelectiveExtractor) openChunkStream(ctx context.Context, s3Key string) (io.ReadCloser, int64, error) {
	// Normalize the stored key: some upload paths record ChunkEntry/FileEntry
	// S3Key as a full URL or a bucket-qualified path (#273), which can't be used
	// as an object key verbatim. getObject resolves every shape to the real
	// object key relative to the bucket.
	out, err := se.getObject(ctx, s3Key, nil)
	if err != nil {
		return nil, 0, cutGet(fmt.Errorf("S3 GetObject %q: %w", s3Key, err))
	}
	what := "chunk object " + s3Key
	limit := se.readLimit(s3Key, out.ContentLength)
	if err := checkContentLength(out.ContentLength, limit, what); err != nil {
		_ = out.Body.Close()
		return nil, 0, err
	}
	size := int64(-1)
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	want := se.trustedChunkSize(s3Key)
	if want > 0 && size >= 0 && size < want {
		_ = out.Body.Close()
		return nil, 0, truncatedObjectError(s3Key, size, want)
	}
	declared := size
	if declared < 0 {
		declared = se.recordedObjectSize(s3Key)
	}
	limited := &limitedBody{r: out.Body, max: limit, min: want, what: what,
		short: func(got int64) error { return shortBody(s3Key, got, want) }}
	return newS3Body(limited, declared, limited), size, nil
}

// recordedObjectSize is the size the manifest records for the object at
// s3Key, as a body that reports none is judged by (s3Body): a chunk's
// trusted size (trustedChunkSize), or a direct object's file's size, or -1
// when it records none it vouches for. A direct object's, with verification
// off, is none: --no-verify restores its bytes as they are, of any length
// (#905), so its record is no length its body is held to (the #2646
// review's sixth round: a body that ends short of that length fails its
// read, s3Body).
func (se *SelectiveExtractor) recordedObjectSize(s3Key string) int64 {
	for i := range se.manifest.Chunks {
		if se.manifest.Chunks[i].S3Key == s3Key {
			if want := se.trustedChunkSize(s3Key); want > 0 {
				return want
			}
			return -1
		}
	}
	for i := range se.manifest.Files {
		if se.manifest.Files[i].S3Key == s3Key {
			if !se.verify {
				return -1
			}
			return se.manifest.Files[i].Size
		}
	}
	return -1
}

// truncatedObjectError reports an object shorter than the manifest's record of
// it (#905): one whose reported size is short, the object's own failure.
func truncatedObjectError(s3Key string, got, want int64) error {
	return &integrityError{fmt.Errorf("object %q is %d bytes but the manifest records %d: truncated or incomplete upload",
		s3Key, got, want)}
}

// shortBody reports a body that ended, cleanly, after got bytes of an object
// the manifest records as want: a truncated object, or a GET a cancellation
// cut (shortBodyError, the #2646 review's fourth round, item 3), as the
// length its answer declared tells (s3Body).
func shortBody(s3Key string, got, want int64) error {
	return &shortBodyError{fmt.Errorf("object %q ended after %d bytes but the manifest records %d: truncated or "+
		"incomplete upload, or a read cut short", s3Key, got, want)}
}

// resolveEntry finds the manifest entry for a restore target. It tries an exact
// path match first (via the O(1) index), then falls back to matching by relative
// suffix / basename — so `--file greeting.txt` resolves even though manifests
// currently store the file's absolute source path. (Issue #228)
func (se *SelectiveExtractor) resolveEntry(target string) *FileEntry {
	e, _ := se.resolveEntryErr(target)
	return e
}

// resolveEntryErr resolves target like resolveEntry, and says why when it can't:
// an ambiguous suffix or basename is an error naming the candidates (#921). The
// first suffix match used to win, so --file a/b.txt silently restored x/a/b.txt
// when y/a/b.txt also existed.
func (se *SelectiveExtractor) resolveEntryErr(target string) (*FileEntry, error) {
	e, _, err := se.resolveTarget(target)
	return e, err
}

// namedFiles is the files a restore's targets have named so far (#2702),
// by path: a file named twice, by one name or by two (a suffix and its full
// path), is one file of the restore. The #2714 review: by path, not by
// entry, as the parts of a split file share one, and two names of it can
// resolve to two of them: FindFile gives the last part indexed, the suffix
// and basename scans the first.
type namedFiles map[string]bool

// again reports whether a target before named e's file, and notes it as
// named. A target that names no file (e nil) is never a repeat.
func (n namedFiles) again(e *FileEntry) bool {
	if e == nil {
		return false
	}
	if n[e.Path] {
		return true
	}
	n[e.Path] = true
	return false
}

// DistinctTargets returns targets without those naming a file a target
// before them names (#2702), as BatchRestore restores and counts that file
// once. The #2714 review: a caller that counts the files of targets, as
// `restore jobs download` counts those its failures may be (filesReading),
// passes these, so it counts what BatchRestore restores. A target that
// names no file is kept, for the restore to fail.
func (se *SelectiveExtractor) DistinctTargets(targets []string) []string {
	named := make(namedFiles, len(targets))
	out := make([]string, 0, len(targets))
	for _, target := range targets {
		e, _, _ := se.resolveTarget(target) // one that fails names no file
		if !named.again(e) {
			out = append(out, target)
		}
	}
	return out
}

// resolveTarget is resolveEntryErr, saying whether target was found only
// with its `\` read as separators (slashed).
//
// #1836: a target spelled as a Windows path, as `sub\y.txt` copied from a
// Windows writer, names the file a POSIX shell's `\` doesn't. It is read as
// written first, since a POSIX name may hold a `\`, and only when nothing
// matches it so is it read slashed. #1886 review round 2: restore then says
// which file it took it for (RestoreStats.Slashed), unless the file is a
// Windows writer's (windowsSource), whose `\` is a separator: the target
// named it exactly (round 3).
func (se *SelectiveExtractor) resolveTarget(target string) (e *FileEntry, slashed bool, err error) {
	e, err = se.resolveAsWritten(target)
	if e != nil || err != nil || !windowsPath(target) {
		return e, false, err
	}
	e, err = se.resolveAsWritten(strings.ReplaceAll(target, `\`, "/"))
	return e, e != nil && !se.windowsSource(e.Path), err
}

// SlashedTargets returns what RestoreStats.Slashed says of the targets of a
// restore into destDir, which a dry run doesn't make, or a command that
// resolves its targets before it restores them (download --files) doesn't
// pass it (#1886 review round 3). A target that doesn't resolve is left out.
func (se *SelectiveExtractor) SlashedTargets(targets []string, destDir string) []string {
	var out []string
	for _, target := range targets {
		e, slashed, err := se.resolveTarget(target)
		if err == nil && slashed && len(out) < maxRecordedErrors {
			out = append(out, se.slashedNote(target, destDir, e))
		}
	}
	return out
}

// slashedNote is the RestoreStats.Slashed entry of target, which names e
// only with its `\` read as separators: "target as path", with path where a
// restore into destDir writes e (#1886 review round 3). The path e records
// is the uploading host's, and read as this host's it names another file.
// An entry with no safe path component, which the restore refuses, is named
// by the path it records.
func (se *SelectiveExtractor) slashedNote(target, destDir string, e *FileEntry) string {
	segs, err := se.restoreSegments(e.Path)
	if err != nil {
		return target + " as the file recorded as " + e.Path
	}
	return target + " as " + filepath.Join(append([]string{destDir}, segs...)...)
}

// resolveAsWritten is resolveEntryErr with target read as it is written.
func (se *SelectiveExtractor) resolveAsWritten(target string) (*FileEntry, error) {
	if entry := se.query.FindFile(target); entry != nil {
		return entry, nil
	}
	// Manifest paths are always slash-separated (the portable format convention),
	// so resolve in slash space regardless of host OS. filepath here would use "\"
	// on Windows and never match the manifest's "/" paths — `restore --file
	// a/b.txt` then failed on Windows (#563). ToSlash the target (a user-supplied
	// --file may use either separator) and the manifest paths (belt-and-suspenders).
	clean := path.Clean(filepath.ToSlash(target))
	// When the target carries a path (not a bare basename), match it exactly or by
	// path-suffix across ALL entries FIRST, so a unique suffix match always wins
	// even when many files share the basename. (The previous single-pass resolver
	// bailed on basename ambiguity before it could reach the target's suffix match,
	// so a fully-qualified path failed whenever ≥2 other files shared its basename
	// earlier in the manifest — 46% of a random ~/src sample, since source trees are
	// full of repeated names like abort.d.ts / __init__.py.)
	if strings.ContainsRune(clean, '/') {
		var suffix []*FileEntry
		for i := range se.manifest.Files {
			p := se.slashPath(se.manifest.Files[i].Path)
			if p == clean {
				return &se.manifest.Files[i], nil
			}
			if strings.HasSuffix(p, "/"+clean) && !containsPath(suffix, se.manifest.Files[i].Path) {
				suffix = append(suffix, &se.manifest.Files[i])
			}
		}
		switch len(suffix) {
		case 1:
			return suffix[0], nil
		case 0:
		default:
			return nil, ambiguousTarget(target, suffix)
		}
	}
	// Bare basename (e.g. `--file greeting.txt`), or a path with no suffix match:
	// resolve by basename, but only when it is unambiguous.
	base := path.Base(clean)
	var matches []*FileEntry
	for i := range se.manifest.Files {
		if path.Base(se.slashPath(se.manifest.Files[i].Path)) == base && !containsPath(matches, se.manifest.Files[i].Path) {
			matches = append(matches, &se.manifest.Files[i])
		}
	}
	switch len(matches) {
	case 0:
		return nil, nil
	case 1:
		return matches[0], nil
	default:
		return nil, ambiguousTarget(target, matches) // require a more specific target
	}
}

// containsPath reports whether es already holds an entry for p (split-file
// parts share a path and are one file).
func containsPath(es []*FileEntry, p string) bool {
	for _, e := range es {
		if e.Path == p {
			return true
		}
	}
	return false
}

// ambiguousTarget names up to five of the entries a restore target matches.
func ambiguousTarget(target string, es []*FileEntry) error {
	var names []string
	for i, e := range es {
		if i == 5 {
			names = append(names, fmt.Sprintf("and %d more", len(es)-5))
			break
		}
		names = append(names, e.Path)
	}
	return fmt.Errorf("%s: matches %d files (%s); give more of the path", target, len(es), strings.Join(names, ", "))
}

// writeDirectFiles writes a direct-upload object (a file's raw bytes, one
// object per file), read from r, to each of files under destDir. The output
// path is dataset-relative and never outside destDir. (Issue #228)
//
// #1034: the object streams to the first file's temporary file, hashed on the
// way, and is checked before that file is committed; any further entry for the
// same object is copied from the committed file. Nothing holds the object in
// memory.
//
// #2105 review, L1: a file the write-time check refuses (aliasedWriteError)
// fails alone, added to refused, and the others are written. The first
// file's bytes, refused so, stay in its temporary file, which the others are
// copied from, until the call ends.
func (se *SelectiveExtractor) writeDirectFiles(r io.Reader, files []*FileEntry, root *os.Root, destDir string,
	refused *[]error) (int, int64, error) {
	var restored int
	var totalBytes int64
	var firstRel string  // a verified copy later entries are written from
	var kept *atomicFile // the first file, refused as it was written, when firstRel is its temporary file
	var keptAt int       // where kept's refusal is in refused
	defer func() {
		if kept != nil {
			// #2533: its refusal says what its temporary file left.
			(*refused)[keptAt] = withLeft((*refused)[keptAt], kept.abort())
		}
	}()
	for _, entry := range files {
		// #282: preserve directory structure under destDir, escape-safe. #341:
		// resolve through the root so a symlinked parent or leaf inside destDir
		// is refused instead of followed.
		rel, err := se.prepareRestore(root, destDir, entry)
		if err != nil {
			return restored, totalBytes, err
		}
		src := r
		var srcFile *os.File
		if firstRel != "" {
			if srcFile, err = openRestored(root, firstRel); err != nil {
				return restored, totalBytes, fmt.Errorf("read %s: %w", firstRel, err)
			}
			src = srcFile
		}
		n, f, err := se.writeDirectObject(src, entry, root, rel, firstRel == "")
		if srcFile != nil {
			_ = srcFile.Close()
		}
		if isWriteRefusal(err) {
			*refused = append(*refused, err)
			if f != nil {
				kept, keptAt, firstRel = f, len(*refused)-1, f.tmp
			}
			continue
		}
		if err != nil {
			return restored, totalBytes, err
		}
		restoreModTime(root, rel, entry.ModTime)
		if firstRel == "" {
			firstRel = rel
		}
		restored++
		totalBytes += n
	}
	return restored, totalBytes, nil
}

// writeDirectObject streams a direct object from r to rel, committing it only
// if it passes verification. With keep, a file the write-time check refuses
// is returned with the refusal, finished, for the caller to read and abort
// (tryPublish).
func (se *SelectiveExtractor) writeDirectObject(r io.Reader, entry *FileEntry, root *os.Root, rel string,
	keep bool) (int64, *atomicFile, error) {
	// #1241: the recorded mode, under the tar-header rules (no setuid, setgid
	// or sticky); none on an older upload.
	mode, recorded := entry.RecordedMode()
	a, err := createAtomic(root, rel, restoreMode(root, rel, int64(mode), recorded))
	if err != nil {
		return 0, nil, err
	}
	se.restoring(a)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(a, h), r)
	if err != nil {
		return 0, nil, withLeft(fmt.Errorf("read %s: %w", entry.Path, err), a.abort())
	}
	// #270: never write corrupt bytes. If the downloaded object doesn't match
	// the recorded checksum, discard it and let the caller count it as failed
	// rather than restoring a bad file.
	if se.digestMismatch(entry, h.Sum(nil)) {
		return 0, nil, withLeft(&integrityError{se.directMismatch(entry)}, a.abort())
	}
	// #905: a direct object is the file's raw bytes, so its length must match
	// the recorded size. Without this, a file with no recorded checksum and an
	// empty or short object was written short and counted as restored. Part of
	// verification: --no-verify restores the stored bytes as they are.
	if se.verify && n != entry.Size {
		// #2646 review, fourth round: the bytes were read in full, so a
		// size that doesn't match is the object's own (integrityError).
		return 0, nil, withLeft(&integrityError{fmt.Errorf("%s: stored object is %d bytes but the manifest records %d",
			entry.Path, n, entry.Size)}, a.abort())
	}
	if err := a.finish(); err != nil {
		return 0, nil, err
	}
	if err := a.tryPublish(); err != nil {
		if isWriteRefusal(err) {
			if keep {
				return 0, a, err
			}
			err = withLeft(err, a.abort())
		}
		return 0, nil, err
	}
	return n, nil, nil
}

// BatchRestoreByDVCStage restores all files tagged with the given DVC pipeline
// stage name. Returns an error when the stage is not present in the manifest.
func (se *SelectiveExtractor) BatchRestoreByDVCStage(ctx context.Context, stage, destDir string) (*RestoreStats, error) {
	paths := se.DVCStagePaths(stage)
	if len(paths) == 0 {
		return &RestoreStats{}, fmt.Errorf("no files found for DVC stage %q", stage)
	}
	return se.BatchRestore(ctx, paths, destDir)
}

// BatchRestoreByCommit restores all files associated with a git commit SHA.
// Returns an error when the commit is not recorded in the manifest.
func (se *SelectiveExtractor) BatchRestoreByCommit(ctx context.Context, commit, destDir string) (*RestoreStats, error) {
	paths := se.CommitPaths(commit)
	if len(paths) == 0 {
		return &RestoreStats{}, fmt.Errorf("no files found for git commit %q", commit)
	}
	return se.BatchRestore(ctx, paths, destDir)
}

// readLimit returns the byte cap for reading the object at s3Key (CSH-SEC-003),
// given the size the server reports for it (nil when unreported).
//
// A size the manifest vouches for bounds the read, plus objectSizeSlack: a
// chunk's trusted size (trustedChunkSize), or a direct object's file size. A
// chunk whose recorded size is only an estimate is bounded by the object's
// reported size instead, within MaxObjectBytes. #976: before #445 (v0.24.0) a
// chunk's CompressedSize was the uncompressed-content estimate, and a plain
// .tar chunk of many small files is larger than that by its headers and
// padding, 512 bytes and more a file, so its restore was refused as over the
// limit. Whether a chunk's size is trusted depends on the version that wrote
// the chunk, not the manifest it is read through (#971, #1101).
func (se *SelectiveExtractor) readLimit(s3Key string, reported *int64) int64 {
	for i := range se.manifest.Chunks {
		if se.manifest.Chunks[i].S3Key != s3Key {
			continue
		}
		if want := se.trustedChunkSize(s3Key); want > 0 {
			return objectReadLimit(want)
		}
		if reported != nil && *reported >= 0 && *reported <= MaxObjectBytes {
			return *reported
		}
		return MaxObjectBytes
	}
	return objectReadLimit(se.expectedObjectBytes(s3Key))
}

// expectedObjectBytes returns the size the manifest declares for the object at
// s3Key — a chunk's CompressedSize, else a direct-upload file's Size — or 0 when
// the manifest declares no size for it. Used to bound restore reads
// (CSH-SEC-003).
func (se *SelectiveExtractor) expectedObjectBytes(s3Key string) int64 {
	for i := range se.manifest.Chunks {
		if se.manifest.Chunks[i].S3Key == s3Key {
			return se.manifest.Chunks[i].CompressedSize
		}
	}
	for i := range se.manifest.Files {
		if se.manifest.Files[i].S3Key == s3Key {
			return se.manifest.Files[i].Size
		}
	}
	return 0
}

// trustedChunkSize returns the chunk object's recorded CompressedSize when it is
// known to be the true size of the uploaded bytes, else 0 (unknown), as
// recordedChunkSize judges it. It is a lower bound for the stored object only
// when:
//   - the manifest is format 2.1 or later: before #445 (first released with 2.1,
//     in v0.24.0) CompressedSize held the UNCOMPRESSED estimate, so a v0.16-v0.18
//     chunk records 12 MiB for an 1.8 KB object; and
//   - the size was counted from the written bytes, which a whole-object checksum
//     or a frame index proves. Without either, the writer fell back to the
//     uncompressed estimate.
//
// Direct-upload objects are not covered here; writeDirectFiles checks their size
// against FileEntry.Size, under verification so --no-verify keeps its meaning.
//
// #971: the version is the one that wrote the chunk, not the manifest's. A
// merged chain carries the newest manifest's Version, and judging an old root's
// chunk by it trusted that chunk's 12 MiB estimate and failed the restore.
func (se *SelectiveExtractor) trustedChunkSize(s3Key string) int64 {
	for i := range se.manifest.Chunks {
		if c := &se.manifest.Chunks[i]; c.S3Key == s3Key {
			return recordedChunkSize(c, se.manifest.Version)
		}
	}
	return 0
}

// manifestAtLeast reports whether a "major.minor" manifest version is at least
// major.minor. An unparseable version is treated as older (no new guarantees).
func manifestAtLeast(version string, major, minor int) bool {
	var gotMajor, gotMinor int
	if _, err := fmt.Sscanf(version, "%d.%d", &gotMajor, &gotMinor); err != nil {
		return false
	}
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

// ChunkCompression is the exported entry point to chunkCompression, for callers
// outside this package (e.g. the rebalance path) that must decode a chunk by its
// per-chunk key extension rather than the manifest's single top-level type (#452,
// #482). One implementation, so the two can never drift.
func ChunkCompression(s3Key, manifestType string) string {
	return chunkCompression(s3Key, manifestType)
}

// chunkCompression returns the decompression a chunk needs. The chunk's S3 key
// extension is authoritative when present — the per-chunk signal the format spec
// documents (#452) — because the manifest's top-level compression_type is a
// single value even when an upload produced both compressed (.tar.zst) and plain
// (.tar) chunks, so decoding by it wraps a zstd reader around a plain tar and
// restores nothing. When the key carries no recognized archive extension, fall
// back to the manifest's declared type (the historical behavior).
func chunkCompression(s3Key, manifestType string) string {
	switch {
	case strings.HasSuffix(s3Key, ".tar.zst"), strings.HasSuffix(s3Key, ".zst"):
		return "zstd"
	case strings.HasSuffix(s3Key, ".tar.gz"), strings.HasSuffix(s3Key, ".gz"):
		return "gzip"
	case strings.HasSuffix(s3Key, ".tar"):
		return "none"
	default: // no recognized extension → trust the manifest's declared type
		switch manifestType {
		case "gzip", "gz":
			return "gzip"
		case "none":
			return "none"
		default: // "zstd" or "" → zstd, matching the historical reader default
			return "zstd"
		}
	}
}

// downloadChunkRange fetches just the byte range [offset, offset+length) of the
// S3 object at s3Key (format-2.1 random access, #436). partial reports whether
// the server honored the Range (HTTP 206 with a Content-Range header); a backend
// that ignores Range returns the whole object with partial=false, which the
// caller compensates for.
//
// #2033 review round 2: room, when set, is told how many bytes the answer
// holds before they are read, its reported length or, when it reports none,
// the read limit, and whether it is partial, so the caller can reserve them;
// its error fails the read. The answer is read into one buffer of its
// reported length (readSized).
func (se *SelectiveExtractor) downloadChunkRange(ctx context.Context, s3Key string, offset, length int64,
	room func(n int64, partial bool) error) (data []byte, partial bool, err error) {
	rng := fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	out, err := se.getObject(ctx, s3Key, aws.String(rng))
	if err != nil {
		return nil, false, cutGet(fmt.Errorf("S3 GetObject %q range %s: %w", s3Key, rng, err))
	}
	defer func() { _ = out.Body.Close() }()
	// CSH-SEC-003: a backend that ignores the Range returns the whole object, so
	// bound by the chunk's size (which covers both the honored range and the
	// whole-object fallback). A ranged response reports the range's length, not
	// the object's, so it is not passed as the object's size.
	limit := se.readLimit(s3Key, nil)
	if err := checkContentLength(out.ContentLength, limit, "chunk object "+s3Key); err != nil {
		return nil, false, err
	}
	size := int64(-1)
	if out.ContentLength != nil && *out.ContentLength >= 0 {
		size = *out.ContentLength
	}
	if room != nil {
		n := size
		if n < 0 {
			n = limit
		}
		if err := room(n, out.ContentRange != nil); err != nil {
			return nil, false, fmt.Errorf("read S3 body %q range %s: %w", s3Key, rng, err)
		}
	}
	// #2646 review, fifth round: the body says whether it arrived in full,
	// against the length its answer reported, or was cut (s3Body). An answer
	// whose reported length is short is the object's own, and frameBytes
	// refuses it by its length. The sixth round, item 1: an answer that
	// reports none is judged by the range it says it holds, or, when it
	// ignored the Range, by the object's recorded size, as openChunkStream
	// judges one; it was judged by none, so a frame cut cleanly was refused
	// as the object's own failure, and the command exited 1 for a Ctrl-C.
	declared := size
	if declared < 0 {
		declared = se.recordedObjectSize(s3Key)
		if out.ContentRange != nil {
			declared = answerRange(*out.ContentRange, length)
		}
	}
	read := newS3Body(out.Body, declared, nil)
	body, err := readSized(read, size, limit, "chunk object "+s3Key)
	if err != nil {
		return nil, false, fmt.Errorf("read S3 body %q range %s: %w", s3Key, rng, err)
	}
	// readSized returns a body short of its length as it is, so its cut is
	// said here.
	if read.cut() {
		return nil, false, &cutReadError{fmt.Errorf("read S3 body %q range %s: it ended after %d of the %d bytes "+
			"its answer reported", s3Key, rng, len(body), declared)}
	}
	return body, out.ContentRange != nil, nil
}

// readSized is readAllLimited for a body that reports its length, size (-1
// when it reports none). #2033 review round 2: it reads into one buffer of
// that length, where io.ReadAll grew its buffer as it read and held up to
// about twice the body, and reads on past it only if the body runs on, never
// past max. A body that ends short is returned short, for the caller to
// refuse by its length, as before.
func readSized(r io.Reader, size, max int64, what string) ([]byte, error) {
	if size < 0 || size > max {
		return readAllLimited(r, max, what)
	}
	buf := make([]byte, size)
	n, err := io.ReadFull(r, buf)
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return buf[:n], nil
	}
	if err != nil {
		return nil, err
	}
	rest, err := io.ReadAll(io.LimitReader(r, max-size+1))
	if err != nil {
		return nil, err
	}
	if size+int64(len(rest)) > max {
		return nil, fmt.Errorf("%s exceeds safety limit of %d bytes (CSH-SEC-003)", what, max)
	}
	if len(rest) > 0 {
		buf = append(buf, rest...)
	}
	return buf, nil
}

// frameBytes returns frame fr's compressed bytes from body, a ranged GET of
// it that the server honored (partial) or the whole object when it ignored the
// Range (#1429). Either way the result must be exactly fr.CompressedSize
// bytes: a frame outside the object, or a partial answer of another length,
// is an error.
func frameBytes(body []byte, partial bool, fr *FrameEntry) ([]byte, error) {
	if !partial {
		end := fr.CompressedOffset + fr.CompressedSize
		if fr.CompressedOffset < 0 || fr.CompressedSize <= 0 || end < fr.CompressedOffset || end > int64(len(body)) {
			return nil, fmt.Errorf("frame [%d, %d) is outside the %d-byte object", fr.CompressedOffset, end, len(body))
		}
		body = body[fr.CompressedOffset:end]
	}
	if int64(len(body)) != fr.CompressedSize {
		return nil, fmt.Errorf("ranged read of a %d-byte frame returned %d bytes", fr.CompressedSize, len(body))
	}
	return body, nil
}

// findFrame returns the frame whose uncompressed span fully contains
// [offset, offset+size), or nil if no single frame covers it (#436). A file
// may span several frames, since the archiver also cuts a frame mid-file once
// it fills (#502): no single frame covers such a file, and the caller
// restores it from the whole chunk (#3140).
func findFrame(frames []FrameEntry, offset, size int64) *FrameEntry {
	end := offset + size
	for i := range frames {
		f := &frames[i]
		if offset >= f.UncompressedOffset && end <= f.UncompressedOffset+f.UncompressedSize {
			return f
		}
	}
	return nil
}

// frameGroup collects the requested files that lie wholly within one frame of
// a chunk, so the frame is fetched and decoded once for all of them (#1036).
type frameGroup struct {
	chunk *ChunkEntry
	frame *FrameEntry
	files []*FileEntry
}

// frameKey identifies one frame of one chunk.
type frameKey struct {
	s3Key  string
	offset int64 // the frame's CompressedOffset
}

// wholeChunks shares a chunk that an endpoint returned whole, in answer to a
// ranged GET of one of its frames, with the BatchRestore call's other frame
// groups of that chunk (#1621). An endpoint that ignores Range answers every
// frame's GET with the whole chunk, and nothing kept it for the chunk's other
// frames, so a chunk was downloaded once for each frame that held a requested
// file: egress and time that grew with its frame count.
//
// Memory stays bounded by the work in flight (#2008). A chunk is held only
// while it has frame groups left to restore, and BatchRestore starts the
// groups in chunk order. Every chunk held then has a group in flight, or is
// the chunk whose groups are being started, so at most one more chunk is held
// than there are groups in flight.
//
// Until the call has an answer that shows the endpoint honors Range, a
// group waits for the first answer for its chunk instead of sending its own
// GET. Once an answer is partial, no group waits. A failed first GET is
// handed on to one more group, and when that one fails too, none of the
// chunk's groups waits.
//
// #2033: a held chunk counts against the restore's cap on the bytes its
// groups hold (maxBufferedBytes). The group whose answer is held hands it the
// bytes it reserved for it: the whole object, and room to decode the chunk's
// largest frame, its decode slot. The hold gives them back once the chunk's
// last group is done. A group that cuts its frame from the hold reserves
// room for its frame's decoded bytes when there is some, and otherwise
// decodes in the slot, one group at a time, so the hold never keeps its own
// chunk's groups from finishing, which would keep it held for good. For the
// same reason an answer is held only when no other group of its chunk is
// fetching: one that was would wait for room the hold takes, and the hold is
// given back only once that group is done. Each such group decodes its own
// answer instead, within its own reservation. Once a chunk is held, none of
// its groups fetches.
type wholeChunks struct {
	mu      sync.Mutex
	honored bool // an answer in this call was partial: the endpoint honors Range
	chunks  map[string]*wholeChunk
	held    int // chunks whose whole object is held
	peak    int // the most held at once
	// release gives back the bytes a hold reserved, once its chunk is done.
	release func(int64)
}

// wholeChunk is one chunk's frame groups in a BatchRestore call.
type wholeChunk struct {
	groups   int           // frame groups of the chunk not yet done
	answered chan struct{} // closed when the chunk's first GET has answered; nil until it is sent
	retried  bool          // the chunk's first GET failed and was handed on to another group
	body     []byte        // the whole object, once an answer returned it
	fetching int           // groups of the chunk whose GET is out (#2033)
	// slot is the decoded size of the chunk's largest frame, the room a
	// hold keeps for decoding one of its frames; decode is held by the group
	// decoding in it.
	slot   int64
	decode chan struct{}
	// reserved is the bytes the hold owns: body's and slot's.
	reserved int64
}

// newWholeChunks counts groups' frame groups by chunk, and the decoded size
// of each chunk's largest frame. release gives back a hold's bytes.
func newWholeChunks(groups []*frameGroup, release func(int64)) *wholeChunks {
	w := &wholeChunks{chunks: make(map[string]*wholeChunk), release: release}
	for _, g := range groups {
		c := w.chunks[g.chunk.S3Key]
		if c == nil {
			c = &wholeChunk{decode: make(chan struct{}, 1)}
			w.chunks[g.chunk.S3Key] = c
		}
		c.groups++
		c.slot = max(c.slot, g.frame.UncompressedSize)
	}
	return w
}

// slot is the decoded size of the largest frame of the chunk at key: the
// room a group whose answer may be held reserves to decode with, so the hold
// can keep it for the chunk's other groups.
func (w *wholeChunks) slot(key string) int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.chunks[key].slot
}

// inSlot waits for the decode slot of the chunk at key, which a group cutting
// its frame from the chunk's hold decodes in when it can't reserve room of its
// own, and returns a func that gives it back, and the bytes the hold reserved.
// It holds no reservation while it waits: the slot's holder decodes and writes
// its files, then lets go. When ctx ends first, it returns ctx's error.
func (w *wholeChunks) inSlot(ctx context.Context, key string) (func(), int64, error) {
	w.mu.Lock()
	c := w.chunks[key]
	w.mu.Unlock()
	select {
	case c.decode <- struct{}{}:
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	w.mu.Lock()
	reserved := c.reserved
	w.mu.Unlock()
	return func() { <-c.decode }, reserved, nil
}

// frame returns the bytes of the chunk at key that hold a frame: fetch's
// answer, partial when the endpoint honored the Range, or the whole object
// another of the chunk's groups was answered with. fetched is false for the
// latter, which sent no GET. held is true when fetch's answer became the
// chunk's hold, which then owns the bytes keep returns: those the group
// reserved for it (#2033).
func (w *wholeChunks) frame(ctx context.Context, key string, fetch func() ([]byte, bool, error),
	keep func() int64) (body []byte, partial, fetched, held bool, err error) {
	w.mu.Lock()
	c := w.chunks[key]
	// Wait while another group's GET is the chunk's first and the call
	// doesn't yet know the endpoint honors Range.
	for c.body == nil && c.answered != nil && !w.honored {
		answered := c.answered
		w.mu.Unlock()
		select {
		case <-answered:
		case <-ctx.Done():
			return nil, false, false, false, ctx.Err()
		}
		w.mu.Lock()
		if c.answered == answered && c.body == nil && !w.honored {
			break // answered, and left nothing to go on: this group sends its own
		}
	}
	if c.body != nil {
		body = c.body
		w.mu.Unlock()
		return body, false, false, false, nil
	}
	first := c.answered == nil
	if first {
		c.answered = make(chan struct{})
	}
	c.fetching++
	w.mu.Unlock()

	body, partial, err = fetch()

	w.mu.Lock()
	defer w.mu.Unlock()
	c.fetching--
	if err == nil {
		if partial {
			w.honored = true
		} else if c.body == nil && c.groups > 1 && c.fetching == 0 {
			c.body = body
			if keep != nil {
				c.reserved = keep()
			}
			held = true
			w.held++
			w.peak = max(w.peak, w.held)
		}
	}
	if first {
		close(c.answered)
		if err != nil && !c.retried {
			// The next group to ask sends the chunk's first GET again, and
			// the rest wait for it, rather than each sending one.
			//
			// #2028 review round 2: only once. Handed on each time, the GETs
			// of a chunk that an endpoint kept failing ran one at a time,
			// while the chunk's other groups held their pool slots waiting.
			// When the GET handed on fails too, c.answered stays closed, and
			// the chunk's groups send their own GETs at once.
			c.retried = true
			c.answered = nil
		}
	}
	return body, partial, true, held, err
}

// done records that one of the frame groups of the chunk at key is done, and
// lets go of the chunk after its last, giving back the bytes its hold
// reserved (#2033).
func (w *wholeChunks) done(key string) {
	w.mu.Lock()
	c := w.chunks[key]
	c.groups--
	if c.groups > 0 {
		w.mu.Unlock()
		return
	}
	var reserved int64
	if c.body != nil {
		w.held--
		reserved, c.reserved = c.reserved, 0
		c.body = nil
	}
	delete(w.chunks, key)
	w.mu.Unlock()
	if reserved > 0 && w.release != nil {
		w.release(reserved) // wakes waiters, so not under w.mu
	}
}

// frameFor returns the frame of chunk that holds all of entry, for restoring
// it by fetching and decoding only that frame instead of the whole chunk
// (#436). It returns nil when the file is not eligible for random access — a
// non-zstd chunk, a chunk with no frame index, a split-file part (which needs
// reassembly via the whole-chunk path), a duplicate, or a file no single frame
// covers — and the whole-chunk path restores it instead.
func (se *SelectiveExtractor) frameFor(entry *FileEntry, chunk *ChunkEntry) *FrameEntry {
	if chunk == nil || len(chunk.Frames) == 0 || chunkCompression(chunk.S3Key, se.manifest.CompressionType) != "zstd" {
		return nil
	}
	if entry.TotalParts > 1 {
		return nil // split part: whole-chunk path reassembles it
	}
	if entry.IsDuplicate {
		// #970: a duplicate has no offset of its own (its bytes sit at the
		// original's), so slicing at its ArchiveOffset read the wrong bytes. The
		// whole-chunk path finds the member by content instead.
		return nil
	}
	return findFrame(chunk.Frames, entry.ArchiveOffset, entry.Size)
}

// frameGroupLabel names a frame group's files in an error: the first, and how
// many more.
func frameGroupLabel(files []*FileEntry) string {
	if len(files) == 1 {
		return files[0].Path
	}
	return fmt.Sprintf("%s and %d more file(s) in its frame", files[0].Path, len(files)-1)
}

// restoreFrameGroup restores a frame group's files by fetching and decoding
// their frame once (#436, #1036), recording each success or failure in stats.
// Safe to call concurrently across distinct groups. shared is the call's
// shared chunks (#1621).
//
// It used to run once per file, so N small files sharing a frame fetched and
// decoded that frame N times: 1500 8 KiB files fetched 10.2 GB for 12 MB.
func (se *SelectiveExtractor) restoreFrameGroup(ctx context.Context, g *frameGroup, shared *wholeChunks, root *os.Root, destDir string, stats *RestoreStats) {
	fr, key := g.frame, g.chunk.S3Key
	all := int64(len(g.files))
	label := frameGroupLabel(g.files)

	// #2033 review round 2: the frame's compressed bytes and the bytes they
	// decode to are held at once, and the group read and decoded them with
	// growing buffers while it reserved nothing, so 16 groups of 32 MiB frames
	// held 1.6 GB. It now reserves both against the restore's cap before it
	// asks for them, waiting for room, and gives them back once its files are
	// written, or when it fails.
	//
	// It reserves in its fetch, the one place its GET is sent (#2028's shared
	// chunks), so it holds nothing while it waits in shared.frame for its
	// chunk's first answer.
	var reserved int64
	release := func() {
		se.releaseBuffer(reserved)
		reserved = 0
	}
	leaveSlot := func() {}
	free := func() {
		release()
		leaveSlot()
		leaveSlot = func() {}
	}
	defer free()
	fetch := func() ([]byte, bool, error) {
		reserved = fr.CompressedSize + fr.UncompressedSize
		if err := se.waitBuffer(ctx, reserved); err != nil {
			reserved = 0
			return nil, false, err
		}
		// An endpoint that ignores Range answers with the whole chunk, which
		// the group then holds instead of its frame, with room to decode the
		// chunk's largest frame, which a hold of the answer keeps for the
		// chunk's other groups (wholeChunks). Every whole answer counts so,
		// held or not: after a failed first GET, each of a chunk's groups can
		// be answered whole at once (#2028 review round 2). The group grows its
		// reservation when there is room, and otherwise gives back what it
		// holds before it waits for the whole, so it never waits holding a
		// reservation.
		//
		// #2033 review round 4 (aff52d6's Low 1): only a partial answer is the
		// frame alone. A whole answer no larger than the frame, the answer for
		// a crafted manifest's frame that claims the whole object, was taken
		// for one too, and became its chunk's hold with no slot. Within the
		// cap, the hold's reservation then bounded the recorded size of a
		// frame decoded in the slot, which the manifest sets, so the decode
		// allocated all of it at once (#1430): 512 MiB for a 64 KiB frame.
		room := func(n int64, partial bool) error {
			if partial && n <= fr.CompressedSize {
				return nil // the frame alone, which is reserved
			}
			need := n + max(fr.UncompressedSize, shared.slot(key))
			if need <= reserved {
				return nil
			}
			if se.reserveBuffer(need - reserved) {
				reserved = need
				return nil
			}
			release()
			if err := se.waitBuffer(ctx, need); err != nil {
				return err
			}
			reserved = need
			return nil
		}
		return se.downloadChunkRange(ctx, key, fr.CompressedOffset, fr.CompressedSize, room)
	}
	// A held answer takes the bytes reserved for it.
	keep := func() int64 {
		n := reserved
		reserved = 0
		return n
	}
	comp, partial, fetched, held, err := shared.frame(ctx, key, fetch, keep)
	if err != nil {
		se.noteFailure(stats, all, fmt.Errorf("%s: %w", label, err))
		return
	}
	if fetched {
		atomic.AddInt64(&stats.ChunksDownloaded, 1)
	}
	// #2033: a frame cut from its chunk's hold, this group's answer or
	// another's, holds only its decoded bytes beyond the hold's. The group
	// reserves room for them when there is some, and otherwise decodes in the
	// hold's slot.
	decodeReserved := reserved
	if !fetched || held {
		if se.reserveBuffer(fr.UncompressedSize) {
			reserved = fr.UncompressedSize
			decodeReserved = reserved
		} else {
			leave, holdReserved, err := shared.inSlot(ctx, key)
			if err != nil {
				se.noteFailure(stats, all, fmt.Errorf("%s: %w", label, err))
				return
			}
			leaveSlot, decodeReserved = leave, holdReserved
		}
	}

	// #1429: a backend that ignores the Range returns the whole object. The
	// frame is cut out of it, so its checksum is still verified and only it is
	// decoded. The checksum used to be skipped then, and the whole object
	// decoded, so a tampered frame restored from a Range-ignoring endpoint,
	// defeating #439's check of a hostile one.
	comp, err = frameBytes(comp, partial, fr)
	if err != nil {
		se.noteFailure(stats, all, fmt.Errorf("%s: %w in %q", label, err, key))
		return
	}

	// #439: when the frame carries a content checksum, verify the fetched
	// compressed bytes before decoding — the strong per-range witness that
	// catches a changed/hostile endpoint without trusting the S3 ETag.
	if fr.Checksum != "" {
		// A frame is a chunk's, and no file boundBySHA256 is read through one:
		// the view's algorithm decides here.
		if !canRecomputeChecksum(se.manifest.ChecksumAlgorithm) {
			// CSH-SEC-005: unverifiable frame witness, fail closed
			se.noteFailure(stats, all, &integrityError{fmt.Errorf("%s: frame checksum algorithm %q cannot be verified", label,
				se.manifest.ChecksumAlgorithm)})
			return
		}
		got := sha256.Sum256(comp)
		if hex.EncodeToString(got[:]) != fr.Checksum {
			se.noteFailure(stats, all, &integrityError{fmt.Errorf("%s: frame checksum mismatch in %q", label, key)})
			return
		}
	}

	// #1430: the decode is bounded by what the frame records it decodes to.
	// comp is the frame alone even when the Range was ignored (#1429).
	raw, err := decodeZstdFrameFrom(comp, fr.UncompressedSize, decodeStart(fr.UncompressedSize, decodeReserved, se.bufferLimit()))
	if err != nil {
		// #2411 review: the chunk is named, as the whole-chunk path names it.
		se.noteFailure(stats, all, fmt.Errorf("%s: frame of chunk %q: %w", label, key, err))
		return
	}
	// comp is the frame alone, so its decoded bytes start at fr.UncompressedOffset.
	decodedStart := fr.UncompressedOffset
	var whole []*FileEntry
	for _, entry := range g.files {
		n, err := se.writeFrameFile(raw, decodedStart, entry, root, destDir)
		if errors.Is(err, errNotInFrame) {
			whole = append(whole, entry)
			continue
		}
		if err != nil {
			se.noteFailure(stats, 1, err)
			continue
		}
		atomic.AddInt64(&stats.Restored, 1)
		atomic.AddInt64(&stats.Bytes, n)
	}
	free() // the frame's bytes are done with
	// #1427: a file the frame doesn't hold where the index says is restored
	// from the whole chunk, which finds its member by name.
	if len(whole) > 0 {
		se.restoreGroup(ctx, &chunkGroup{s3Key: key, files: whole}, root, destDir, stats)
	}
}

// errNotInFrame is writeFrameFile's error for a file its frame's decoded
// bytes don't hold where the frame index says (#1427).
var errNotInFrame = errors.New("not where the frame index places it")

// writeFrameFile writes entry from raw, decoded tar bytes that start at offset
// decodedStart of its chunk's tar stream, and returns the bytes written.
//
// #1427: the file's own tar header must sit right before its data in raw, and
// name the entry. The slice is placed by the frame's recorded uncompressed
// offset, which nothing checked: with the offset 512 bytes off, the header
// didn't parse, the check below was skipped, and a file with no checksum of
// its own was written with the wrong bytes. When the header is not there, or
// names another member, it returns errNotInFrame, and the caller restores the
// file from the whole chunk.
func (se *SelectiveExtractor) writeFrameFile(raw []byte, decodedStart int64, entry *FileEntry, root *os.Root, destDir string) (int64, error) {
	sliceStart := entry.ArchiveOffset - decodedStart
	if sliceStart < 0 || sliceStart+entry.Size > int64(len(raw)) {
		return 0, fmt.Errorf("%s: %w in %s (truncated or mismatched chunk)", entry.Path, errNotInFrame, entry.S3Key)
	}
	hdr, hdrOK := tarHeaderBefore(raw, sliceStart)
	if !hdrOK || hdr.Name != entry.Path {
		return 0, fmt.Errorf("%s: %w in %s (no tar header for it there)", entry.Path, errNotInFrame, entry.S3Key)
	}
	// #910: bound the slice by the tar header too. Archives written before #910
	// recorded the scan-time size for a file that changed before archiving, so the
	// manifest size can disagree with the tar entry; slicing it padded a shrunk
	// file with the next file's bytes. A size in a PAX record leaves the
	// header's own field 0; the whole chunk reads it.
	if hdr.Size == 0 && entry.Size != 0 {
		return 0, fmt.Errorf("%s: %w in %s (its size is not in its tar header)", entry.Path, errNotInFrame, entry.S3Key)
	}
	if hdr.Size != entry.Size {
		// #2646 review, fourth round: the frame was read in full, so its
		// header is the chunk's own (integrityError), as checkMemberSize's.
		return 0, &integrityError{fmt.Errorf("%s in chunk %q: the archive holds %d bytes but the manifest records %d "+
			"(the file changed while it was being uploaded)", entry.Path, entry.S3Key, hdr.Size, entry.Size)}
	}
	// #974: the same header carries the archived mode.
	hdrMode := hdr.Mode
	content := raw[sliceStart : sliceStart+entry.Size]

	// #270: mirror the whole-chunk path — never write bytes that fail the
	// recorded checksum. No algorithm pre-gate: checksumMismatch fails closed on
	// an unverifiable algorithm (CSH-SEC-005).
	if se.checksumMismatch(entry, content) {
		return 0, &integrityError{fmt.Errorf("checksum mismatch for %s in chunk %q: stored data does not match manifest",
			entry.Path, entry.S3Key)}
	}

	outPath, err := se.restorePath(destDir, entry.Path)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", entry.Path, err)
	}
	rel, err := destRelPath(destDir, outPath)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", entry.Path, err)
	}
	if err := prepareParents(root, rel); err != nil {
		return 0, fmt.Errorf("%s: %w", entry.Path, err)
	}
	a, err := createAtomic(root, rel, restoreMode(root, rel, hdrMode, hdrOK))
	if err == nil {
		err = se.restoring(a).writeAll(content)
	}
	if err != nil {
		return 0, fmt.Errorf("%s: %w", entry.Path, err)
	}
	restoreModTime(root, rel, entry.ModTime)
	return int64(len(content)), nil
}

// tarHeaderSizeBefore parses the tar header block that ends at dataStart in raw
// and returns the entry's size. ok is false when there is no valid header there
// (it lies in an earlier frame, or the size is carried in a PAX record, in which
// case the header's own size field is zero).
func tarHeaderSizeBefore(raw []byte, dataStart int64) (int64, bool) {
	hdr, ok := tarHeaderBefore(raw, dataStart)
	if !ok || hdr.Size == 0 {
		return 0, false
	}
	return hdr.Size, true
}

// tarHeaderBefore parses the tar header block that ends at dataStart in raw. ok
// is false when there is no valid header there, e.g. because it lies in an
// earlier frame.
func tarHeaderBefore(raw []byte, dataStart int64) (*tar.Header, bool) {
	const block = 512
	if dataStart < block || dataStart > int64(len(raw)) {
		return nil, false
	}
	hdr, err := tar.NewReader(bytes.NewReader(raw[dataStart-block : dataStart])).Next()
	if err != nil {
		return nil, false
	}
	return hdr, true
}

// frameDecodeSlack is how far past its recorded size a frame's decode may run
// before it is stopped (#1430): enough to report what a frame a little too
// long decodes to, and far too little to exhaust memory.
const frameDecodeSlack = 128 << 10

// frameDecodeFloor is the least a frame's decode is bounded at (#1430). The
// bound also caps the window a frame may declare, and the encoder CargoShip
// writes with declares up to 8 MiB (4 MiB at its fastest level) whatever the
// frame holds, so a frame of a few KB written by a streaming encoder declares
// an 8 MiB window. Bounded at its own size, such a frame wouldn't decode.
const frameDecodeFloor = 8 << 20

// decodeZstdFrame decompresses a single self-contained zstd frame (#436),
// which must decode to exactly size bytes, its recorded UncompressedSize.
//
// #1430: the decode used DecodeAll's default 64 GiB cap and nothing tied to
// the frame, so a frame of a few KB recorded as 2,048 bytes decoded to the
// 256 MiB it held, in memory, and the restore still succeeded. It is now
// bounded by size plus frameDecodeSlack (at least frameDecodeFloor), and a
// frame that decodes to any other length than size is refused.
func decodeZstdFrame(compressed []byte, size int64) ([]byte, error) {
	return decodeZstdFrameFrom(compressed, size, min(size, maxBufferedObject))
}

// decodeZstdFrameFrom is decodeZstdFrame into a buffer that starts with room
// for start bytes, at most size (decodeStart). #2033 review round 2: DecodeAll,
// for a frame that doesn't declare its size, as the archiver's streamed frames
// don't, grew its buffer as it decoded. A buffer started at the recorded size
// is the one buffer the frame needs. decodeZstdFrame starts at most at
// maxBufferedObject, so a recorded size nothing else bounds isn't allocated
// before the decode has checked it.
func decodeZstdFrameFrom(compressed []byte, size, start int64) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("decode zstd frame: the frame index records %d uncompressed bytes", size)
	}
	bound := max(uint64(size)+frameDecodeSlack, frameDecodeFloor)
	dec, err := zstdlimit.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(bound)) // #2303
	if err != nil {
		return nil, fmt.Errorf("zstd decoder: %w", err)
	}
	defer dec.Close()
	// The slack is the 32 bytes the decoder may write past the end of what it
	// decodes.
	raw, err := dec.DecodeAll(compressed, make([]byte, 0, min(start, size)+32))
	if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		return nil, fmt.Errorf("decode zstd frame: it decodes to more than the %d bytes the frame index records", size)
	}
	if err != nil {
		return nil, fmt.Errorf("decode zstd frame: %w", err)
	}
	if int64(len(raw)) != size {
		return nil, fmt.Errorf("decode zstd frame: it decodes to %d bytes, but the frame index records %d", len(raw), size)
	}
	return raw, nil
}

// duplicateHash returns the SHA-256 content hash a --enable-dedup duplicate
// was recorded with, or "" for a file that is not a duplicate.
func duplicateHash(f *FileEntry) string {
	if !f.IsDuplicate {
		return ""
	}
	if f.DuplicateOfHash != "" {
		return f.DuplicateOfHash
	}
	return f.Checksum
}

// extractFromChunk decodes the chunk object read from r (a compressed or plain
// tar archive stored at s3Key) and writes the requested files to destDir.
// Returns the count of files written and total bytes written.
//
// #1034: every member streams from the decoder to its temporary file, hashed on
// the way, and is committed only once it has passed verification. Neither the
// chunk nor any file in it is held in memory, so restoring a large file needs
// no more memory than restoring a small one.
//
// A --enable-dedup duplicate has no tar member: its bytes are the original's,
// stored under the original's name. The manifest records the duplicate's
// content hash and the original's chunk, but not which member is the original,
// and since #548 the original usually carries no checksum of its own. So a
// duplicate is matched by content: every member of the duplicate's size is
// hashed, and one whose SHA-256 equals the duplicate's hash is written to the
// duplicate's path. Matching on the duplicate's own path never found it (#970).
//
// #2105 item 4: a file refused as it is published (aliasedWriteError) fails
// alone, and the chunk's other files are written; the error is then
// writeRefusals, which noteGroupFailure counts file by file.
//
// #3165: so does a file whose member doesn't match the manifest, in its
// checksum, or, where something proves each of the walk's files (wanted), in
// its type or its size (memberMismatch). The walk reads that member in full,
// or skips it unread by its header, and goes on. It stops where the stream
// breaks, as a header that claims more than the stream holds (#985) breaks
// it at the next member, and at a member of the wrong type or size where a
// file nothing proves could be restored with another's bytes past it (the
// #3179 review, round 3). Each file it hadn't restored then fails with what
// stopped it (writeRefusals.left), those after that point and those held for
// the chunk's checksum before it, in one entry that names a few of them
// (leftUnrestored). A file refused for its path before its member is read
// fails alone (failsAlone, round 1), a duplicate too (round 2), and a walk's
// files that fail alone take a few entries of RestoreStats.Errors, and one
// more for the rest (noteGroupFailure).
func (se *SelectiveExtractor) extractFromChunk(r io.Reader, s3Key string, files []*FileEntry, root *os.Root, destDir string) (int, int64, error) {
	ws := walkState{failing: se.failing}
	restored, written, err := se.extractChunk(r, s3Key, files, root, destDir, &ws)
	left := ws.left(files)
	if err == nil && len(left) > 0 {
		// #905: a clean end of archive is not success if requested entries
		// never appeared. A truncated or mismatched chunk (an empty object, a
		// chunk rebound by resume, a manifest written for a failed upload)
		// used to return nil here, so restore exited 0 with the files silently
		// absent. A duplicate whose content no member holds is missing the
		// same way (#970). The error names them.
		err, left = missingEntriesError(left, s3Key), nil
	}
	if len(ws.failed) > 0 || len(left) > 0 {
		err = &writeRefusals{refused: ws.failed, rest: err, left: left, walked: s3Key, files: ws.failedFiles}
	}
	return restored, written, err
}

// walkState is what a walk of a chunk (extractChunk) did with its files
// other than restore them: those it failed alone, each with its own reason
// (#2105 item 4, #3165), and which files it is done with, restored or
// failed, so that each it isn't done with when it stops is named (left).
type walkState struct {
	failed      []error
	failedFiles []*FileEntry // the file each of failed is of
	done        map[*FileEntry]bool
	failing     func() // SelectiveExtractor.failing
}

// fail fails f alone, with err.
func (ws *walkState) fail(f *FileEntry, err error) {
	ws.failed = append(ws.failed, err)
	ws.failedFiles = append(ws.failedFiles, f)
	ws.finish(f)
	if ws.failing != nil {
		ws.failing()
	}
}

// finish notes that the walk is done with f.
func (ws *walkState) finish(f *FileEntry) {
	if ws.done == nil {
		ws.done = make(map[*FileEntry]bool)
	}
	ws.done[f] = true
}

// left returns those of files the walk isn't done with, in their order.
func (ws *walkState) left(files []*FileEntry) []*FileEntry {
	var left []*FileEntry
	for _, f := range files {
		if !ws.done[f] {
			left = append(left, f)
		}
	}
	return left
}

// memberMismatch is a walked member that doesn't match its file's manifest
// entry, in its size (checkMemberSize) or its checksum: an integrity error
// found before any of the member is read, or with all of it read, so the
// walk goes on and only that file fails (#3165).
type memberMismatch struct{ error }

// Unwrap returns the integrity error.
func (e *memberMismatch) Unwrap() error { return e.error }

// failsAlone is whether err, a walked member's failure, fails only its file:
// a refusal as it is written (#2105 item 4), or a member that doesn't match
// the manifest (#3165). Any other stops the walk.
//
// The #3179 review, round 1, 2: so does a refusal of the file for what is at
// its path (errRefusingToRestore), made before its member is read: the tar
// reader skips the member, and the stream goes on. It stopped the walk.
func failsAlone(err error) bool {
	var mismatch *memberMismatch
	return isWriteRefusal(err) || errors.As(err, &mismatch) || errors.Is(err, errRefusingToRestore)
}

// refusedUnread is whether err, the failure of a file before or as its
// member is read (prepareRestore, streamMember), left the member unread: a
// refusal for its path, or as it is written. A duplicate's such refusal
// leaves the bytes it was to be written from, for the next duplicate (the
// #3179 review, round 2, B).
func refusedUnread(err error) bool {
	return isWriteRefusal(err) || errors.Is(err, errRefusingToRestore)
}

// wanted returns the file the walk wants of the member hdr, if any. With
// verification on, a file whose member doesn't have the shape the manifest
// records, its type or its size (checkMember), is no longer wanted: the tar
// reader skips the member by its header, which may be the corrupt part.
//
// The #3179 review, round 3: what then depends on allProved, whether
// something proves each file of the chunk the walk reads a member for, its
// own checksum or the chunk's proof (#978). Where it does, the file fails
// alone, and the walk goes on: a skip that desynced the stream can only make
// a file past it fail its proof, loudly, and never be restored with another's
// bytes. Where it doesn't, the mismatch is returned, and stops the walk, as
// before #3165. Rounds 1 and 2 failed alone each unproved file past such a
// member, which took checking every member of the chunk, asked for or not,
// against its file: one of a split file, or of a path the chunk holds twice,
// was judged against the wrong entry. A member not asked for is checked by
// nothing, as before #3165.
func (se *SelectiveExtractor) wanted(want map[string]*FileEntry, hdr *tar.Header, s3Key string, ws *walkState,
	allProved bool) (*FileEntry, bool, error) {
	entry, ok := want[hdr.Name]
	if !ok || !se.verify {
		return entry, ok, nil
	}
	if err := checkMember(hdr, entry, s3Key); err != nil {
		if !allProved {
			return nil, false, err
		}
		ws.fail(entry, err)
		delete(want, hdr.Name)
		return nil, false, nil
	}
	return entry, true, nil
}

// walkProof returns r, teed into the proof the walk of files from the chunk
// at s3Key must pass (restoreProof), if it must pass one, with that proof,
// and whether something proves each of files (allProved).
func (se *SelectiveExtractor) walkProof(r io.Reader, s3Key string, files []*FileEntry) (io.Reader, *chunkProof, bool) {
	proof := se.restoreProof(s3Key, files)
	if proof != nil {
		r = io.TeeReader(r, proof)
	}
	return r, proof, se.allProved(files, proof)
}

// allProved is whether something proves each of files, a walk's, by the
// time the walk is done: a duplicate its content hash (#970), a file with a
// checksum that, and any other the chunk's proof, which a walk has when
// proof is set (restoreProof). Only with verification on.
func (se *SelectiveExtractor) allProved(files []*FileEntry, proof *chunkProof) bool {
	if !se.verify {
		return false
	}
	return proof != nil || !needsChunkProof(files)
}

// needsChunkProof is whether any of files has nothing but its chunk's proof
// to check it: no checksum of its own, and not a duplicate.
func needsChunkProof(files []*FileEntry) bool {
	for _, f := range files {
		if f.Checksum == "" && duplicateHash(f) == "" {
			return true
		}
	}
	return false
}

// extractChunk is extractFromChunk, adding to ws each file it fails alone,
// and noting each it restores.
func (se *SelectiveExtractor) extractChunk(r io.Reader, s3Key string, files []*FileEntry, root *os.Root, destDir string,
	ws *walkState) (_ int, _ int64, err error) {
	want := make(map[string]*FileEntry, len(files))
	dups := make(map[string][]*FileEntry) // content hash -> duplicates to write from it
	dupSizes := make(map[int64]bool)
	for _, f := range files {
		if h := duplicateHash(f); h != "" {
			dups[h] = append(dups[h], f)
			dupSizes[f.Size] = true
			continue
		}
		want[f.Path] = f
	}

	// #978: a file with no checksum of its own is checked by its chunk instead:
	// the whole-object checksum, or a framed chunk's frame checksums (#1167).
	// Such files are written and held, and published only once every byte of
	// the object has gone through the proof and it holds.
	r, proof, allProved := se.walkProof(r, s3Key, files)
	var held []heldFile
	defer func() {
		for _, h := range held {
			err = withLeft(err, h.f.abort()) // #2533: published, it left nothing
		}
	}()

	var tarReader *tar.Reader
	stopDecoder := func() {}

	// #452: decode by the chunk's KEY EXTENSION, not the manifest's top-level
	// compression_type. A mixed-compressibility upload holds both .tar.zst and
	// plain .tar chunks under a single "zstd" compression_type, so decoding by
	// that field wraps a zstd reader around a plain tar and restores nothing.
	var decoded io.Reader
	switch chunkCompression(s3Key, se.manifest.CompressionType) {
	case "zstd":
		dec, err := zstdlimit.NewReader(r) // #2303: bounded to the window CargoShip writes
		if err != nil {
			return 0, 0, fmt.Errorf("zstd decoder for chunk %q: %w", s3Key, err)
		}
		defer dec.Close()
		stopDecoder = dec.Close // it reads ahead; stop it before draining r
		decoded = dec
	case "gzip":
		gz, err := gzip.NewReader(r)
		if err != nil {
			return 0, 0, fmt.Errorf("gzip reader for chunk %q: %w", s3Key, err)
		}
		defer func() { _ = gz.Close() }()
		decoded = gz
	default: // "none" — a plain .tar chunk
		decoded = r
	}
	// #2701: the decode is bounded by what the chunk's entry records it holds,
	// under verification: --no-verify restores the stored bytes as they are.
	// The proof's drain below reads r, the stored bytes, not decoded.
	if se.verify {
		decoded = decodeBounded(decoded, se.bounds.of(se.manifest, s3Key))
	}
	tarReader = tar.NewReader(decoded)
	if se.failing != nil {
		defer func() {
			if err != nil {
				se.failing()
			}
		}()
	}

	var restored int
	var totalBytes int64

	for {
		hdr, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			// #2366: with the chunk's key. A chunk that doesn't decode said
			// only "tar read: window size exceeded", naming no chunk.
			return restored, totalBytes, fmt.Errorf("tar read of chunk %q: %w", s3Key, err)
		}
		entry, ok, err := se.wanted(want, hdr, s3Key, ws, allProved)
		if err != nil {
			return restored, totalBytes, err
		}
		dupCandidate := len(dups) > 0 && dupSizes[hdr.Size] && hdr.Typeflag == tar.TypeReg
		if !ok && !dupCandidate {
			continue
		}
		if dupCandidate {
			hold := proof != nil && entry != nil && entry.Checksum == ""
			n, w, h, err := se.writeMemberAndDuplicates(tarReader, s3Key, hdr, entry, dups, root, destDir, hold, ws)
			restored += n
			totalBytes += w
			if h != nil {
				held = append(held, *h)
			}
			if err != nil {
				return restored, totalBytes, err
			}
			if entry != nil {
				delete(want, hdr.Name)
			}
			continue
		}
		// #282/#341: the same escape-safe, structure-preserving, symlink-refusing
		// layout as the direct path.
		rel, err := se.prepareRestore(root, destDir, entry)
		hold := proof != nil && entry.Checksum == ""
		var written int64
		var f *atomicFile
		if err == nil {
			written, _, f, err = se.streamMember(tarReader, s3Key, hdr, entry, root, rel, hold)
		}
		if failsAlone(err) {
			// #2105 item 4, #3165: the member is read in full, or skipped
			// unread, so the stream goes on.
			ws.fail(entry, err)
			delete(want, hdr.Name)
			continue
		}
		if err != nil {
			return restored, totalBytes, err
		}
		delete(want, hdr.Name)
		if f != nil {
			held = append(held, heldFile{f: f, entry: entry, n: written})
			continue
		}
		restoreModTime(root, rel, entry.ModTime)
		ws.finish(entry)
		restored++
		totalBytes += written
	}

	if proof != nil {
		// Prove the rest of the object too: the tar walk ends at the archive's
		// end marker, and a decoder may stop short of the end of the stream.
		stopDecoder()
		if _, err := io.Copy(io.Discard, r); err != nil { // nosemgrep: go.lang.security.decompression_bomb.potential-dos-via-decompression-bomb -- r is the stored object, not decoded bytes, bounded by its read limit (openChunkStream, CSH-SEC-003)
			return restored, totalBytes, fmt.Errorf("read %q: %w", s3Key, err)
		}
		if !proof.proven() {
			return restored, totalBytes, &integrityError{fmt.Errorf("chunk checksum mismatch in %q: the stored chunk does not "+
				"match the manifest, so its %d file(s) with no checksum of their own were not restored", s3Key, len(held))}
		}
		for len(held) > 0 {
			h := held[0]
			held = held[1:]
			if err := h.f.publish(); err != nil {
				if isWriteRefusal(err) {
					ws.fail(h.entry, err) // #2105 item 4
					continue
				}
				return restored, totalBytes, err
			}
			restoreModTime(root, h.f.rel, h.entry.ModTime)
			ws.finish(h.entry)
			restored++
			totalBytes += h.n
		}
	}

	return restored, totalBytes, nil // a file it didn't find is missing (extractFromChunk)
}

// heldFile is a restored file written in full but not yet published, waiting
// on its chunk's checksum (#978).
type heldFile struct {
	f     *atomicFile
	entry *FileEntry
	n     int64 // bytes written
}

// restoreProof returns the proof the chunk at s3Key must pass when a restore of
// files has to check it, else nil (#978). It has to when verification is on
// and some file has nothing else to check it: no checksum of its own, and not
// a duplicate (which is matched by its content hash). The proof is deep
// verify's (chunkProofFor): the chunk's whole-object SHA-256, which every
// unframed chunk written since #271 records, or, for a framed chunk, which
// records none (#522), the checksums of all its frames (#1167). A file in a
// framed chunk that spans frames is restored from the whole chunk, and was
// written unchecked. A chunk that records neither has nothing to check against.
func (se *SelectiveExtractor) restoreProof(s3Key string, files []*FileEntry) *chunkProof {
	if !se.verify || se.manifest.ChecksumAlgorithm != ChecksumAlgorithmSHA256 {
		return nil
	}
	if !needsChunkProof(files) {
		return nil
	}
	for i := range se.manifest.Chunks {
		if c := &se.manifest.Chunks[i]; c.S3Key == s3Key {
			if p := chunkProofFor(c, true); p.canProve() {
				return p
			}
			return nil
		}
	}
	return nil
}

// prepareRestore returns entry's restore path relative to root, with its
// parent directories in place.
func (se *SelectiveExtractor) prepareRestore(root *os.Root, destDir string, entry *FileEntry) (string, error) {
	outPath, err := se.restorePath(destDir, entry.Path)
	if err != nil {
		return "", err
	}
	rel, err := destRelPath(destDir, outPath)
	if err != nil {
		return "", err
	}
	if err := prepareParents(root, rel); err != nil {
		return "", err
	}
	return rel, nil
}

// streamMember writes the tar member hdr, read from tr, to rel as entry's
// content, and returns the bytes written and their SHA-256. The bytes stream
// through the hasher into a temporary file, which is committed only when the
// member is whole and, with verification on, matches entry's checksum
// (#270, #1034); otherwise it is removed and the destination is untouched.
// With hold, the file is finished but not published: it is returned for the
// caller to publish or abort (#978).
//
// #985: with verification on, the header's size must agree with the
// manifest's before anything is read. --no-verify restores the archived bytes
// as they are. #1434: that holds for a file with no checksum of its own too,
// as on the frame path. It used to be skipped for one, so in a chunk with no
// checksum either, where nothing proves the bytes, a header could stream any
// number of them to disk.
func (se *SelectiveExtractor) streamMember(tr io.Reader, s3Key string, hdr *tar.Header, entry *FileEntry, root *os.Root, rel string,
	hold bool) (int64, []byte, *atomicFile, error) {
	if se.verify {
		if err := checkMemberSize(hdr, entry, s3Key); err != nil {
			return 0, nil, nil, err
		}
	}
	f, err := createAtomic(root, rel, restoreMode(root, rel, hdr.Mode, true))
	if err != nil {
		return 0, nil, nil, err
	}
	se.restoring(f)
	h := sha256.New()
	// #337: CopyN, not Copy. A tar entry cut short mid-stream is
	// indistinguishable from EOF to io.Copy, which returns nil having written a
	// short file — so a truncated archive restored as a silently-incomplete file
	// with a success exit code. CopyN is bounded by the declared size and
	// returns io.EOF when the entry ends early.
	//
	// Archives written before #270 carry no per-file checksum, and v0.14.0 /
	// v0.15.0, which carry the #275 truncation bug, are exactly those: for them
	// the length is the only check.
	written, err := io.CopyN(io.MultiWriter(f, h), tr, hdr.Size) // nosemgrep: go.lang.security.decompression_bomb.potential-dos-via-decompression-bomb -- bounded by the header's size, checked against the manifest's when verifying; streamed to disk, never buffered
	if err != nil {
		// Discard the partial copy. An absent file is a correct, loud outcome; a
		// short one that looks complete is not. A file that already existed at
		// this path is left untouched (#907).
		left := f.abort()
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return 0, nil, nil, withLeft(fmt.Errorf("truncated archive: %s declares %d bytes but the stored chunk %q "+
				"ended after %d", entry.Path, hdr.Size, s3Key, written), left)
		}
		return 0, nil, nil, withLeft(fmt.Errorf("read %s from chunk %q: %w", entry.Path, s3Key, err), left) // #2366
	}
	sum := h.Sum(nil)
	// No algorithm pre-gate: digestMismatch fails closed on an algorithm it
	// cannot recompute (CSH-SEC-005) rather than writing unchecked bytes.
	if se.digestMismatch(entry, sum) {
		return 0, nil, nil, withLeft(&memberMismatch{&integrityError{fmt.Errorf("checksum mismatch for %s in chunk %q: "+
			"stored data does not match manifest", entry.Path, s3Key)}}, f.abort())
	}
	if hold {
		if err := f.finish(); err != nil {
			return 0, nil, nil, err
		}
		return written, sum, f, nil
	}
	if err := f.commit(); err != nil { // #907: the Close error was discarded here
		return 0, nil, nil, err
	}
	return written, sum, nil, nil
}

// writeMemberAndDuplicates reads one tar member whose size matches a pending
// duplicate, writes it to entry's path when the member was itself requested
// (entry may be nil), and writes it to every pending duplicate whose content
// hash it matches, removing those from dups (#970).
//
// #1034: the member streams to a temporary file, hashed on the way, rather than
// into memory: entry's own file when it was requested, else a scratch file at
// the top of the destination that becomes the first matching duplicate or is
// removed. Each further match is copied from the first file written.
//
// With hold, entry's own file is finished but not published, and returned for
// the caller to publish or abort (#978); duplicates are checked by their
// content hash, so their copies are published at once.
//
// #2105 review, L1: a file the write-time check refuses (aliasedWriteError),
// entry's own or a duplicate's, fails alone, added to ws, and the others are
// written. Its bytes stay where the others are copied from: a refused entry's
// temporary file until the call ends, or the scratch file, which becomes the
// next duplicate instead. #3165: so does a file whose checksum the member
// doesn't match, entry's (memberMismatch) or a duplicate's. The member is read
// in full by then, so the walk goes on.
//
// The #3179 review, round 1, 2: the duplicates of an entry whose member
// failed its checksum are of the content it records, so each fails alone
// with it, named (failDuplicatesOf). They were left unmatched, and then said
// to be missing from the chunk. An entry refused before its member is read
// (refusedUnread) fails alone, and the member is spooled for the duplicates,
// as for no entry: its bytes may be fine. Round 2, B: so does a duplicate
// refused for its path (prepareRestore, copyContained, commitAs), which
// stopped the walk, and the next is written from the same bytes.
func (se *SelectiveExtractor) writeMemberAndDuplicates(tr io.Reader, s3Key string, hdr *tar.Header, entry *FileEntry,
	dups map[string][]*FileEntry, root *os.Root, destDir string, hold bool, ws *walkState) (_ int, _ int64, _ *heldFile,
	err error) {
	var o original
	if entry != nil {
		if o, err = se.writeOriginal(tr, s3Key, hdr, entry, root, destDir, hold, ws); err != nil {
			return 0, 0, nil, err
		}
		if o.mismatch != nil {
			failDuplicatesOf(entry, o.mismatch, dups, ws)
			return 0, 0, nil, nil
		}
		if o.release != nil {
			defer o.release() // once the duplicates are copied from it
		}
	}
	restored, written, kept := o.restored, o.written, o.kept
	src, sum := o.src, o.sum // a written copy of the member, once one exists, and its SHA-256
	var scratch *atomicFile
	if src == "" { // no entry, or one refused before its member was read
		var serr error
		if scratch, sum, serr = spoolMember(tr, s3Key, hdr, root); serr != nil {
			return restored, written, kept, serr
		}
		se.restoring(scratch)
		// Whatever happens below, the scratch file does not outlive this call,
		// or the call says it is left (#2533, scratchLeft).
		defer func() {
			if scratch != nil {
				err = se.scratchLeft(err, scratch.abort())
			}
		}()
	}

	hash := hex.EncodeToString(sum)
	for _, d := range dups[hash] {
		// The content hash just matched, so this only fails for a duplicate whose
		// recorded checksum disagrees with its own content hash.
		if se.digestMismatch(d, sum) {
			ws.fail(d, &integrityError{fmt.Errorf("checksum mismatch for %s in chunk %q: stored data does not match "+
				"manifest", d.Path, s3Key)})
			continue
		}
		rel, err := se.prepareRestore(root, destDir, d)
		if err == nil {
			if scratch != nil {
				if err = scratch.commitAs(rel, duplicateMode(root, rel, hdr, d)); !refusedUnread(err) {
					scratch = nil // committed, or removed
				}
			} else {
				err = se.copyContained(root, src, rel, duplicateMode(root, rel, hdr, d))
			}
		}
		if refusedUnread(err) {
			// The #3179 review, round 2, B: refused for its path, as it is
			// refused as it is written, it fails alone, and the next is
			// written from the same bytes.
			ws.fail(d, err)
			continue
		}
		if err != nil {
			return restored, written, kept, err
		}
		restoreModTime(root, rel, d.ModTime)
		ws.finish(d)
		if src == "" {
			src = rel
		}
		restored++
		written += hdr.Size
	}
	delete(dups, hash)
	return restored, written, kept, nil
}

// duplicateMode is the mode d, a duplicate of the member hdr, is restored to
// rel with. #1431: the header is the original's, so its mode is the
// original's. A duplicate that records a mode of its own gets that one; one
// recorded before #1431 records none, and gets the original's.
func duplicateMode(root *os.Root, rel string, hdr *tar.Header, d *FileEntry) os.FileMode {
	mode := hdr.Mode
	if m, ok := d.RecordedMode(); ok {
		mode = int64(m)
	}
	return restoreMode(root, rel, mode, true)
}

// original is what writeOriginal did with the file a member is of, which
// duplicates are matched with (writeMemberAndDuplicates).
type original struct {
	src      string    // a written copy of the member; "" when it isn't read
	sum      []byte    // its SHA-256
	kept     *heldFile // the file, held for the chunk's proof (#978)
	restored int       // 1 when the file is restored
	written  int64     // its bytes, when it is
	// mismatch is the file's failure, alone, when the member, read in full,
	// doesn't match its checksum (memberMismatch).
	mismatch error
	// release, when not nil, removes the copy at src, a file refused as it
	// was published, once the duplicates are copied from it, and says in its
	// refusal what that left (#2533).
	release func()
}

// writeOriginal writes the member hdr, read from tr, to entry's path in root,
// under destDir, held for the chunk's proof with hold, or published, and
// returns what it did (original). A refusal of the file fails it alone, in
// ws: one before the member is read leaves src "", for the caller to spool
// the member (the #3179 review, round 1, 2), and one as it is published
// leaves the copy at src, for the duplicates (#2105 review, L1).
func (se *SelectiveExtractor) writeOriginal(tr io.Reader, s3Key string, hdr *tar.Header, entry *FileEntry,
	root *os.Root, destDir string, hold bool, ws *walkState) (original, error) {
	rel, err := se.prepareRestore(root, destDir, entry)
	var n int64
	var sum []byte
	var f *atomicFile
	if err == nil {
		// Finished, not yet published, so that its bytes outlast a refusal.
		n, sum, f, err = se.streamMember(tr, s3Key, hdr, entry, root, rel, true)
	}
	switch {
	case refusedUnread(err):
		ws.fail(entry, err)
		return original{}, nil
	case failsAlone(err):
		ws.fail(entry, err)
		return original{mismatch: err}, nil
	case err != nil:
		return original{}, err
	}
	o := original{src: f.tmp, sum: sum}
	if hold {
		o.kept = &heldFile{f: f, entry: entry, n: n}
		return o, nil
	}
	switch err := f.tryPublish(); {
	case isWriteRefusal(err):
		ws.fail(entry, err)
		at := len(ws.failed) - 1
		o.release = func() { ws.failed[at] = withLeft(ws.failed[at], f.abort()) } // #2533: its refusal says what it left
		return o, nil
	case err != nil:
		return original{}, err
	}
	restoreModTime(root, rel, entry.ModTime)
	ws.finish(entry)
	o.src, o.restored, o.written = rel, 1, n
	return o, nil
}

// failDuplicatesOf fails alone, in ws, each duplicate in dups of the content
// entry records, whose member didn't match it (cause): a duplicate is of that
// content too, so it fails with it, named (the #3179 review, round 1, 2).
func failDuplicatesOf(entry *FileEntry, cause error, dups map[string][]*FileEntry, ws *walkState) {
	for _, d := range dups[entry.Checksum] {
		ws.fail(d, fmt.Errorf("%s: same content as %s, which failed: %w", d.Path, entry.Path, cause))
	}
	delete(dups, entry.Checksum)
}

// scratchLeft is err, writeMemberAndDuplicates's failure, with left, what
// discarding its scratch file (spoolMember) left there, said in it. When the
// call didn't fail, left is said on the restore's warnings instead, and the
// call still doesn't: no file's failure is about the scratch file, and as the
// chunk's error, it would end the chunk before its other files were written,
// and be said of each of them (#2552 review, F1).
func (se *SelectiveExtractor) scratchLeft(err, left error) error {
	var l *tempLeft
	if err != nil || !errors.As(left, &l) {
		return withLeft(err, left)
	}
	_, _ = fmt.Fprintf(se.warnings(), "⚠️  Couldn't remove %q, a temporary file holding a chunk member the restore "+
		"read to match a duplicate, so it is left there (%v): %s\n", l.path, l.why, deleteLeftOnce)
	return nil
}

// spoolMember streams the tar member hdr of the chunk at s3Key from tr to an
// uncommitted scratch file at the top of root, returning it with the member's
// SHA-256.
func spoolMember(tr io.Reader, s3Key string, hdr *tar.Header, root *os.Root) (*atomicFile, []byte, error) {
	a, err := createAtomic(root, restoreTempPrefix+"member", 0)
	if err != nil {
		return nil, nil, err
	}
	h := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(a, h), tr, hdr.Size); err != nil {
		return nil, nil, withLeft(fmt.Errorf("read %s from chunk %q: %w", hdr.Name, s3Key, err), a.abort())
	}
	return a, h.Sum(nil), nil
}

// copyContained writes a copy of the file at src to rel with mode's permission
// bits, atomically, both inside root, with the checks of a file of se's
// restore (restoring).
func (se *SelectiveExtractor) copyContained(root *os.Root, src, rel string, mode os.FileMode) error {
	in, err := openRestored(root, src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	a, err := createAtomic(root, rel, mode)
	if err != nil {
		return err
	}
	se.restoring(a)
	if _, err := io.Copy(a, in); err != nil {
		return withLeft(fmt.Errorf("write %s: %w", rel, err), a.abort())
	}
	return a.commit()
}

// openRestored opens src, a file this restore wrote, for reading. Its archived
// mode may deny its owner read (0000 or 0200, #1342), so a duplicate copied
// from it would fail for a restorer who isn't root. Then the owner read bit is
// added just long enough to open it: the open descriptor stays readable once
// the mode is put back.
func openRestored(root *os.Root, src string) (*os.File, error) {
	in, err := root.Open(src)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return in, err
	}
	fi, serr := root.Lstat(src)
	if serr != nil || !fi.Mode().IsRegular() {
		return nil, err
	}
	perm := fi.Mode().Perm()
	if cerr := root.Chmod(src, perm|0o400); cerr != nil {
		return nil, err
	}
	in, err = root.Open(src)
	if cerr := root.Chmod(src, perm); cerr != nil && err == nil {
		_ = in.Close()
		return nil, fmt.Errorf("restore the mode of %s: %w", src, cerr)
	}
	return in, err
}

// checkMember is checkMemberSize, for a member that is a regular file, as
// the manifest records each: one of another type is a member that doesn't
// match the manifest (memberMismatch) too. The #3179 review, round 3,
// finding 4: a wanted member of a type with no data, such as a directory's,
// was read for the size its header claims, which the tar reader gives none
// of, and failed as a truncated archive, a read error, which stopped the
// walk.
func checkMember(hdr *tar.Header, entry *FileEntry, s3Key string) error {
	if hdr.Typeflag != tar.TypeReg {
		return &memberMismatch{&integrityError{fmt.Errorf("%s in chunk %q: its member is of tar type %q, not a regular "+
			"file, as the manifest records it (the chunk is corrupt)", entry.Path, s3Key, string(rune(hdr.Typeflag)))}}
	}
	return checkMemberSize(hdr, entry, s3Key)
}

// checkMemberSize rejects a tar member whose header declares a size other than
// the one the manifest records for entry. It runs before a member is buffered:
// the header is read from the chunk, so a corrupt or crafted one could claim any
// size, and a buffer allocated from it panicked or exhausted memory (#985).
//
// A mismatch is also how a file that changed while it was being uploaded shows
// up in an archive written before #910; the frame path refuses those the same
// way. --no-verify restores the archived bytes as they are, without buffering.
func checkMemberSize(hdr *tar.Header, entry *FileEntry, s3Key string) error {
	if detail := memberSizeMismatch(hdr.Size, entry); detail != "" {
		return &memberMismatch{&integrityError{fmt.Errorf("%s in chunk %q: %s", entry.Path, s3Key, detail)}}
	}
	return nil
}

// memberSizeMismatch says how a tar member of size bytes disagrees with the
// size the manifest records for entry's member (recordedMemberSize), or returns
// "" when they agree. Restore (checkMemberSize) and deep verify (#1040) judge a
// member by this one rule (#1163).
func memberSizeMismatch(size int64, entry *FileEntry) string {
	want := recordedMemberSize(entry)
	if size == want {
		return ""
	}
	return fmt.Sprintf("the archive holds %d bytes but the manifest records %d "+
		"(the file changed while it was being uploaded, or the chunk is corrupt)", size, want)
}

// recordedMemberSize is the size of the tar member the manifest says holds f:
// its Length for a part of a split file, else its Size.
func recordedMemberSize(f *FileEntry) int64 {
	if f.TotalParts > 1 && f.Length > 0 {
		return f.Length
	}
	return f.Size
}

// missingEntriesError reports requested entries that a chunk did not contain,
// naming a few so the failure is actionable.
func missingEntriesError(missing []*FileEntry, s3Key string) error {
	names := make([]string, 0, len(missing))
	for _, f := range missing {
		names = append(names, f.Path)
	}
	sort.Strings(names)
	const show = 3
	more := ""
	if len(names) > show {
		more = fmt.Sprintf(" and %d more", len(names)-show)
		names = names[:show]
	}
	return fmt.Errorf("%d requested file(s) missing from chunk %q: %s%s",
		len(missing), s3Key, strings.Join(names, ", "), more)
}
