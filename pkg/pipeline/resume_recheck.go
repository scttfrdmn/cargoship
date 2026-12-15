package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// recheckStored re-reads each file the resumed upload stored with a
// checksum, and records in the resume index the ones whose bytes still have
// it (#2369). A resume skips a stored file, or the stored chunk holding it,
// only when its size and modification time are the ones its entry records,
// and, where the entry records a checksum, only when recheckStored found the
// file's bytes still match it (resumeIndex.unchanged).
//
// Size and modification time alone missed a file rewritten in place at the
// same size whose mtime was set back, as rsync --times, a restore from a
// backup and tools that keep times do. The resume skipped it, the entry kept
// the old checksum, so verify --deep passed, and a restore returned the
// bytes the interrupted run stored. Such a file is now stored again, as a
// file whose size or mtime changed is.
//
// An entry with no checksum (an upload made with --no-file-checksums) is
// judged by its size and modification time alone, as before. A file whose
// size isn't its entry's is not read: the resume stores it again anyway.
//
// The files are read in parallel by ArchiverWorkers readers, each streaming
// its file through the hash, so no file is held in memory. What was read,
// and how long it took, is said on stdout unless the run is quiet. A read
// that fails, or that the run's end cuts short, leaves its file unchecked,
// so the resume stores it again; it never skips a file it couldn't check.
func (p *Pipeline) recheckStored(ctx context.Context, mounts *smbMounts) {
	ix := p.resumeIdx
	if ix == nil {
		return
	}
	var todo []manifest.FileEntry
	for _, e := range ix.entries {
		if e.Checksum != "" && !e.IsDuplicate {
			todo = append(todo, e)
		}
	}
	if len(todo) == 0 {
		return
	}
	workers := max(1, min(p.config.ArchiverWorkers, len(todo)))
	start := time.Now()

	var (
		mu      sync.Mutex
		matched = make(map[string]bool, len(todo))
		files   int
		bytes   int64
		changed int
		wg      sync.WaitGroup
	)
	work := make(chan manifest.FileEntry)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, recheckBufferSize)
			for e := range work {
				n, read, same := p.recheckEntry(ctx, mounts, e, buf)
				mu.Lock()
				bytes += n
				if read {
					files++
					if same {
						matched[chunkFileKey(e.Path, e.PartIndex)] = true
					} else {
						changed++
					}
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, e := range todo {
		select {
		case work <- e:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()

	ix.matched = matched
	if files == 0 {
		return
	}
	note := "none changed"
	if changed > 0 {
		note = fmt.Sprintf("%d changed, which this run stores again", changed)
	}
	p.infof("🔎 Re-read %d %s (%s) the interrupted run stored, in %s, to check %s against %s: %s\n",
		files, plural(files, "file", "files"), sweptBytes(bytes), recheckElapsed(time.Since(start)),
		plural(files, "it", "them"), plural(files, "its checksum", "their checksums"), note)
}

// recheckElapsed is d rounded for the re-read's line: to the millisecond,
// or, under 10 ms, to 10 µs, so a short re-read doesn't say it took 0s.
func recheckElapsed(d time.Duration) time.Duration {
	if d < 10*time.Millisecond {
		return d.Round(10 * time.Microsecond)
	}
	return d.Round(time.Millisecond)
}

// recheckBufferSize is the size of each re-reader's buffer: one per
// reader, so a resume of many small files doesn't allocate one per file.
const recheckBufferSize = 256 << 10

// recheckEntry re-reads the bytes of the file, or the split part, e
// records, through buf, and returns how many it read, whether it compared
// them with e's checksum, and whether they match it. A file that is gone, or
// whose size can no longer hold e's bytes, isn't compared: the resume doesn't
// skip it.
func (p *Pipeline) recheckEntry(ctx context.Context, mounts *smbMounts, e manifest.FileEntry, buf []byte) (int64, bool, bool) {
	if ctx.Err() != nil {
		return 0, false, false
	}
	f, err := openContainedSourceFile(ctx, p.config.SourcePath, filepath.FromSlash(e.Path), "", mounts)
	if err != nil {
		return 0, false, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, false, false
	}
	r, ok := entryBytes(f, info.Size(), e)
	if !ok {
		return 0, false, false
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, ctxReader{ctx: ctx, r: r}, buf)
	if err != nil {
		return n, false, false
	}
	return n, true, hex.EncodeToString(h.Sum(nil)) == e.Checksum
}

// entryBytes returns a reader of the bytes of f, size bytes long, that e's
// checksum is of: the whole file's, or a split part's (the archiver's
// fileHasher). It reports false where f's size can't hold them.
func entryBytes(f *os.File, size int64, e manifest.FileEntry) (io.Reader, bool) {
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
