package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/internal/changetime"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// recheckStored re-reads each file the resumed upload stored with a
// checksum, and records in the resume index, for each one whose bytes still
// have it, the identity and status change time of the file it read (#2369).
// A resume skips a stored file, or the stored chunk holding it, only when its
// size and modification time are the ones its entry records, and, where the
// entry records a checksum, only when the file the scan found is the one
// recheckStored read (resumeIndex.unchanged), and is still as it was then
// (stillAsReread).
//
// Size and modification time alone missed a file rewritten in place at the
// same size whose mtime was set back, as rsync --times, a restore from a
// backup and tools that keep times do. The resume skipped it, the entry kept
// the old checksum, so verify --deep passed, and a restore returned the
// bytes the interrupted run stored. Such a file is now stored again, as a
// file whose size or mtime changed is.
//
// #2369 review: and so is one rewritten after the re-read reached it. The
// re-read recorded only that the bytes matched, and the skip, after the
// scan, compared the size and mtime alone, so a rewrite during the resume,
// which can take minutes on a NAS, kept the old bytes. A rename over the
// file gives it another identity, and an in-place rewrite another status
// change time, on Windows its ChangeTime since #2418. On a volume that keeps
// none (FAT, exFAT) an in-place rewrite at the same size that sets the last
// write time back, made after the re-read reached the file, still goes
// unseen, as does a change finer than the file system's time granularity
// (checkUnchanged).
//
// An entry with no checksum (an upload made with --no-file-checksums) is
// judged by its size and modification time alone, as before. A file whose
// size or mtime isn't its entry's is not read: the resume stores it again
// anyway. Nor is one that is gone, or is now a link, a directory or another
// file that isn't regular, which the scan skips (#2369 review round 2: the
// run warned it stored such a file again). One that can't be opened or read
// is stored again, and the run warns, naming the first few.
//
// The files are read in path order, by ArchiverWorkers readers, each
// streaming its file through the hash with a buffer of its own, so no file
// is held in memory. It works from the index's own entries and key strings:
// for a million stored files the re-read's bookkeeping is a sorted slice of
// their keys and a map of 16 bytes a matched file. A long re-read says so
// before it starts, and each says what it read, and how long that took,
// unless the run is quiet or was stopped meanwhile.
func (p *Pipeline) recheckStored(ctx context.Context, mounts *smbMounts) {
	ix := p.resumeIdx
	if ix == nil {
		return
	}
	if mounts == nil {
		mounts = newSMBMounts()
	}
	ix.sourcePath, ix.mounts = p.config.SourcePath, mounts
	keys := make([]string, 0, len(ix.entries))
	var total int64
	for k, e := range ix.entries {
		if e.Checksum != "" && !e.IsDuplicate {
			keys = append(keys, k)
			total += e.Size
		}
	}
	if len(keys) == 0 {
		return
	}
	slices.Sort(keys) // path order: a directory's files together, for a disk or a NAS
	if len(keys) >= recheckAnnounceFiles || total >= recheckAnnounceBytes {
		p.infof("🔎 Re-reading %d %s (%s) the interrupted run stored, to check them against their checksums\n",
			len(keys), plural(len(keys), "file", "files"), sweptBytes(total))
	}
	workers := max(1, min(p.config.ArchiverWorkers, len(keys)))
	start := time.Now()

	var (
		mu         sync.Mutex
		matched    = make(map[string]recheckStat)
		read       int
		bytes      int64
		changed    int
		failed     int
		failedKeys []string
		firstErr   error
		firstKey   string
		wg         sync.WaitGroup
	)
	work := make(chan string)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, recheckBufferSize)
			for k := range work {
				r := p.recheckEntry(ctx, mounts, ix.entries[k], buf)
				mu.Lock()
				switch r.outcome {
				case recheckMatched, recheckChanged:
					read++
					bytes += r.read
					if r.outcome == recheckMatched {
						matched[k] = r.stat // k is the index's own key string
					} else {
						changed++
					}
				case recheckFailed:
					failed++
					if len(failedKeys) < recheckNamedFailures {
						failedKeys = append(failedKeys, k)
					}
					if firstErr == nil {
						firstErr, firstKey = r.err, k
					}
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, k := range keys {
		select {
		case work <- k:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()

	ix.matched = matched
	if ctx.Err() != nil {
		return // stopped: the run reports the interruption, and skips nothing it didn't check
	}
	if failed > 0 {
		warnRecheckFailures(ix, failed, failedKeys, firstErr, firstKey)
	}
	if read == 0 {
		return
	}
	note := "none changed"
	if changed > 0 {
		note = fmt.Sprintf("%d changed, which this run stores again", changed)
	}
	p.infof("🔎 Re-read %d %s (%s) the interrupted run stored, in %s, to check %s against %s: %s\n",
		read, plural(read, "file", "files"), sweptBytes(bytes), recheckElapsed(time.Since(start)),
		plural(read, "it", "them"), plural(read, "its checksum", "their checksums"), note)
}

// recheckAnnounceFiles and recheckAnnounceBytes are the re-read that says
// it is starting before it does: one of at least this many files, or bytes.
const (
	recheckAnnounceFiles = 10000
	recheckAnnounceBytes = 1 << 30
)

// recheckNamedFailures is how many of the files the re-read couldn't read
// its warning names.
const recheckNamedFailures = 3

// warnRecheckFailures says, on stderr, that n of the files the interrupted
// run stored couldn't be re-read, naming those of keys, and quoting first's
// reason, the error of the entry at firstKey, and that the run stores them
// again rather than trusting them. A file that can't be read at all then
// fails the archive's read too, which fails the run where the resume used
// to skip it.
func warnRecheckFailures(ix *resumeIndex, n int, keys []string, first error, firstKey string) {
	names := make([]string, 0, len(keys))
	for _, k := range keys {
		names = append(names, fmt.Sprintf("%q", ix.entries[k].Path))
	}
	slices.Sort(names)
	more := ""
	if n > len(names) {
		more = fmt.Sprintf(" and %d more", n-len(names))
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not re-read %d %s the interrupted run stored, to check %s against %s (%s%s: %s), "+
		"so this run stores %s again instead of trusting %s\n", n, plural(n, "file", "files"),
		plural(n, "it", "them"), plural(n, "its checksum", "their checksums"), strings.Join(names, ", "), more,
		recheckReason(first, filepath.FromSlash(ix.entries[firstKey].Path)), plural(n, "it", "them"), plural(n, "it", "them"))
}

// recheckReason is err, the re-read's error for the file at fullPath, as
// the warning gives it: without the file's path, which the warning names
// itself (#2369 review round 2: it named it twice). A path error for the
// file is its reason; any other error is quoted, as it can carry a path,
// without the "refusing to read <path>: " an open's refusal starts with. A
// path error for another path, as the source root's, keeps that path.
func recheckReason(err error, fullPath string) string {
	var pe *fs.PathError
	if errors.As(err, &pe) && samePath(pe.Path, fullPath) {
		return pe.Err.Error()
	}
	return fmt.Sprintf("%q", strings.TrimPrefix(err.Error(), "refusing to read "+strconv.Quote(fullPath)+": "))
}

// recheckStat is what the re-read saw of a file whose bytes had its
// checksum: a hash of its identity (scanTrail.identity's form, as
// openedIdentity gives it), and its status change time in nanoseconds, 0
// where the volume keeps none (statusChangeTime).
type recheckStat struct {
	id    uint64
	ctime int64
}

// identityHash is the 64-bit FNV-1a hash of a file's identity, which the
// index keeps in place of the identity itself.
func identityHash(id string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(id); i++ {
		h ^= uint64(id[i])
		h *= 1099511628211
	}
	return h
}

// changeNanos is info's status change time in nanoseconds, or 0 where it
// has none.
func changeNanos(info os.FileInfo) int64 {
	c := statusChangeTime(info)
	if c.IsZero() {
		return 0
	}
	return c.UnixNano()
}

// recheckOutcome is what the re-read made of one stored file.
type recheckOutcome int

const (
	// recheckNotRead: not read, as it is gone or no longer a regular file
	// (notAFileError), which the scan skips, or its size or modification
	// time isn't its entry's, so the resume stores it again anyway, or the
	// run was stopped first.
	recheckNotRead recheckOutcome = iota
	// recheckMatched: read, and its bytes have its checksum.
	recheckMatched
	// recheckChanged: read, and its bytes don't, or it changed as it was
	// read.
	recheckChanged
	// recheckFailed: it couldn't be opened or read.
	recheckFailed
)

// recheckResult is the re-read of one file: its outcome, the bytes it
// read, the stat of a file it matched, and the error of one it couldn't
// read.
type recheckResult struct {
	outcome recheckOutcome
	read    int64
	stat    recheckStat
	err     error
}

// recheckBufferSize is the size of each re-reader's buffer: one per
// reader, so a resume of many small files doesn't allocate one per file.
const recheckBufferSize = 256 << 10

// recheckEntry re-reads the bytes of the file, or the split part, e
// records, through buf, and compares them with e's checksum.
func (p *Pipeline) recheckEntry(ctx context.Context, mounts *smbMounts, e manifest.FileEntry, buf []byte) recheckResult {
	if ctx.Err() != nil {
		return recheckResult{outcome: recheckNotRead}
	}
	f, err := openContainedSourceFile(ctx, p.config.SourcePath, filepath.FromSlash(e.Path), "", mounts)
	if err != nil {
		// Gone, or no longer a regular file the scan would find there (a
		// link, a directory, a FIFO: #2369 review round 2): the scan won't
		// find it either, so nothing stores it again.
		var notFile *notAFileError
		if errors.Is(err, fs.ErrNotExist) || errors.As(err, &notFile) || ctx.Err() != nil {
			return recheckResult{outcome: recheckNotRead}
		}
		return recheckResult{outcome: recheckFailed, err: err}
	}
	defer func() { _ = f.Close() }()
	info, err := changetime.Stat(f) // #2418: with its change time on Windows too
	if err != nil {
		return recheckResult{outcome: recheckFailed, err: err}
	}
	r, ok := entryBytes(f, info, e)
	if !ok {
		return recheckResult{outcome: recheckNotRead} // changed size or mtime: stored again anyway
	}
	id, err := openedIdentity(f, mounts)
	if err != nil {
		return recheckResult{outcome: recheckFailed, err: err}
	}
	if p.recheckReadHook != nil {
		r = p.recheckReadHook(e.Path, r)
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, ctxReader{ctx: ctx, r: r}, buf)
	switch {
	case err != nil && ctx.Err() != nil:
		return recheckResult{outcome: recheckNotRead}
	case err != nil:
		return recheckResult{outcome: recheckFailed, err: err}
	}
	if checkUnchanged(e.Path, f, info) != nil || hex.EncodeToString(h.Sum(nil)) != e.Checksum {
		return recheckResult{outcome: recheckChanged, read: n}
	}
	return recheckResult{outcome: recheckMatched, read: n, stat: recheckStat{id: identityHash(id), ctime: changeNanos(info)}}
}

// entryBytes returns a reader of the bytes of f, whose stat is info, that
// e's checksum is of: the whole file's, or a split part's (the archiver's
// fileHasher). It reports false where f's modification time isn't e's, or
// its size can't be the one e records.
//
// A split part's branch can't be reached: NewPipeline refuses file
// splitting (#1628), so no upload stores a part, and FromJSON refuses a
// manifest that records one (#3170). It reads the part's range, as the
// archiver would.
func entryBytes(f *os.File, info os.FileInfo, e manifest.FileEntry) (io.Reader, bool) {
	size := info.Size()
	if !info.ModTime().Equal(e.ModTime) {
		return nil, false
	}
	if e.TotalParts <= 1 {
		return io.LimitReader(f, size), size == e.Size
	}
	length := e.Length
	if length == 0 {
		length = e.Size
	}
	if e.Offset < 0 || length < 0 || e.Offset+length > size {
		return nil, false
	}
	return io.NewSectionReader(f, e.Offset, length), true
}

// stillAsReread reports whether each of files, the ones a resume is about
// to skip, whose entry records a checksum is still the file recheckStored
// read (#2369 review): opened under the identity the scan recorded for it,
// at its entry's size and modification time, and with the status change
// time the re-read saw. storedChunkFor and storedDirectFile have checked
// that the scan's identity is the re-read's. A file rewritten in place
// since the re-read has another status change time, but on a volume that
// keeps none (statusChangeTime), and is stored again. A file it can't check
// is stored again too.
func (p *Pipeline) stillAsReread(ctx context.Context, files []chunking.File) bool {
	ix := p.resumeIdx
	for _, file := range files {
		key := chunkFileKey(file.Path, file.PartIndex)
		e := ix.entries[key]
		if e.Checksum == "" {
			continue // --no-file-checksums: size and mtime alone
		}
		st, ok := ix.matched[key]
		if !ok || !ix.statHolds(ctx, file, e, st) {
			return false
		}
	}
	return true
}

// statHolds reports whether the file file names, opened under the identity
// the scan recorded for it, still has e's size and modification time and
// st's status change time.
func (ix *resumeIndex) statHolds(ctx context.Context, file chunking.File, e manifest.FileEntry, st recheckStat) bool {
	mounts := ix.mounts
	if mounts == nil {
		mounts = newSMBMounts()
	}
	f, err := openContainedSourceFile(ctx, ix.sourcePath, filepath.FromSlash(file.Path), scannedID(file), mounts)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := changetime.Stat(f)
	if err != nil {
		return false
	}
	_, ok := entryBytes(f, info, e)
	return ok && changeNanos(info) == st.ctime
}

// recheckElapsed is d rounded for the re-read's line: to the millisecond,
// or, under 10 ms, to 10 µs, so a short re-read doesn't say it took 0s.
func recheckElapsed(d time.Duration) time.Duration {
	if d < 10*time.Millisecond {
		return d.Round(10 * time.Microsecond)
	}
	return d.Round(time.Millisecond)
}

// ctxReader is r, which stops when ctx ends, so a resume interrupted while
// it re-reads a large file stops at the next read.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}
