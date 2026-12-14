package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// scanned1766 scans src with the scanner and returns the files it found, by
// base name, as the archiver gets them: with the identity the scan recorded.
func scanned1766(t *testing.T, src string) map[string]chunking.File {
	t.Helper()
	found := map[string]chunking.File{}
	_ = captureStderr(t, func() {
		output := make(chan *Job, 10)
		s, err := NewScannerStage(&ScannerConfig{RootPath: src, Workers: 1}, output, nil)
		require.NoError(t, err)
		require.NoError(t, s.Start(context.Background()))
		for job := range output {
			for _, f := range job.Chunk.Files {
				found[filepath.Base(f.Path)] = f
			}
		}
		require.NoError(t, s.Stop())
	})
	return found
}

// rewriteEveryRead is a readHook that rewrites path in place, to the same
// size with a newer modification time, as each read of it starts: a file
// that changes during every read.
func rewriteEveryRead(t *testing.T, path string, size int) func(string, io.Reader) io.Reader {
	mtime := time.Now().Add(-time.Hour)
	return func(p string, r io.Reader) io.Reader {
		if p != path {
			return r
		}
		return &rewriteAfterRead{r: r, at: 0, fn: func() {
			mtime = mtime.Add(time.Minute)
			// On a reader's goroutine: assert, not require (#1834).
			assert.NoError(t, rewriteInPlace(path, 'Z', size, mtime))
		}}
	}
}

// archiveChunk1766 archives files as one chunk, the parallel path for 3 or
// more and the streaming path for fewer, with hook as the stage's readHook,
// and returns the job, the tar's members by name, and the error.
func archiveChunk1766(t *testing.T, dir string, files []chunking.File, hook func(string, io.Reader) io.Reader) (*Job, map[string][]byte, error) {
	t.Helper()
	stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, SourcePath: dir, FileChecksums: true},
		make(chan *Job), make(chan *Job))
	require.NoError(t, err)
	defer func() { _ = stage.Stop() }()
	stage.readHook = hook

	var buf bytes.Buffer
	cwU := &countingWriter{w: &buf}
	tw := tar.NewWriter(cwU)
	job := &Job{Chunk: chunking.Chunk{Files: files, FileCount: len(files)}, Metadata: map[string]string{}}
	var total int64
	err = stage.addFilesWithParallelIO(context.Background(), tw, &framer{tw: tw, cwU: cwU}, job, files, &total)
	if err != nil {
		return job, nil, err
	}
	require.NoError(t, tw.Close(), "the tar is whole: a member left out is complete or absent")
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

// skippedReasons is files' reasons by base name.
func skippedReasons(files []SkippedFile) map[string]SkipReason {
	out := map[string]SkipReason{}
	for _, f := range files {
		out[filepath.Base(f.Path)] = f.Reason
	}
	return out
}

