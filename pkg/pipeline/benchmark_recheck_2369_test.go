//go:build benchmark

package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// BenchmarkRecheckStored_2369 measures #2369's re-read on a resume of many
// small files: what the interrupted run stored, files of size bytes each,
// read with the default 8 archive workers. The files are in the page cache,
// as they are just written, so it measures the open, stat and hash, not the
// disk. Each case's files are written once, not on each of the benchmark's
// calibration rounds, and removed after it.
func BenchmarkRecheckStored_2369(b *testing.B) {
	for _, bc := range []struct {
		name  string
		files int
		size  int
	}{
		{"10000x4KiB", 10000, 4 << 10},
		{"1000x1MiB", 1000, 1 << 20},
	} {
		dir, err := os.MkdirTemp("", "recheck-2369-")
		if err != nil {
			b.Fatal(err)
		}
		entries := make([]manifest.FileEntry, bc.files)
		buf := make([]byte, bc.size)
		mtime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		for i := range entries {
			buf[0], buf[1], buf[2] = byte(i), byte(i>>8), byte(i>>16)
			path := filepath.Join(dir, "f"+strconv.Itoa(i)+".dat")
			if err := os.WriteFile(path, buf, 0o600); err != nil {
				b.Fatal(err)
			}
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				b.Fatal(err)
			}
			entries[i] = wholeEntry(buf, sha256Hex(buf))(filepath.ToSlash(path))
			entries[i].ModTime = mtime
		}
		b.Run(bc.name, func(b *testing.B) {
			p := recheckPipeline(dir, entries...)
			p.config.ArchiverWorkers, p.config.Quiet = 8, true
			b.SetBytes(int64(bc.files * bc.size))
			b.ResetTimer()
			for range b.N {
				p.recheckStored(context.Background(), newSMBMounts())
			}
			b.StopTimer()
			if _, ok := p.resumeIdx.matched[chunkFileKey(entries[0].Path, 0)]; !ok {
				b.Fatal("the re-read found an unchanged file changed")
			}
		})
		_ = os.RemoveAll(dir)
	}
}

// TestRecheckStoredMemory_2369 measures what the re-read allocates for a
// resume of a million stored files (the #2369 review's second finding), with
// a context already cancelled and with a live one whose files are gone, so
// no file is read: the re-read's own bookkeeping, not the files' bytes.
func TestRecheckStoredMemory_2369(t *testing.T) {
	const n = 1_000_000
	m := &manifest.Manifest{Files: make([]manifest.FileEntry, n), Chunks: []manifest.ChunkEntry{{ID: 1,
		S3Key: "uploads/u/shard-0/chunk-1.tar.zst", UploadedAt: time.Now()}}}
	for i := range m.Files {
		m.Files[i] = manifest.FileEntry{Path: fmt.Sprintf("/nonexistent-2369/d%03d/f%07d.dat", i%1000, i),
			Size: 4096, ModTime: time.Unix(1_700_000_000, 0), S3Key: "uploads/u/shard-0/chunk-1.tar.zst",
			Checksum: strings.Repeat(strconv.Itoa(i%10), 64)}
	}
	ix := newResumeIndex(m)
	m = nil
	for _, live := range []bool{false, true} {
		p := &Pipeline{config: &PipelineConfig{SourcePath: "/nonexistent-2369", ArchiverWorkers: 8, Quiet: true,
			ResumeMode: true}, resumeIdx: ix}
		ctx, cancel := context.WithCancel(context.Background())
		if !live {
			cancel()
		}
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		var peak atomic.Uint64
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			var s runtime.MemStats
			for {
				runtime.ReadMemStats(&s)
				if s.HeapAlloc > peak.Load() {
					peak.Store(s.HeapAlloc)
				}
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
			}
		}()
		start := time.Now()
		p.recheckStored(ctx, newSMBMounts())
		took := time.Since(start)
		close(stop)
		wg.Wait()
		cancel()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		const mb = 1 << 20
		above := uint64(0)
		if pk := peak.Load(); pk > before.HeapAlloc {
			above = pk - before.HeapAlloc
		}
		t.Logf("%d entries, live context %v: allocated %d MB, heap peak %d MB above its %d MB start, in %s",
			n, live, (after.TotalAlloc-before.TotalAlloc)/mb, above/mb, before.HeapAlloc/mb, took.Round(time.Millisecond))
		ix.matched = nil
	}

	// What the index keeps once every file matched: the matched set, keyed
	// by the index's own key strings, as recheckStored builds it.
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	matched := make(map[string]recheckStat)
	for k := range ix.entries {
		matched[k] = recheckStat{id: identityHash(k), ctime: 1}
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	t.Logf("%d entries matched: the matched set holds %d MB", len(matched), (after.HeapAlloc-before.HeapAlloc)>>20)
	ix.matched = matched
}

// BenchmarkStillAsReread_2369 measures the skip's own check (#2369 review):
// before a resume skips a stored chunk, each of its checksummed files is
// opened under the scan's identity and its stat compared with the
// re-read's. Here a chunk of 1,000 files of 4 KiB, as the scanner chunks
// small files.
func BenchmarkStillAsReread_2369(b *testing.B) {
	dir := b.TempDir()
	const n = 1000
	entries := make([]manifest.FileEntry, n)
	files := make([]chunking.File, n)
	buf := make([]byte, 4<<10)
	mtime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for i := range entries {
		buf[0], buf[1] = byte(i), byte(i>>8)
		path := filepath.Join(dir, "f"+strconv.Itoa(i)+".dat")
		if err := os.WriteFile(path, buf, 0o600); err != nil {
			b.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			b.Fatal(err)
		}
		entries[i] = wholeEntry(buf, sha256Hex(buf))(filepath.ToSlash(path))
		entries[i].ModTime = mtime
		f, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		id, err := openedIdentity(f, newSMBMounts())
		_ = f.Close()
		if err != nil {
			b.Fatal(err)
		}
		files[i] = chunking.File{Path: entries[i].Path, Size: int64(len(buf)), ModTime: mtime,
			Metadata: map[string]string{sourceIDKey: id}}
	}
	p := recheckPipeline(dir, entries...)
	p.config.ArchiverWorkers, p.config.Quiet = 8, true
	p.recheckStored(context.Background(), newSMBMounts())
	if _, ok := p.resumeIdx.storedChunkFor(files); !ok {
		b.Fatal("the chunk isn't taken as stored")
	}
	b.ResetTimer()
	for range b.N {
		if !p.stillAsReread(context.Background(), files) {
			b.Fatal("the unchanged chunk isn't skipped")
		}
	}
}
