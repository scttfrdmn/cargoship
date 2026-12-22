// Package pipeline implements the streaming upload pipeline stages.
package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// IncrementalStats records metrics accumulated during an incremental scan.
type IncrementalStats struct {
	// FilesScanned is the total number of local files evaluated.
	FilesScanned int64

	// FilesSkipped is the number of files determined to be unchanged (will not be re-uploaded).
	FilesSkipped int64

	// FilesUploaded is the number of new or modified files (will be uploaded).
	FilesUploaded int64

	// BytesSaved is the total uncompressed size of skipped files.
	BytesSaved int64

	// BytesUploaded is the total uncompressed size of files that will be uploaded.
	BytesUploaded int64

	// NotRegular is the number of entries left out of the change set for not
	// being regular files (see IncrementalScanner.NotRegular).
	NotRegular int64

	// EstimatedTimeSaved is a rough estimate of time saved by skipping unchanged files,
	// computed assuming a 100 MB/s upload rate.
	EstimatedTimeSaved time.Duration
}

// IncrementalScanner determines which local files need re-uploading by comparing
// them against a previous manifest using a three-tier, short-circuit strategy:
//
//  1. Path check:  file not in previous manifest → must upload (new file)
//  2. Size check:  file size differs              → must upload (changed)
//  3. MD5 check:   content hash matches manifest  → skip (unchanged)
//
// Each tier short-circuits: the first mismatch triggers an upload decision
// without computing the more expensive subsequent checks.
//
// When the previous manifest contains no ContentHash for a file, tier 3 is
// replaced by sync's rule (manifest.FileChanged): a modification-time
// difference is a change (#1002).
//
// An in-memory HashCache avoids redundant disk reads across repeated calls to
// ShouldUpload for the same file (e.g., when multiple goroutines scan concurrently).
type IncrementalScanner struct {
	prev      *manifest.Manifest
	fileIndex map[string]manifest.FileEntry // relative path → FileEntry
	// copies are the relative paths fileIndex leaves out, where prev holds
	// two copies of a file that nothing orders (#1982, #1972).
	copies map[string]bool
	cache  *manifest.HashCache

	mu    sync.Mutex
	stats IncrementalStats
	// skipped are the entries of the files found unchanged (#1805 review
	// round 2), so a caller can check what it skips them on the word of.
	skipped []manifest.FileEntry
	// notRegular are the entries kept out of the change set for not being
	// regular files, once each, and seen the paths among them.
	notRegular []NotRegularEntry
	seen       map[string]bool
	// restoreTemps are the paths of the files FilterFiles left out for
	// their names, those of a stopped restore's temporary files (#2660).
	restoreTemps []string
	// excludes are the upload's exclude patterns (Exclude, #2197).
	excludes []string
}

// NotRegularEntry is an entry of the tree that the incremental scan kept out
// of the change set because it isn't a regular file (#1818 review round 3): a
// symbolic link, which an upload doesn't follow, or a FIFO, socket or device
// node, which it can't store. The scan of the change set would skip it, so
// with it in the set, a run whose only change was a link failed: the #1239
// check took the skipped entry for a tree with no regular file.
type NotRegularEntry struct {
	// Path is the entry's path as the walk found it.
	Path string
	// Mode is its type.
	Mode os.FileMode
	// Tracked is true when the previous manifest records a file at the
	// path. That copy stands: the new version records nothing there, so the
	// dataset's file at the path is the previous version's.
	Tracked bool
	// Previous is the previous manifest's entry at the path when Tracked, so
	// a caller can check that the copy which stands is stored, as it checks
	// the files Skipped returns (#1818 review round 3, with #1805).
	Previous manifest.FileEntry
	// Copies is true when the previous manifest records two copies of a file
	// at the path, under two spellings of its root, that nothing orders
	// (#1982), which the scan has no entry for. Both stand (#1972).
	Copies bool
}

