package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRecheckStored_2369 pins #2369's re-read of what a resume would skip.
// A file rewritten at its size, with its mtime set back, was skipped on its
// size and mtime, and the resumed upload restored its old bytes. Where its
// entry records a checksum, the file is now re-read, and taken as stored
// only when its bytes still have it.
func TestRecheckStored_2369(t *testing.T) {
	old := []byte("cargoship-test 2369 the bytes the interrupted run stored\n")
	other := []byte("cargoship-test 2369 other bytes, the same length as those\n")[:len(old)]
	split := []byte("cargoship-test 2369 part0|part1 bytes of a split file\n")
	mtime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		// write writes the file at path, as the resume finds it.
		write func(t *testing.T, path string)
		// entry is the file's entry in the partial manifest.
		entry func(path string) manifest.FileEntry
		// read is whether the re-check reads the file; matched whether it
		// finds its bytes at the checksum.
		read, matched bool
		// skipped is whether the resume may take the file as stored.
		skipped bool
	}{
		{"unchanged", writeBytes(old), wholeEntry(old, sha256Hex(old)), true, true, true},
		{"rewritten at its size", writeBytes(other), wholeEntry(old, sha256Hex(old)), true, false, false},
		{"no checksum recorded (--no-file-checksums)", writeBytes(other), wholeEntry(old, ""), false, false, true},
		{"a size change isn't read", writeBytes(append(append([]byte{}, old...), 'x')), wholeEntry(old, sha256Hex(old)), false, false, false},
		{"gone", func(*testing.T, string) {}, wholeEntry(old, sha256Hex(old)), false, false, false},
		{"a duplicate isn't read", writeBytes(old), func(path string) manifest.FileEntry {
			e := wholeEntry(old, sha256Hex(old))(path)
			e.IsDuplicate = true
			return e
		}, false, false, false},
		{"a split part, unchanged", writeBytes(split), partEntry(split, 6, 0, 20), true, true, true},
		{"a split part, changed outside it", func(t *testing.T, path string) {
			b := append([]byte{}, split...)
			b[30] ^= 0xff
			writeBytes(b)(t, path)
		}, partEntry(split, 6, 0, 20), true, true, true},
		{"a split part, changed inside it", func(t *testing.T, path string) {
			b := append([]byte{}, split...)
			b[22] ^= 0xff
			writeBytes(b)(t, path)
		}, partEntry(split, 6, 0, 20), true, false, false},
		{"a split part past the file's end", writeBytes(split[:15]), partEntry(split, 6, 0, 20), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "f.dat")
			tc.write(t, path)
			if _, err := os.Stat(path); err == nil {
				require.NoError(t, os.Chtimes(path, mtime, mtime))
			}
			e := tc.entry(filepath.ToSlash(path))
			e.ModTime = mtime
			p := recheckPipeline(dir, e)

			out := captureStdout2004(t, func() { p.recheckStored(context.Background(), newSMBMounts()) })
			key := chunkFileKey(e.Path, e.PartIndex)
			assert.Equal(t, tc.matched, p.resumeIdx.matched[key], "matched")
			if tc.read {
				assert.Contains(t, out, "Re-read 1 file (", "it says what it read")
				if tc.matched {
					assert.Contains(t, out, "none changed")
				} else {
					assert.Contains(t, out, "1 changed, which this run stores again")
				}
			} else {
				assert.Empty(t, out, "it read nothing, and says nothing")
			}

			f := chunking.File{Path: e.Path, Size: e.Size, ModTime: mtime, Offset: e.Offset, Length: e.Length,
				PartIndex: e.PartIndex, TotalParts: e.TotalParts}
			_, ok := p.resumeIdx.storedChunkFor([]chunking.File{f})
			assert.Equal(t, tc.skipped, ok, "the resume skips its stored chunk")
		})
	}
}

// TestRecheckStored_DirectFile_2369 is #2369 for a direct-mode file, which
// storedDirectFile judges.
func TestRecheckStored_DirectFile_2369(t *testing.T) {
	old := []byte("cargoship-test 2369 a direct file's stored bytes\n")
	other := []byte("cargoship-test 2369 a direct file rewritten, same len\n")[:len(old)]
	mtime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		now     []byte
		skipped bool
	}{
		{"unchanged", old, true},
		{"rewritten at its size", other, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "f.dat")
			writeBytes(tc.now)(t, path)
			require.NoError(t, os.Chtimes(path, mtime, mtime))
			key := "p/uploads/u/files/f.dat"
			mode := uint32(0o600)
			e := manifest.FileEntry{Path: filepath.ToSlash(path), Size: int64(len(old)), ModTime: mtime, S3Key: key,
				Checksum: sha256Hex(old), Mode: &mode}
			p := recheckPipeline(dir, e)
			p.config.Quiet = true
			p.recheckStored(context.Background(), newSMBMounts())
			_, ok := p.resumeIdx.storedDirectFile(chunking.File{Path: e.Path, Size: e.Size, ModTime: mtime}, key)
			assert.Equal(t, tc.skipped, ok)
		})
	}
}