// TestArchive_LeavesOutFilesThatVanishAreReplacedOrChangeWhileRead pins
// #1766 in the archiver. A file that vanished after the scan, one another
// file was renamed over (an editor's or rsync's save), and one that changed
// while it was read (#2200: on each of its three reads, on the parallel path;
// during its one read, on the streaming path) each failed the chunk, and with
// it the run, so a busy share's every cycle failed. The chunk now leaves such
// a file out: it records nothing for it and doesn't bind it, and holds every
// other file. The tar stays whole: a member written before the change was
// found is complete, and the manifest doesn't name it.
func TestArchive_LeavesOutFilesThatVanishAreReplacedOrChangeWhileRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string // the chunk's, in order; keep*.dat are kept
		torn  string   // rewritten during each read
		gone  string   // deleted after the scan
		swap  string   // another file renamed over it after the scan
	}{
		{"parallel path", []string{"keep1.dat", "torn.img", "gone.dat", "swap.dat", "keep2.dat"}, "torn.img", "gone.dat", "swap.dat"},
		{"streaming path, changed while it was copied", []string{"torn.img", "keep1.dat"}, "torn.img", "", ""},
		{"streaming path, vanished", []string{"keep1.dat", "gone.dat"}, "", "gone.dat", ""},
		{"streaming path, replaced", []string{"swap.dat", "keep1.dat"}, "", "", "swap.dat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			content := map[string][]byte{}
			for _, name := range tc.files {
				data := []byte("cargoship-test 1766 " + name)
				if name == tc.torn {
					data = bytes.Repeat([]byte("A"), tornSize)
				}
				content[name] = data
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o600))
			}
			scan := scanned1766(t, dir)
			var files []chunking.File
			for _, name := range tc.files {
				f, ok := scan[name]
				require.True(t, ok, "the scan finds %s", name)
				files = append(files, f)
			}
			// After the scan, before the archive.
			if tc.gone != "" {
				require.NoError(t, os.Remove(filepath.Join(dir, tc.gone)))
			}
			if tc.swap != "" {
				renameOver1818(t, filepath.Join(dir, tc.swap), "cargoship-test 1766 renamed over")
			}
			var hook func(string, io.Reader) io.Reader
			if tc.torn != "" {
				hook = rewriteEveryRead(t, scan[tc.torn].Path, tornSize)
			}

			job, members, err := archiveChunk1766(t, dir, files, hook)
			require.NoError(t, err, "a file left out doesn't fail its chunk")

			want := map[string]SkipReason{}
			if tc.torn != "" {
				want[tc.torn] = SkipChanged
			}
			if tc.gone != "" {
				want[tc.gone] = SkipVanished
			}
			if tc.swap != "" {
				want[tc.swap] = SkipReplaced
			}
			assert.Equal(t, want, skippedReasons(job.SkippedFiles()))
			for _, sk := range job.SkippedFiles() {
				assert.NotEmpty(t, sk.Detail, "%s: says why", sk.Path)
			}

			var bound []string
			for _, f := range job.boundFiles() {
				bound = append(bound, filepath.Base(f.Path))
			}
			var kept []string
			for _, name := range tc.files {
				if _, left := want[name]; !left {
					kept = append(kept, name)
				}
			}
			sort.Strings(bound)
			sort.Strings(kept)
			assert.Equal(t, kept, bound, "the chunk binds only the files it kept")
			for _, name := range kept {
				p := scan[name].Path
				assert.Equal(t, content[name], members[filepath.ToSlash(p)], "%s is stored", name)
				assert.Equal(t, sha256Hex(content[name]), job.FileChecksums()[p], "%s's checksum is recorded", name)
			}
			for name := range want {
				p := scan[name].Path
				assert.NotContains(t, job.FileChecksums(), p, "nothing is recorded for %s", name)
				assert.NotContains(t, job.FileContentHashes(), p)
				assert.NotContains(t, job.FileArchiveOffsets(), p)
				assert.True(t, job.skippedFile(scan[name]))
			}
			assert.Equal(t, kept, slices.Sorted(func(yield func(string) bool) {
				for _, f := range job.keptFiles() {
					if !yield(filepath.Base(f.Path)) {
						return
					}
				}
			}))
		})
	}
}

// TestArchive_AChunkWhoseEveryFileIsLeftOutStoresNothing pins #1766 for a
// chunk that holds only files the run leaves out: its archive ends with an
// error, so its upload stores no object, which would hold no file the
// manifest names, or only bytes read while they changed. The job says so,
// for the uploader and the run, which count it as no chunk rather than fail.
func TestArchive_AChunkWhoseEveryFileIsLeftOutStoresNothing(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "gone.dat")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 1766 gone"), 0o600))
	file := scanned1766(t, src)["gone.dat"]
	require.NoError(t, os.Remove(path))

	archived, said := archive1711(t, src, file)
	assert.Empty(t, archived)
	assert.Contains(t, said, "every file of the chunk was left out")
	assert.Contains(t, said, "gone.dat", "it names the file")
}

