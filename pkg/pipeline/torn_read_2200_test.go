package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/ioutils"
)

// tornSize is the size of the file the #2200 tests rewrite in place, and
// tornAt how far into it the rewrite lands.
const (
	tornSize = 2 << 20
	tornAt   = 1 << 20
)

// rewriteInPlace rewrites the file at path in place to size bytes of b: the
// same inode and the same size, as a database or a VM image is written. It then
// sets the file's modification time to mtime.
func rewriteInPlace(path string, b byte, size int, mtime time.Time) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{b}, size), 0); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chtimes(path, mtime, mtime)
}

// waitForCtimeTick returns once the clock the file system stamps status change
// times from has moved past path's, so that a change to path now gives it a
// later one. Linux stamps them from a coarse clock, whose tick is up to 10 ms.
func waitForCtimeTick(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	was := statusChangeTime(info)
	require.False(t, was.IsZero())
	probe := filepath.Join(filepath.Dir(path), "ctime-probe")
	defer func() { _ = os.Remove(probe) }()
	for deadline := time.Now().Add(10 * time.Second); ; {
		require.NoError(t, os.WriteFile(probe, nil, 0o600))
		pi, err := os.Stat(probe)
		require.NoError(t, err)
		if statusChangeTime(pi).After(was) {
			return
		}
		require.True(t, time.Now().Before(deadline), "the file system's clock didn't move past %s", was)
		time.Sleep(time.Millisecond)
	}
}

// rewriteAfter is an io.Writer that passes writes on to w and, once more than at
// bytes have gone through it, calls fn, once. Under the tar writer it rewrites
// a file while the streaming path is copying it.
type rewriteAfter struct {
	w     io.Writer
	at    int64
	n     int64
	fn    func()
	fired bool
}

func (r *rewriteAfter) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	r.n += int64(n)
	if !r.fired && r.n > r.at {
		r.fired = true
		r.fn()
	}
	return n, err
}

// streamArchive is a tar writer and framer for the streaming path's copy modes,
// with hook between the tar writer and what counts its bytes, and a way to read
// the finished tar back.
type streamArchive struct {
	tw     *tar.Writer
	fr     *framer
	enc    *zstd.Encoder
	out    bytes.Buffer
	framed bool
}

func newStreamArchive(t *testing.T, framed bool, hook *rewriteAfter) *streamArchive {
	t.Helper()
	a := &streamArchive{framed: framed}
	if !framed {
		cwU := &countingWriter{w: &a.out}
		hook.w = cwU
		a.tw = tar.NewWriter(hook)
		a.fr = &framer{tw: a.tw, cwU: cwU}
		return a
	}
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	a.enc = enc
	cwC := &countingWriter{w: &a.out, h: sha256.New()}
	enc.Reset(cwC)
	cwU := &countingWriter{w: enc}
	hook.w = cwU
	a.tw = tar.NewWriter(hook)
	a.fr = &framer{tw: a.tw, encoder: enc, cwU: cwU, cwC: cwC, frameSize: 256 << 10}
	require.True(t, a.fr.active())
	return a
}

// members closes the archive and returns its members' contents by name.
func (a *streamArchive) members(t *testing.T) map[string][]byte {
	t.Helper()
	require.NoError(t, a.tw.Close())
	var r io.Reader = &a.out
	if a.framed {
		require.NoError(t, a.enc.Close())
		dec, err := zstd.NewReader(&a.out)
		require.NoError(t, err)
		defer dec.Close()
		r = dec
	}
	got := map[string][]byte{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return got
		}
		require.NoError(t, err)
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		got[hdr.Name] = data
	}
}