// TestRecheckStored_StoppedReadsNothing_2369: a resume stopped before it
// re-reads a file takes none as stored; it never skips one it didn't check.
func TestRecheckStored_StoppedReadsNothing_2369(t *testing.T) {
	old := []byte("cargoship-test 2369 stopped\n")
	dir := t.TempDir()
	path := filepath.Join(dir, "f.dat")
	writeBytes(old)(t, path)
	e := wholeEntry(old, sha256Hex(old))(filepath.ToSlash(path))
	p := recheckPipeline(dir, e)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := captureStdout2004(t, func() { p.recheckStored(ctx, newSMBMounts()) })
	assert.Empty(t, out)
	assert.False(t, p.resumeIdx.unchanged(e))
}

// TestRecheckStored_ReadsInParallel_2369 checks that the re-read covers every
// checksummed entry, with fewer readers than files, and counts each once.
func TestRecheckStored_ReadsInParallel_2369(t *testing.T) {
	dir := t.TempDir()
	var entries []manifest.FileEntry
	var size int64
	for i := range 50 {
		b := []byte("cargoship-test 2369 parallel " + string(rune('a'+i%26)) + "\n")
		path := filepath.Join(dir, "f"+string(rune('a'+i/26))+string(rune('a'+i%26))+".dat")
		writeBytes(b)(t, path)
		entries = append(entries, wholeEntry(b, sha256Hex(b))(filepath.ToSlash(path)))
		size += int64(len(b))
	}
	p := recheckPipeline(dir, entries...)
	p.config.ArchiverWorkers = 4
	out := captureStdout2004(t, func() { p.recheckStored(context.Background(), newSMBMounts()) })
	assert.Contains(t, out, "Re-read 50 files ("+sweptBytes(size)+")")
	assert.Contains(t, out, "none changed")
	for _, e := range entries {
		assert.True(t, p.resumeIdx.unchanged(e), e.Path)
	}
}

func writeBytes(b []byte) func(t *testing.T, path string) {
	return func(t *testing.T, path string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, b, 0o600))
	}
}

// wholeEntry is the entry of a whole file stored in chunk-1 with the bytes
// b and the checksum sum.
func wholeEntry(b []byte, sum string) func(path string) manifest.FileEntry {
	return func(path string) manifest.FileEntry {
		return manifest.FileEntry{Path: path, Size: int64(len(b)), S3Key: "uploads/u/shard-0/chunk-1.tar.zst",
			Checksum: sum}
	}
}

// partEntry is the entry of the part of b at [off, off+n), part index of
// total parts, stored in chunk-1.
func partEntry(b []byte, n int64, part int, off int64) func(path string) manifest.FileEntry {
	return func(path string) manifest.FileEntry {
		return manifest.FileEntry{Path: path, Size: n, Offset: off, Length: n, PartIndex: part, TotalParts: 2,
			S3Key: "uploads/u/shard-0/chunk-1.tar.zst", Checksum: sha256Hex(b[off : off+n])}
	}
}

// recheckPipeline is a resumed pipeline whose stored state is entries, in
// chunk-1, over the source dir.
func recheckPipeline(dir string, entries ...manifest.FileEntry) *Pipeline {
	m := &manifest.Manifest{Files: entries, Chunks: []manifest.ChunkEntry{{ID: 1,
		S3Key: "uploads/u/shard-0/chunk-1.tar.zst", UploadedAt: time.Now()}}}
	return &Pipeline{config: &PipelineConfig{SourcePath: dir, ArchiverWorkers: 2, ResumeMode: true},
		resumeIdx: newResumeIndex(m)}
}

// BenchmarkRecheckStored_2369 measures #2369's re-read on a resume of many
// small files: what the interrupted run stored, files of size bytes each,
// read with the default 8 archive workers. The files are in the page cache,
// as they are just written, so it measures the open, stat and hash, not the
// disk.
func BenchmarkRecheckStored_2369(b *testing.B) {
	for _, bc := range []struct {
		name  string
		files int
		size  int
	}{
		{"10000x4KiB", 10000, 4 << 10},
		{"1000x1MiB", 1000, 1 << 20},
	} {
		b.Run(bc.name, func(b *testing.B) {
			dir := b.TempDir()
			entries := make([]manifest.FileEntry, bc.files)
			buf := make([]byte, bc.size)
			for i := range entries {
				buf[0], buf[1], buf[2] = byte(i), byte(i>>8), byte(i>>16)
				path := filepath.Join(dir, "f"+strconv.Itoa(i)+".dat")
				if err := os.WriteFile(path, buf, 0o600); err != nil {
					b.Fatal(err)
				}
				entries[i] = wholeEntry(buf, sha256Hex(buf))(filepath.ToSlash(path))
			}
			p := recheckPipeline(dir, entries...)
			p.config.ArchiverWorkers, p.config.Quiet = 8, true
			b.SetBytes(int64(bc.files * bc.size))
			b.ResetTimer()
			for range b.N {
				p.recheckStored(context.Background(), newSMBMounts())
			}
			b.StopTimer()
			if !p.resumeIdx.unchanged(entries[0]) {
				b.Fatal("the re-read found an unchanged file changed")
			}
		})
	}
}