// TestArchive_AChunkWhoseEveryFileIsLeftOutIsMarked is the job's side of
// TestArchive_AChunkWhoseEveryFileIsLeftOutStoresNothing.
func TestArchive_AChunkWhoseEveryFileIsLeftOutIsMarked(t *testing.T) {
	for _, n := range []int{1, 3} { // the streaming path, then the parallel
		src := t.TempDir()
		var files []chunking.File
		for i := 0; i < n; i++ {
			require.NoError(t, os.WriteFile(filepath.Join(src, string(rune('a'+i))+".dat"), []byte("cargoship-test 1766"), 0o600))
		}
		scan := scanned1766(t, src)
		for _, f := range scan {
			files = append(files, f)
			require.NoError(t, os.Remove(f.Path))
		}
		job, _, err := archiveChunk1766(t, src, files, nil)
		var none *everyFileSkippedError
		require.ErrorAs(t, err, &none, "%d file(s), all gone", n)
		assert.Len(t, job.SkippedFiles(), n)
		assert.Empty(t, job.boundFiles())
	}
}

// TestDirectUpload_LeavesOutFilesThatVanishOrAreReplaced pins #1766 for
// direct mode: a file deleted after the scan, or one another file was
// renamed over, failed the job and the run. It is left out: nothing is
// recorded for it, and nothing is sent.
func TestDirectUpload_LeavesOutFilesThatVanishOrAreReplaced(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string)
		want   SkipReason
	}{
		{"vanished", func(t *testing.T, path string) { require.NoError(t, os.Remove(path)) }, SkipVanished},
		{"replaced", func(t *testing.T, path string) { renameOver1818(t, path, "cargoship-test 1766 renamed over") }, SkipReplaced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			path := filepath.Join(src, "live.dat")
			require.NoError(t, os.WriteFile(path, []byte("cargoship-test 1766 direct"), 0o600))
			file := scanned1766(t, src)["live.dat"]
			tc.change(t, path)

			client := &changingS3Client{}
			b := &sentBytesBuilder{}
			job := runDirectJob(t, client, b, src, file)
			require.NoError(t, job.Error, "a file left out doesn't fail the job")
			skipped := job.SkippedFiles()
			require.Len(t, skipped, 1)
			assert.Equal(t, tc.want, skipped[0].Reason)
			assert.Equal(t, file.Path, skipped[0].Path)
			assert.NotEmpty(t, skipped[0].Detail)
			assert.Nil(t, skipped[0].object, "nothing was sent")
			assert.Zero(t, client.calls)
			assert.Zero(t, b.calls, "nothing is recorded for it")
		})
	}
}

// TestSkipFor_FailsTheRunForOtherErrors pins what #1766 doesn't leave out:
// a source root that is gone (a share that unmounted), a part of a split
// file, and any other read error still fail the run.
func TestSkipFor_FailsTheRunForOtherErrors(t *testing.T) {
	file := chunking.File{Path: "/src/a/b.dat"}
	gone := &os.PathError{Op: "open", Path: "/src/a/b.dat", Err: os.ErrNotExist}
	_, ok := skipFor(file, gone)
	assert.True(t, ok, "the file vanished")

	_, ok = skipFor(file, fmt.Errorf("open source root: %w", &os.PathError{Op: "open", Path: "/src", Err: os.ErrNotExist}))
	assert.False(t, ok, "the source root is gone: the run fails")
	_, ok = skipFor(file, &os.PathError{Op: "open", Path: "/src/a/b.dat", Err: os.ErrPermission})
	assert.False(t, ok, "permission denied fails the run")
	_, ok = skipWhole(chunking.File{Path: file.Path, TotalParts: 2}, gone)
	assert.False(t, ok, "a split file's part fails the run")
	_, ok = skipFor(file, nil)
	assert.False(t, ok)
}