// runsOf describes data as its runs of equal bytes, as "1048576×A 1048576×B".
func runsOf(data []byte) string {
	var b bytes.Buffer
	for i := 0; i < len(data); {
		j := i
		for j < len(data) && data[j] == data[i] {
			j++
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(strconv.Itoa(j-i) + "×" + string(data[i]))
		i = j
	}
	return b.String()
}

// TestArchive_StreamingPathRefusesAFileRewrittenWhileItIsCopied pins #2200 for
// the streaming path (a chunk of fewer than 3 files), in each of its three copy
// modes: the platform zero-copy copy, the checksumming copy, and the framed
// copy. A file rewritten in place while it is copied (the same size, a newer
// modification time) was stored as a torn copy, its first half the old bytes
// and its second half the new, recorded with the old modification time and,
// with checksums on, the torn bytes' checksum, so `verify --deep` passed it.
// The copy now stats the open file again when it ends, and a file that changed
// fails, as a file that shrank does (#910): the tar member is already written,
// so it can't be read again. Nothing is recorded for it. A file that doesn't
// change archives as before.
func TestArchive_StreamingPathRefusesAFileRewrittenWhileItIsCopied(t *testing.T) {
	for _, mode := range []struct {
		name      string
		checksums bool
		framed    bool
	}{
		{"zero-copy", false, false},
		{"checksums", true, false},
		{"framed", true, true},
	} {
		for _, change := range []struct {
			name             string
			rewrite, setBack bool
		}{
			{"unchanged", false, false},
			{"rewritten in place mid-copy", true, false},
			// Only the status change time tells: a writer set the
			// modification time back.
			{"rewritten in place mid-copy, its modification time set back", true, true},
		} {
			rewrite := change.rewrite
			t.Run(mode.name+", "+change.name, func(t *testing.T) {
				if change.setBack && runtime.GOOS == "windows" {
					t.Skip("Windows' stat gives no status change time (statusChangeTime)")
				}
				dir := t.TempDir()
				path := filepath.Join(dir, "db.img")
				old := bytes.Repeat([]byte("A"), tornSize)
				require.NoError(t, os.WriteFile(path, old, 0o600))
				scanned := time.Now().Add(-time.Hour).Truncate(time.Second)
				require.NoError(t, os.Chtimes(path, scanned, scanned))
				file := chunking.File{Path: path, Size: tornSize, ModTime: scanned}

				stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, SourcePath: dir, FileChecksums: mode.checksums},
					make(chan *Job), make(chan *Job))
				require.NoError(t, err)
				defer func() { _ = stage.Stop() }()

				rewritten := scanned.Add(time.Hour)
				if change.setBack {
					rewritten = scanned
					waitForCtimeTick(t, path)
				}
				hook := &rewriteAfter{at: tornAt, fn: func() {
					if rewrite {
						require.NoError(t, rewriteInPlace(path, 'B', tornSize, rewritten))
					}
				}}
				a := newStreamArchive(t, mode.framed, hook)
				job := &Job{Chunk: chunking.Chunk{Files: []chunking.File{file}}, Metadata: map[string]string{}}

				n, err := stage.addFileToArchiveWithMetadata(context.Background(), a.tw, a.fr, job, file)
				require.True(t, hook.fired, "the copy passed the rewrite's mark")
				if !rewrite {
					require.NoError(t, err)
					assert.Equal(t, int64(tornSize), n)
					assert.Equal(t, old, a.members(t)[filepath.ToSlash(path)], "an unchanged file archives whole")
					if mode.checksums {
						assert.Equal(t, sha256Hex(old), job.FileChecksums()[path])
					}
					assert.Empty(t, job.archived, "an unchanged file keeps the scan's size and modification time")
					return
				}
				if err == nil {
					stored := a.members(t)[filepath.ToSlash(path)]
					bound := job.boundFiles()[0]
					t.Fatalf("a file rewritten while it was copied was archived: the member holds %s, recorded as "+
						"modified %s (it was rewritten at %s), checksum %q (the torn bytes' is %q)",
						runsOf(stored), bound.ModTime.Format(time.RFC3339), rewritten.Format(time.RFC3339),
						job.FileChecksums()[path], sha256Hex(stored))
				}
				t.Log(err)
				assert.ErrorContains(t, err, path+" changed while it was being archived")
				assert.ErrorContains(t, err, "upload it again")
				// #1766: the member is written whole, so the tar stays whole,
				// and the chunk leaves the file out, unlisted.
				assert.Equal(t, int64(tornSize), n)
				sk, left := skipWhole(file, err)
				assert.True(t, left, "the chunk leaves the file out")
				assert.Equal(t, SkipChanged, sk.Reason)
				assert.Empty(t, job.FileChecksums(), "no checksum is recorded for bytes that weren't stored")
				assert.Empty(t, job.FileContentHashes())
				assert.Empty(t, job.archived, "nor a size or modification time")
			})
		}
	}
}

// rewriteAfterRead is an io.Reader that reads from r and, once at bytes have
// been read through it, calls fn, once, before it reads on: as readHook it
// rewrites a file while the parallel path reads it.
type rewriteAfterRead struct {
	r     io.Reader
	at    int64
	n     int64
	fn    func()
	fired bool
}