// Note is the line a run prints about e, as the scan names a skipped entry.
// A tracked entry's is manifest.NotRegularPath's, the line sync and
// ghostship run print for such a path too (#1864).
func (e NotRegularEntry) Note() string {
	if e.Copies {
		return manifest.NotRegularPath{Type: e.Mode.Type(), Files: 1, Unordered: 1}.Note(e.Path)
	}
	if e.Tracked {
		p := manifest.NotRegularPath{Type: e.Mode.Type(), Files: 1}
		if e.Previous.S3Key == "" {
			p.Unstored = 1
		}
		return p.Note(e.Path)
	}
	if e.Mode&os.ModeSymlink != 0 {
		return fmt.Sprintf("⚠️  Skipping %q: symbolic link (not followed)\n", e.Path)
	}
	return fmt.Sprintf("⚠️  Skipping %q: not a regular file (%s)\n", e.Path, e.Mode.Type())
}

// NotRegular returns the entries ShouldUpload kept out of the change set for
// not being regular files, once each, in the order it saw them.
func (s *IncrementalScanner) NotRegular() []NotRegularEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.notRegular)
}

// RestoreTemps returns the paths, as the walk found them, of the regular
// files FilterFiles left out of the change set for their names, those of a
// stopped restore's temporary files (manifest.IsRestoreTempName, #2660), in
// the order it found them. The pipeline's scan leaves them out too. A caller
// names each (manifest.RestoreTempNote).
func (s *IncrementalScanner) RestoreTemps() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.restoreTemps)
}

// Exclude makes FilterFiles leave out what patterns, a sync's --exclude,
// match, by the uploader's rule (manifest.MatchesExcludePattern), as the
// sync's own scan does (manifest.ScanLocalTree), without reading a directory
// they match (#2197). A resume of a sync plans its version again with this
// scan, which took no exclusions: it counted the files the sync excludes as
// new ones, said the source had changed since the interruption when nothing
// had, and failed on an excluded directory it couldn't read.
func (s *IncrementalScanner) Exclude(patterns []string) {
	s.excludes = slices.Clone(patterns)
}

// NewIncrementalScanner creates an IncrementalScanner backed by prev.
//
// cacheFile is the path to a persistent JSON hash cache; pass "" for an
// in-memory-only cache (hashes are not persisted across process runs).
func NewIncrementalScanner(prev *manifest.Manifest, cacheFile string) (*IncrementalScanner, error) {
	if prev == nil {
		return nil, fmt.Errorf("previous manifest must not be nil")
	}
	cache, err := manifest.NewHashCache(cacheFile)
	if err != nil {
		return nil, fmt.Errorf("create hash cache: %w", err)
	}

	// Build O(1) path index from previous manifest entries, keyed by the
	// source-relative path so lookups by relPath match; FileEntry.Path is stored as
	// the full (source-prefixed) walked path (#624). Keys are slash-separated on
	// every OS, as ShouldUpload looks them up: PlacedFiles keys an entry by
	// its path whole, in slash form, when there is no SourcePath or the entry
	// lies outside it. #1943: it places each as a restore of prev does, so a
	// UNC root in slash form, `//srv/share`, keeps no case, and of two
	// spellings of one file, the newer wins.
	fileIndex, copies := manifest.PlacedFilesAndCopies(prev)

	return &IncrementalScanner{
		prev:      prev,
		fileIndex: fileIndex,
		copies:    copies,
		cache:     cache,
	}, nil
}

// NewChainIncrementalScanner is NewIncrementalScanner against prev's effective
// file set (#1723): the files of every version of its chain, merged as
// restore merges them (manifest.ResolveEffective), with fetch reading the
// versions before it. An incremental version records only what changed in
// it, so against its own files a file unchanged since an earlier version is
// taken for a new one and uploaded again. A version with no parent is its own
// effective file set, and fetch isn't called. A chain that can't be resolved
// is an error; the caller decides whether to fall back to prev's own files,
// which uploads more than the change set but loses nothing.
func NewChainIncrementalScanner(ctx context.Context, prev *manifest.Manifest, fetch manifest.ChainFetcher,
	cacheFile string) (*IncrementalScanner, error) {
	if prev == nil {
		return nil, fmt.Errorf("previous manifest must not be nil")
	}
	effective, err := manifest.ResolveEffective(ctx, prev, fetch)
	if err != nil {
		return nil, fmt.Errorf("read the versions upload %s builds on, to compare against every file it holds: %w",
			prev.UploadID, err)
	}
	return NewIncrementalScanner(effective, cacheFile)
}

