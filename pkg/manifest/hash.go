package manifest

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/noatime"
)

// ComputeContentHash returns the MD5 hex digest of the file at filePath.
//
// MD5 is used rather than SHA-256 for DVC compatibility: DVC records md5 sums
// in its .dvc files and CargoShip must produce matching values (Issue #172).
func ComputeContentHash(filePath string) (string, error) {
	f, err := noatime.Open(filePath) // #1551: --auto-tier reads access times
	if err != nil {
		return "", fmt.Errorf("open %s: %w", filePath, err)
	}
	defer func() { _ = f.Close() }()

	h, err := ContentHashOf(f)
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", filePath, err)
	}
	return h, nil
}

// computeContentHashWithStat hashes filePath and returns the hash together with
// the file's size and modification time in a single open+stat+read pass.
func computeContentHashWithStat(filePath string) (hash string, size int64, modTime time.Time, err error) {
	f, err := noatime.Open(filePath) // #1551: --auto-tier reads access times
	if err != nil {
		return "", 0, time.Time{}, fmt.Errorf("open %s: %w", filePath, err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return "", 0, time.Time{}, fmt.Errorf("stat %s: %w", filePath, err)
	}
	hash, err = md5Of(f, filePath)
	if err != nil {
		return "", 0, time.Time{}, err
	}
	return hash, fi.Size(), fi.ModTime(), nil
}

// md5Of returns the MD5 hex digest of r's content, for filePath.
func md5Of(r io.Reader, filePath string) (string, error) {
	h := md5.New() //nolint:gosec // MD5 required for DVC protocol compatibility, not used for security // nosemgrep: go.lang.security.audit.crypto.use_of_weak_crypto.use-of-md5 -- DVC protocol hash, not security
	if _, err := io.Copy(h, r); err != nil {
		return "", fmt.Errorf("hash %s: %w", filePath, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashCacheEntry is one record persisted in the JSON cache file.
// ModTimeNs stores the file's modification time as UnixNano to avoid
// precision loss when round-tripping through JSON time.Time serialization.
type hashCacheEntry struct {
	Hash      string `json:"hash"`
	Size      int64  `json:"size"`
	ModTimeNs int64  `json:"mod_time_ns"` // time.Time.UnixNano()
}

// HashCache is a persistent, invalidation-aware cache of MD5 content hashes.
//
// An entry is considered valid as long as the file's size and modification
// time match the values recorded at the time the hash was computed.  Any
// change to either field causes the entry to be treated as a cache miss so
// that the hash is recomputed on the next call to Get or GetOrCompute.
//
// The cache is stored as a JSON file on disk so that hashes computed in one
// process run are available to the next.  Writes to the file are atomic
// (write-to-temp then rename).  All exported methods are safe for concurrent
// use by multiple goroutines.
type HashCache struct {
	mu      sync.RWMutex
	entries map[string]hashCacheEntry // key: file path
	path    string                    // backing JSON file; empty = in-memory only
	dirty   bool                      // true when entries differ from on-disk state
	// fsync makes the file renamed into place survive a power loss (#2959);
	// a test replaces its calls.
	fsync fsync.Ops
}

// NewHashCache creates a HashCache backed by the JSON file at path.
// If the file already exists its contents are loaded into memory.
// If the file does not exist the cache starts empty and will be created on the
// first call to Save.
// Pass an empty path for an in-memory-only cache (Save becomes a no-op).
func NewHashCache(path string) (*HashCache, error) {
	c := &HashCache{
		entries: make(map[string]hashCacheEntry),
		path:    path,
	}
	if path == "" {
		return c, nil
	}
	if err := c.load(); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("load hash cache %s: %w", path, err)
	}
	return c, nil
}

// load reads and parses the JSON cache file.
func (c *HashCache) load() error {
	data, err := os.ReadFile(c.path)
	if err != nil {
		return err
	}
	var entries map[string]hashCacheEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("unmarshal: %w", err)
	}
	c.entries = entries
	return nil
}

// Save writes the in-memory cache to the JSON backing file atomically.
// If the cache has no backing file path, Save is a no-op.
// Save is a no-op when no entries have changed since the last successful save.
func (c *HashCache) Save() error {
	if c.path == "" {
		return nil
	}

	// Snapshot entries and clear dirty flag under read lock so writers are not
	// blocked for the duration of the file write.
	c.mu.RLock()
	if !c.dirty {
		c.mu.RUnlock()
		return nil
	}
	data, err := json.MarshalIndent(c.entries, "", "  ")
	c.mu.RUnlock()

	if err != nil {
		return fmt.Errorf("marshal hash cache: %w", err)
	}

	tmp := c.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the cache's own file
	if err != nil {
		return fmt.Errorf("write hash cache: %w", err)
	}
	// #2959: synced before the rename, and the directory after it, or a
	// power loss can leave a zero-length cache, which NewHashCache refuses.
	_, werr := f.Write(data)
	if serr := c.fsync.SyncFile(f); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write hash cache: %w", werr)
	}
	if err := os.Rename(tmp, c.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename hash cache: %w", err)
	}
	if err := c.fsync.SyncDir(filepath.Dir(c.path)); err != nil {
		return fmt.Errorf("rename hash cache: %w", err)
	}

	c.mu.Lock()
	c.dirty = false
	c.mu.Unlock()
	return nil
}

// Get returns the cached MD5 hash for filePath if the entry is still valid.
//
// Validity is checked by stat-ing the file and comparing its current size and
// modification time against the recorded values.  Returns ("", false) on a
// cache miss, an invalid (stale) entry, or a stat error.
func (c *HashCache) Get(filePath string) (hash string, ok bool) {
	c.mu.RLock()
	entry, found := c.entries[filePath]
	c.mu.RUnlock()

	if !found {
		return "", false
	}

	fi, err := os.Stat(filePath)
	if err != nil {
		return "", false
	}
	if fi.Size() != entry.Size || fi.ModTime().UnixNano() != entry.ModTimeNs {
		return "", false
	}
	return entry.Hash, true
}

// Set records (or updates) the cached hash for filePath stamped with size and
// modTime.  The dirty flag is set so that the next Save will persist the change.
func (c *HashCache) Set(filePath, hash string, size int64, modTime time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[filePath] = hashCacheEntry{
		Hash:      hash,
		Size:      size,
		ModTimeNs: modTime.UnixNano(),
	}
	c.dirty = true
}

// GetOrCompute returns the cached hash for filePath, computing and caching it
// if the entry is absent or stale.  The cache is updated in memory; call Save
// to persist to disk.
func (c *HashCache) GetOrCompute(filePath string) (string, error) {
	if hash, ok := c.Get(filePath); ok {
		return hash, nil
	}
	hash, size, modTime, err := computeContentHashWithStat(filePath)
	if err != nil {
		return "", err
	}
	c.Set(filePath, hash, size, modTime)
	return hash, nil
}

// GetOrComputeFrom is GetOrCompute reading the file open opens, under
// filePath (#1755). GetOrCompute opens filePath by path, which follows a link
// and blocks on a FIFO; the incremental scan opens a source file as the
// archiver does instead, following no link below the source root and refusing
// a FIFO. The file is opened first, so an open that refuses it returns its
// error, cached or not, and a cached hash is returned only when the opened
// file's size and modification time are the entry's.
func (c *HashCache) GetOrComputeFrom(filePath string, open func() (*os.File, error)) (string, error) {
	f, err := open()
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", filePath, err)
	}
	c.mu.RLock()
	entry, found := c.entries[filePath]
	c.mu.RUnlock()
	if found && fi.Size() == entry.Size && fi.ModTime().UnixNano() == entry.ModTimeNs {
		return entry.Hash, nil
	}
	hash, err := md5Of(f, filePath)
	if err != nil {
		return "", err
	}
	c.Set(filePath, hash, fi.Size(), fi.ModTime())
	return hash, nil
}