func (r *rewriteAfterRead) Read(p []byte) (int, error) {
	if !r.fired && r.n >= r.at {
		r.fired = true
		r.fn()
	}
	if !r.fired && int64(len(p)) > r.at-r.n {
		p = p[:r.at-r.n]
	}
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

// midReadRewriter is a readHook that rewrites path in place, to the same size,
// once tornAt bytes of it have been read: on its first read, or on every read
// when every is set. Each rewrite is to the other of B and A, an hour later.
type midReadRewriter struct {
	t     *testing.T
	path  string
	size  int
	every bool
	mtime time.Time // the last rewrite's

	mu    sync.Mutex
	reads int
}

func (m *midReadRewriter) hook(path string, r io.Reader) io.Reader {
	if path != m.path {
		return r
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	if m.reads > 1 && !m.every {
		return r
	}
	b := byte('B')
	if m.reads%2 == 0 {
		b = 'A'
	}
	return &rewriteAfterRead{r: r, at: tornAt, fn: func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.mtime = m.mtime.Add(time.Hour)
		// On a reader's goroutine: assert, as require's FailNow must run on
		// the test's (#1834).
		assert.NoError(m.t, rewriteInPlace(m.path, b, m.size, m.mtime))
	}}
}

func (m *midReadRewriter) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads
}

// archiveParallel runs the parallel path (a chunk of 3 or more files) over
// files with hook as the stage's readHook, and returns the job, the tar's
// members by name, and the error.
func archiveParallel(t *testing.T, dir string, files []chunking.File, hook func(string, io.Reader) io.Reader) (*Job, map[string][]byte, error) {
	t.Helper()
	require.GreaterOrEqual(t, len(files), 3, "the parallel path")
	stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, SourcePath: dir, FileChecksums: true},
		make(chan *Job), make(chan *Job))
	require.NoError(t, err)
	defer func() { _ = stage.Stop() }()
	stage.readHook = hook

	var buf bytes.Buffer
	cwU := &countingWriter{w: &buf}
	tw := tar.NewWriter(cwU)
	job := &Job{Chunk: chunking.Chunk{Files: files}, Metadata: map[string]string{}}
	var total int64
	if err := stage.addFilesWithParallelIO(context.Background(), tw, &framer{tw: tw, cwU: cwU}, job, files, &total); err != nil {
		return job, nil, err
	}
	require.NoError(t, tw.Close())
	got := map[string][]byte{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return job, got, nil
		}
		require.NoError(t, err)
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		got[hdr.Name] = data
	}
}

// parallelFiles writes, in dir, a.dat, db.img (size bytes of A) and c.dat
// and d.dat, all last modified at scanned, and returns them as the scan
// found them, db.img second.
func parallelFiles(t *testing.T, dir string, size int, scanned time.Time) []chunking.File {
	t.Helper()
	var files []chunking.File
	for _, name := range []string{"a.dat", "db.img", "c.dat", "d.dat"} {
		p := filepath.Join(dir, name)
		data := []byte("cargoship-test 2200 " + name)
		if name == "db.img" {
			data = bytes.Repeat([]byte("A"), size)
		}
		require.NoError(t, os.WriteFile(p, data, 0o600))
		require.NoError(t, os.Chtimes(p, scanned, scanned))
		files = append(files, chunking.File{Path: p, Size: int64(len(data)), ModTime: scanned})
	}
	return files
}