// ShouldUpload returns true when the file at absPath (with relative path relPath
// inside the source root) needs to be included in the upload.
//
// Returns false only when the file is conclusively unchanged compared to the
// previous manifest, or isn't a regular file (NotRegular).  On stat or hash
// errors the file is conservatively treated as needing upload (true is
// returned) so that no data is silently skipped.
//
// ShouldUpload is safe to call concurrently from multiple goroutines.
func (s *IncrementalScanner) ShouldUpload(absPath, relPath string) bool {
	return s.shouldUpload("", absPath, relPath)
}

// shouldUpload is ShouldUpload for a file below root, the directory a hash
// read of it is confined to (#1755): FilterFiles' root, or "" for the file's
// own directory.
func (s *IncrementalScanner) shouldUpload(root, absPath, relPath string) bool {
	// Tier 1: existence check against previous manifest. The index is keyed by
	// slash-separated paths; the walk gives the OS separator, so on Windows every
	// file in a subdirectory missed and looked new.
	rel := filepath.ToSlash(relPath)
	prev, found := s.fileIndex[rel]

	// #1818 review round 1: Lstat, as the archiver follows no link. Stat
	// followed a link swapped in for the file, so when no hash was recorded,
	// one whose target had the entry's size and modification time was judged
	// unchanged and skipped. Round 3: an entry that isn't a regular file, new
	// or at a path the previous manifest tracks, is kept out of the change
	// set, since the scan of the set would skip it. In the set, a run whose
	// only change was a link failed "nothing to upload", and a new link alone
	// would make a version of no files.
	fi, err := os.Lstat(absPath)
	if err != nil {
		// Cannot stat → conservatively upload.
		s.recordUpload(0)
		return true
	}
	if !fi.Mode().IsRegular() {
		s.recordNotRegular(NotRegularEntry{Path: absPath, Mode: fi.Mode().Type(), Tracked: found, Previous: prev, Copies: s.copies[rel]})
		return false
	}
	if !found {
		s.recordUpload(0)
		return true
	}

	// Tier 2: size comparison (single cheap syscall).
	if fi.Size() != prev.Size {
		s.recordUpload(fi.Size())
		return true
	}

	// Tier 3: MD5 content hash comparison.
	// Only applied when the previous manifest recorded a hash.
	if prev.ContentHash != "" {
		// #1755: read as the archiver reads a source file, following no link
		// below root and refusing a FIFO. By path, a link swapped in for a
		// file was followed, so the comparison told whether the link's target
		// had the file's old content, and a FIFO hung the scan.
		hash, err := s.cache.GetOrComputeFrom(absPath, func() (*os.File, error) {
			return probeContainedSourceFile(root, absPath, "", nil)
		})
		if err != nil {
			// Cannot hash the file → conservatively upload.
			s.recordUpload(fi.Size())
			return true
		}
		if hash == prev.ContentHash {
			s.recordSkip(fi.Size(), prev)
			return false
		}
		s.recordUpload(fi.Size())
		return true
	}

	// No content hash in the previous manifest (the usual case, #987): sync's
	// change rule. #1002: size alone missed every same-size in-place edit, and
	// the new version then claimed the old bytes.
	if manifest.FileChanged(fi.Size(), fi.ModTime(), prev) {
		s.recordUpload(fi.Size())
		return true
	}
	s.recordSkip(fi.Size(), prev)
	return false
}