// Len returns the number of entries currently held in memory.
func (c *HashCache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

// ComputeHashesConcurrent computes MD5 hashes for all files in files using a
// bounded worker pool of size workers (clamped to 1 if ≤ 0).
//
// Returns a map[filePath]md5hex for every file that was hashed successfully,
// together with the first error encountered (files that failed are omitted from
// the map).  All workers are always drained before the function returns.
func ComputeHashesConcurrent(files []string, workers int) (map[string]string, error) {
	if workers <= 0 {
		workers = 1
	}
	if len(files) == 0 {
		return make(map[string]string), nil
	}

	type result struct {
		path string
		hash string
		err  error
	}

	jobs := make(chan string, len(files))
	results := make(chan result, len(files))

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range jobs {
				h, err := ComputeContentHash(path)
				results <- result{path: path, hash: h, err: err}
			}
		}()
	}

	for _, f := range files {
		jobs <- f
	}
	close(jobs)

	go func() {
		wg.Wait()
		close(results)
	}()

	out := make(map[string]string, len(files))
	var firstErr error
	for r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		out[r.path] = r.hash
	}
	return out, firstErr
}

// SetFileContentHashes records the MD5s the archiver took for the whole files
// it packed into chunk chunkID (#987), keyed by FileEntry.Path. A split part's
// entry is left unchanged: an MD5 for DVC describes the whole file. Thread-safe.
func (b *Builder) SetFileContentHashes(chunkID int, hashes map[string]string) {
	if len(hashes) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.manifest.Files {
		f := &b.manifest.Files[i]
		if f.ChunkID != chunkID || f.TotalParts > 1 {
			continue
		}
		if h, ok := hashes[f.Path]; ok {
			f.ContentHash = h
		}
	}
}