// TestArchive_ParallelPathRereadsAFileRewrittenWhileItIsRead pins #2200 for
// the parallel path (a chunk of 3 or more files), which reads each file into
// memory before writing it to the tar. A file rewritten in place while it was
// read was stored torn, recorded with the old modification time and the torn
// bytes' checksum. The read now stats the open file again when it ends, and
// a file that changed is read again, up to maxArchiveReads times in all: the
// tar holds the bytes of the last read, and the manifest records that read's
// size, modification time and checksum. A file that changes on every read
// fails its chunk, saying so. An unchanged file is read once, as before.
func TestArchive_ParallelPathRereadsAFileRewrittenWhileItIsRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rewrite bool
		every   bool
	}{
		{"unchanged", false, false},
		{"rewritten in place mid-read, once", true, false},
		{"rewritten in place on every read", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scanned := time.Now().Add(-time.Hour).Truncate(time.Second)
			files := parallelFiles(t, dir, tornSize, scanned)
			db := files[1].Path
			m := &midReadRewriter{t: t, path: db, size: tornSize, every: tc.every, mtime: scanned}
			hook := m.hook
			if !tc.rewrite {
				hook = func(path string, r io.Reader) io.Reader {
					if path == db {
						m.mu.Lock()
						m.reads++
						m.mu.Unlock()
					}
					return r
				}
			}

			job, got, err := archiveParallel(t, dir, files, hook)
			if tc.every {
				// #1766: it can't be stored, so the chunk leaves it out and
				// holds the rest.
				require.NoError(t, err, "a file that changes on every read is left out")
				skipped := job.SkippedFiles()
				require.Len(t, skipped, 1)
				t.Log(skipped[0].Detail)
				assert.Equal(t, SkipChanged, skipped[0].Reason)
				assert.Contains(t, skipped[0].Detail, db+" changed while it was being archived, on each of its 3 reads")
				assert.Equal(t, maxArchiveReads, m.count(), "the reads are bounded")
				assert.NotContains(t, job.FileChecksums(), db)
				assert.NotContains(t, got, filepath.ToSlash(db), "nor is it in the tar")
				assert.Len(t, job.boundFiles(), len(files)-1, "the chunk binds the rest")
				return
			}
			require.NoError(t, err)
			stored := got[filepath.ToSlash(db)]
			bound := map[string]bool{}
			for _, f := range job.boundFiles() {
				if f.Path == db {
					bound[f.ModTime.Format(time.RFC3339)] = true
				}
			}
			if !tc.rewrite {
				assert.Equal(t, bytes.Repeat([]byte("A"), tornSize), stored)
				assert.Equal(t, 1, m.count(), "an unchanged file is read once")
				assert.Equal(t, sha256Hex(stored), job.FileChecksums()[db])
				assert.Empty(t, job.archived, "an unchanged file keeps the scan's size and modification time")
				return
			}
			want := bytes.Repeat([]byte("B"), tornSize)
			if !bytes.Equal(want, stored) || !bound[m.mtime.Format(time.RFC3339)] {
				t.Fatalf("a file rewritten while it was read was archived as the member %s, recorded as modified %v "+
					"(it was rewritten at %s), after %d read(s), checksum %q (the member's is %q)", runsOf(stored), bound,
					m.mtime.Format(time.RFC3339), m.count(), job.FileChecksums()[db], sha256Hex(stored))
			}
			assert.Equal(t, 2, m.count(), "read again once")
			assert.Equal(t, sha256Hex(want), job.FileChecksums()[db], "the checksum is the stored bytes'")
			assert.NotEmpty(t, job.FileContentHashes()[db])
			for _, f := range job.boundFiles() {
				if f.Path == db {
					assert.Equal(t, int64(tornSize), f.Size)
					assert.True(t, f.ModTime.Equal(m.mtime), "the modification time of the read stored")
				}
			}
			for _, f := range files {
				if f.Path != db {
					assert.Equal(t, []byte("cargoship-test 2200 "+filepath.Base(f.Path)), got[filepath.ToSlash(f.Path)])
				}
			}
		})
	}
}

// TestArchive_ParallelPathRefusesASplitPartRewrittenWhileItIsRead pins #2200
// for a split file's part on the parallel path: read through a memory map
// (#34), or, for a file too small to map, whole. A part can't be read again
// (its file's other parts are read at other times), so one whose file changed
// while it was read fails its chunk. File splitting is refused for a pipeline
// (#1628); this is the archiver's own check.
func TestArchive_ParallelPathRefusesASplitPartRewrittenWhileItIsRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int64 // the split file's
		rewrite bool
	}{
		{"memory-mapped, rewritten mid-read", 128 << 20, true},
		{"memory-mapped, unchanged", 128 << 20, false},
		{"read whole, rewritten mid-read", 4 << 20, true},
		{"read whole, unchanged", 4 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scanned := time.Now().Add(-time.Hour).Truncate(time.Second)
			files := parallelFiles(t, dir, tornSize, scanned)
			big := files[1].Path
			// A sparse file, its first tornSize bytes A.
			f, err := os.OpenFile(big, os.O_WRONLY, 0)
			require.NoError(t, err)
			require.NoError(t, f.Truncate(tc.size))
			require.NoError(t, f.Close())
			require.NoError(t, os.Chtimes(big, scanned, scanned))
			if tc.size >= 128<<20 {
				f, err := os.Open(big)
				require.NoError(t, err)
				mapped := ioutils.MmapSupported(f)
				require.NoError(t, f.Close())
				if !mapped {
					t.Skip("no memory map here")
				}
			}
			files[1] = chunking.File{Path: big, Size: tornSize, ModTime: scanned, Length: tornSize, TotalParts: 2}

			m := &midReadRewriter{t: t, path: big, size: tornSize, mtime: scanned}
			hook := m.hook
			if !tc.rewrite {
				hook = nil
			}
			job, got, err := archiveParallel(t, dir, files, hook)
			if !tc.rewrite {
				require.NoError(t, err)
				assert.Equal(t, bytes.Repeat([]byte("A"), tornSize), got[filepath.ToSlash(big)+".part0"])
				return
			}
			if err == nil {
				stored := got[filepath.ToSlash(big)+".part0"]
				t.Fatalf("a part rewritten while it was read was archived: the member holds %s, checksum %q",
					runsOf(stored), job.FileChecksums()[big+"#0"])
			}
			t.Log(err)
			assert.ErrorContains(t, err, big+" changed while it was being archived")
			assert.Equal(t, 1, m.count(), "a part isn't read again")
			assert.NotContains(t, job.FileChecksums(), big+"#0")
		})
	}
}
