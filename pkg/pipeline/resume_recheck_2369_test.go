package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
		// after, when set, changes the file once it is written at mtime.
		after func(t *testing.T, path string)
	}{
		{"unchanged", writeBytes(old), wholeEntry(old, sha256Hex(old)), true, true, true, nil},
		{"rewritten at its size", writeBytes(other), wholeEntry(old, sha256Hex(old)), true, false, false, nil},
		{"no checksum recorded (--no-file-checksums)", writeBytes(other), wholeEntry(old, ""), false, false, true, nil},
		{"a size change isn't read", writeBytes(append(append([]byte{}, old...), 'x')), wholeEntry(old, sha256Hex(old)), false, false, false, nil},
		// #2369 review: nor is an mtime change, which the resume stores again
		// anyway, and it isn't counted as changed by the re-read.
		{"an mtime change isn't read", writeBytes(other), wholeEntry(old, sha256Hex(old)), false, false, false,
			func(t *testing.T, path string) {
				require.NoError(t, os.Chtimes(path, mtime, mtime.Add(time.Second)))
			}},
		{"gone", func(*testing.T, string) {}, wholeEntry(old, sha256Hex(old)), false, false, false, nil},
		{"a duplicate isn't read", writeBytes(old), func(path string) manifest.FileEntry {
			e := wholeEntry(old, sha256Hex(old))(path)
			e.IsDuplicate = true
			return e
		}, false, false, false, nil},
		{"a split part, unchanged", writeBytes(split), partEntry(split, 6, 0, 20), true, true, true, nil},
		{"a split part, changed outside it", func(t *testing.T, path string) {
			b := append([]byte{}, split...)
			b[30] ^= 0xff
			writeBytes(b)(t, path)
		}, partEntry(split, 6, 0, 20), true, true, true, nil},
		{"a split part, changed inside it", func(t *testing.T, path string) {
			b := append([]byte{}, split...)
			b[22] ^= 0xff
			writeBytes(b)(t, path)
		}, partEntry(split, 6, 0, 20), true, false, false, nil},
		{"a split part past the file's end", writeBytes(split[:15]), partEntry(split, 6, 0, 20), false, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "f.dat")
			tc.write(t, path)
			id := ""
			if _, err := os.Stat(path); err == nil {
				require.NoError(t, os.Chtimes(path, mtime, mtime))
				if tc.after != nil {
					tc.after(t, path)
				}
				id = identityOf(t, path)
			}
			e := tc.entry(filepath.ToSlash(path))
			e.ModTime = mtime
			p := recheckPipeline(dir, e)

			out := captureStdout2004(t, func() { p.recheckStored(context.Background(), newSMBMounts()) })
			key := chunkFileKey(e.Path, e.PartIndex)
			_, matched := p.resumeIdx.matched[key]
			assert.Equal(t, tc.matched, matched, "matched")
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
				PartIndex: e.PartIndex, TotalParts: e.TotalParts, Metadata: map[string]string{sourceIDKey: id}}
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
				Checksum: sha256Hex(old), Mode: &mode, ObjectETag: "e"}
			p := recheckPipeline(dir, e)
			p.config.Quiet = true
			p.recheckStored(context.Background(), newSMBMounts())
			_, ok := p.resumeIdx.storedDirectFile(chunking.File{Path: e.Path, Size: e.Size, ModTime: mtime,
				Metadata: map[string]string{sourceIDKey: identityOf(t, path)}}, key)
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
	e.ModTime = statOf(t, path).ModTime()
	p := recheckPipeline(dir, e)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := captureStdout2004(t, func() { p.recheckStored(ctx, newSMBMounts()) })
	assert.Empty(t, out, "a re-read cut short says nothing, and certainly not \"none changed\"")
	assert.False(t, p.resumeIdx.unchanged(e, identityOf(t, path)))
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
		e := wholeEntry(b, sha256Hex(b))(filepath.ToSlash(path))
		e.ModTime = statOf(t, path).ModTime()
		entries = append(entries, e)
		size += int64(len(b))
	}
	p := recheckPipeline(dir, entries...)
	p.config.ArchiverWorkers = 4
	out := captureStdout2004(t, func() { p.recheckStored(context.Background(), newSMBMounts()) })
	assert.Contains(t, out, "Re-read 50 files ("+sweptBytes(size)+")")
	assert.Contains(t, out, "none changed")
	for _, e := range entries {
		assert.True(t, p.resumeIdx.unchanged(e, identityOf(t, filepath.FromSlash(e.Path))), e.Path)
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

// TestRecheckStored_WarnsOfFilesItCantRead_2369 pins the #2369 review's
// first nit: a stored file the re-read can't open was dropped without a
// word, and the resume stored it again, or failed on it. The run now warns,
// naming it, and stores it again rather than trusting it.
func TestRecheckStored_WarnsOfFilesItCantRead_2369(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file mode that denies the owner's read")
	}
	old := []byte("cargoship-test 2369 unreadable\n")
	dir := t.TempDir()
	var entries []manifest.FileEntry
	for _, name := range []string{"ok.dat", "locked.dat"} {
		path := filepath.Join(dir, name)
		writeBytes(old)(t, path)
		e := wholeEntry(old, sha256Hex(old))(filepath.ToSlash(path))
		e.ModTime = statOf(t, path).ModTime()
		entries = append(entries, e)
	}
	locked := filepath.Join(dir, "locked.dat")
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })
	p := recheckPipeline(dir, entries...)
	var out string
	errOut := captureStderr(t, func() {
		out = captureStdout2004(t, func() { p.recheckStored(context.Background(), newSMBMounts()) })
	})
	assert.Contains(t, errOut, "Could not re-read 1 file the interrupted run stored")
	assert.Contains(t, errOut, fmt.Sprintf("%q", filepath.ToSlash(locked)))
	assert.Contains(t, errOut, "permission denied")
	assert.Contains(t, errOut, "so this run stores it again instead of trusting it")
	assert.Contains(t, out, "Re-read 1 file (", "the readable one is read")
	_, ok := p.resumeIdx.matched[chunkFileKey(entries[1].Path, 0)]
	assert.False(t, ok, "the file it couldn't read isn't taken as stored")
}

// TestRecheckStored_SaysALongReReadIsStarting_2369 pins the #2369 review's
// fourth nit: a long re-read said nothing until it ended.
func TestRecheckStored_SaysALongReReadIsStarting_2369(t *testing.T) {
	dir := t.TempDir()
	entries := make([]manifest.FileEntry, recheckAnnounceFiles)
	for i := range entries {
		// Gone since: counted, and not read.
		entries[i] = wholeEntry([]byte("x"), sha256Hex([]byte("x")))(filepath.ToSlash(filepath.Join(dir, fmt.Sprintf("gone%05d", i))))
	}
	p := recheckPipeline(dir, entries...)
	out := captureStdout2004(t, func() { p.recheckStored(context.Background(), newSMBMounts()) })
	assert.Contains(t, out, fmt.Sprintf("🔎 Re-reading %d files (%s) the interrupted run stored", recheckAnnounceFiles,
		sweptBytes(int64(recheckAnnounceFiles))))
	assert.NotContains(t, out, "Re-read ", "it read none of them")
}