// FilterFiles walks rootPath and returns the relative paths (relative to rootPath)
// of files for which ShouldUpload returns true, leaving out what the exclude
// patterns match (Exclude), and a stopped restore's temporary files, which it
// records (RestoreTemps).
//
// The returned slice is suitable for direct assignment to
// PipelineConfig.IncludeOnlyFiles.
//
// Errors from individual file operations are collected; the first error is
// returned after the full walk completes so the caller receives a complete list
// of files to upload even when some checks fail.
func (s *IncrementalScanner) FilterFiles(rootPath string) ([]string, error) {
	var upload []string
	var firstErr error

	err := filepath.Walk(rootPath, func(path string, info os.FileInfo, walkErr error) error {
		// #2197: an entry the exclude patterns match is left out, and a
		// directory unread, so an error walking it isn't the scan's. The root
		// itself is never excluded.
		if rel, err := filepath.Rel(rootPath, path); err == nil && rel != "." &&
			manifest.MatchesExcludePattern(rel, s.excludes) {
			if walkErr != nil || info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		// #2660: as the pipeline's scan leaves it out. In the change set, a
		// file it leaves out made a run of nothing but such a file a version
		// of no file.
		if info.Mode().IsRegular() && manifest.IsRestoreTempName(info.Name()) {
			s.mu.Lock()
			s.restoreTemps = append(s.restoreTemps, path)
			s.mu.Unlock()
			return nil
		}
		relPath, err := filepath.Rel(rootPath, path)
		if err != nil {
			return nil // skip files with unresolvable paths
		}
		if s.shouldUpload(rootPath, path, relPath) {
			upload = append(upload, relPath)
		}
		return nil
	})
	if err != nil {
		return upload, err
	}
	return upload, firstErr
}

// Stats returns a snapshot of the accumulated incremental scan statistics.
//
// EstimatedTimeSaved is computed from BytesSaved assuming a 100 MB/s upload rate.
func (s *IncrementalScanner) Stats() IncrementalStats {
	s.mu.Lock()
	snap := s.stats
	s.mu.Unlock()

	// Rough time estimate: assume 100 MB/s upload throughput.
	const uploadRateBPS = 100 * 1024 * 1024
	if snap.BytesSaved > 0 {
		snap.EstimatedTimeSaved = time.Duration(snap.BytesSaved/uploadRateBPS) * time.Second
	}
	return snap
}

// Previous returns the manifest the scanner compares with: the one it was
// built on, or for NewChainIncrementalScanner that one's merged chain.
func (s *IncrementalScanner) Previous() *manifest.Manifest {
	return s.prev
}

// Skipped returns the previous manifest's entries of the files ShouldUpload
// found unchanged, in the order it found them (#1805 review round 2).
func (s *IncrementalScanner) Skipped() []manifest.FileEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.skipped)
}

// SaveCache persists the hash cache to the backing file configured at construction.
// This is a no-op when the cache is in-memory-only (cacheFile was "").
func (s *IncrementalScanner) SaveCache() error {
	return s.cache.Save()
}

// recordNotRegular records e, an entry kept out of the change set for not
// being a regular file, once for its path.
func (s *IncrementalScanner) recordNotRegular(e NotRegularEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[e.Path] {
		return
	}
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	s.seen[e.Path] = true
	s.notRegular = append(s.notRegular, e)
	s.stats.FilesScanned++
	s.stats.NotRegular++
}

// recordSkip updates statistics for a file determined to be unchanged, whose
// previous entry is prev.
func (s *IncrementalScanner) recordSkip(size int64, prev manifest.FileEntry) {
	s.mu.Lock()
	s.stats.FilesScanned++
	s.stats.FilesSkipped++
	s.stats.BytesSaved += size
	s.skipped = append(s.skipped, prev)
	s.mu.Unlock()
}

// recordUpload updates statistics for a file that needs to be uploaded.
func (s *IncrementalScanner) recordUpload(size int64) {
	s.mu.Lock()
	s.stats.FilesScanned++
	s.stats.FilesUploaded++
	s.stats.BytesUploaded += size
	s.mu.Unlock()
}
