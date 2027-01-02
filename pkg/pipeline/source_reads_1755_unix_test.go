//go:build unix

package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/detection"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDedup_ReadsTheFileTheScanFound pins #1755 for --enable-dedup. The scan
// hashed each file by path, after the walk: a link swapped in for b.txt was
// followed, so a file outside the tree whose content a.txt has was recorded
// as a duplicate of a.txt (a confirmation oracle for its content), and a FIFO
// swapped in hung the scan. The hash now reads the file as the archiver does,
// and one it refuses is uploaded (and refused there) instead.
func TestDedup_ReadsTheFileTheScanFound(t *testing.T) {
	for _, tc := range []struct {
		name string
		swap func(t *testing.T, path, outside string)
	}{
		{"a link to a file outside the tree", func(t *testing.T, path, outside string) {
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Symlink(outside, path))
		}},
		{"a FIFO", func(t *testing.T, path, _ string) {
			require.NoError(t, os.Remove(path))
			require.NoError(t, unix.Mkfifo(path, 0o600))
			// Unblock a read that opened it, so the test can end.
			t.Cleanup(func() {
				if f, err := os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
					_ = f.Close()
				}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			outside := filepath.Join(t.TempDir(), "secret")
			write1732(t, outside, content1755)
			write1732(t, filepath.Join(src, "a.txt"), content1755)
			write1732(t, filepath.Join(src, "b.txt"), "cargoship-test 1755 b\n")

			swapped := false
			sent, idx, said := dedupScan1755(t, src, func(path string) {
				if !swapped && filepath.Base(path) == "b.txt" {
					swapped = true
					tc.swap(t, path, outside)
				}
			})
			require.True(t, swapped, "the walk visits b.txt")
			assert.Zero(t, idx.GetStats().DuplicateFiles, "b.txt isn't a duplicate of a.txt: what it is now wasn't read")
			assert.True(t, sent["a.txt"])
			assert.True(t, sent["b.txt"], "a file the hash can't read is uploaded, and the archiver refuses it: %s", said)
			assert.Contains(t, said, "Deduplication hash error for "+filepath.Join(src, "b.txt"))
		})
	}
}

// TestDedup_RecordsADuplicatesModeFromTheFileHashed pins that a duplicate's
// mode (#1431) still comes through #1755's open: from the file hashed.
func TestDedup_RecordsADuplicatesModeFromTheFileHashed(t *testing.T) {
	src := t.TempDir()
	write1732(t, filepath.Join(src, "a.txt"), content1755)
	write1732(t, filepath.Join(src, "b.txt"), content1755)
	require.NoError(t, os.Chmod(filepath.Join(src, "b.txt"), 0o640))
	idx := manifest.NewFileDeduplicationIndex()
	builder, err := manifest.NewBuilder("u-1755", src, "b", "p", "r")
	require.NoError(t, err)
	p := &Pipeline{config: &PipelineConfig{SourcePath: src}, dedupEnabled: true, dedupIndex: idx, manifestBuilder: builder}
	s := &ScannerStage{config: &ScannerConfig{RootPath: src}, pipeline: p}
	files := []chunking.File{{Path: filepath.Join(src, "a.txt")}, {Path: filepath.Join(src, "b.txt")}}
	var unique []chunking.File
	_ = captureStderr(t, func() { unique = s.filterDuplicates(context.Background(), files) })
	require.Len(t, unique, 1)
	assert.Equal(t, 1, int(idx.GetStats().DuplicateFiles))
	m := builder.Build()
	require.Len(t, m.Files, 1, "the duplicate is recorded")
	require.NotNil(t, m.Files[0].Mode)
	assert.Equal(t, uint32(0o640), uint32(*m.Files[0].Mode))
}

// TestIncremental_HashReadsTheFileTheScanFound pins #1755 for `upload
// --incremental`. A same-size file was hashed by path, so a link swapped in
// for it was followed: the comparison said whether the link's target had the
// file's old content (a skip if it did). The hash now refuses the link, and
// the file is uploaded, where the scan skips it as a link.
func TestIncremental_HashReadsTheFileTheScanFound(t *testing.T) {
	src := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	write1732(t, outside, content1755)
	b := filepath.Join(src, "b.txt")
	write1732(t, b, content1755)
	hash, err := manifest.ComputeContentHash(b)
	require.NoError(t, err)
	prev := &manifest.Manifest{UploadID: "u-1755", SourcePath: src, Files: []manifest.FileEntry{
		{Path: b, Size: int64(len(content1755)), ContentHash: hash, S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))}}}

	require.NoError(t, os.Remove(b))
	require.NoError(t, os.Symlink(outside, b))
	sc, err := NewIncrementalScanner(prev, "")
	require.NoError(t, err)
	files, err := sc.FilterFiles(src)
	require.NoError(t, err)
	// #1818 review round 3: a link isn't stored, so it's kept out of the
	// change set, as not a regular file: its target isn't read and judged
	// unchanged.
	assert.Empty(t, files)
	assert.Zero(t, sc.Stats().FilesSkipped, "the link's target isn't read to compare it")
	assert.Equal(t, []NotRegularEntry{{Path: b, Mode: os.ModeSymlink, Tracked: true, Previous: prev.Files[0]}}, sc.NotRegular())
}

// TestEnrichWithMagika_SkipsAFileTheArchiverRefuses pins #1755 for magika,
// which opens each path it is given itself. A FIFO swapped in for a file
// after the scan held the run until magika's timeout, and a link had magika
// say its target's type. Neither is handed to magika now.
func TestEnrichWithMagika_SkipsAFileTheArchiverRefuses(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "magika")
	require.NoError(t, os.WriteFile(bin, []byte(fakeMagikaJSON), 0o755)) //nolint:gosec // an executable test fixture
	src := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	write1732(t, outside, content1755)
	// No extensions, so the scanner asks magika.
	names := []string{"plain", "link", "fifo", "renamed"}
	for _, name := range names {
		write1732(t, filepath.Join(src, name), "cargoship-test 1755 "+name+"\n")
	}
	scanned := map[string]string{}
	for _, name := range names {
		f, err := probeContainedSourceFile(src, filepath.Join(src, name), "", nil)
		require.NoError(t, err)
		id, err := openedIdentity(f, nil)
		require.NoError(t, f.Close())
		require.NoError(t, err)
		scanned[name] = id
	}
	// After the scan: link becomes a link out of the tree, fifo a FIFO.
	require.NoError(t, os.Remove(filepath.Join(src, "link")))
	require.NoError(t, os.Symlink(outside, filepath.Join(src, "link")))
	require.NoError(t, os.Remove(filepath.Join(src, "fifo")))
	require.NoError(t, unix.Mkfifo(filepath.Join(src, "fifo"), 0o600))
	// #1818 review round 1: and renamed another file, renamed over it.
	renameOver1818(t, filepath.Join(src, "renamed"), "cargoship-test 1818 renamed over\n")

	mc := config.MagikaConfig{Enabled: true, BinaryPath: bin, BatchSize: 100, Timeout: "30s"}
	det, err := detection.NewMagikaDetector(mc)
	require.NoError(t, err)
	s := &ScannerStage{config: &ScannerConfig{RootPath: src, MagikaConfig: &mc}, magikaDetector: det}
	var files []chunking.File
	for _, name := range names {
		files = append(files, chunking.File{Path: filepath.Join(src, name), Metadata: map[string]string{sourceIDKey: scanned[name]}})
	}
	files = s.enrichWithMagika(context.Background(), files)
	got := map[string]string{}
	for _, f := range files {
		got[filepath.Base(f.Path)] = f.Metadata["magika_type"]
	}
	assert.Equal(t, map[string]string{"plain": "python", "link": "", "fifo": "", "renamed": ""}, got,
		"only the file the scan found is handed to magika")
}

// unblockFIFO1818 opens the FIFO at path for writing when the test ends, so a
// read that opened it (the bug a test pins) returns and the test can end.
func unblockFIFO1818(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		if f, err := os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})
}

// TestIncremental_ALinkOrAFIFOIsNotStored pins #1818 review round 1 (N1)
// and round 3 (I1). With no hash recorded, the size and modification time
// were Stat's, which followed a link swapped in for the file: one whose
// target had the entry's size and modification time was judged unchanged
// and skipped, as was a FIFO with them. The archiver follows no link and
// reads no FIFO, so round 1 put either in the change set, where the scan
// skipped it, and a run with no other change failed "nothing to upload".
// Round 3 keeps it out of the set, and names it: the previous version's copy
// stands.
func TestIncremental_ALinkOrAFIFOIsNotStored(t *testing.T) {
	mtime := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		size int64
		mode os.FileMode
		swap func(t *testing.T, path string)
	}{
		{"a link whose target has the entry's size and modification time", int64(len(content1755)), os.ModeSymlink,
			func(t *testing.T, path string) {
				outside := filepath.Join(t.TempDir(), "secret")
				write1732(t, outside, content1755)
				require.NoError(t, os.Chtimes(outside, mtime, mtime))
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Symlink(outside, path))
			}},
		{"a FIFO with the entry's size and modification time", 0, os.ModeNamedPipe, func(t *testing.T, path string) {
			require.NoError(t, os.Remove(path))
			require.NoError(t, unix.Mkfifo(path, 0o600))
			unblockFIFO1818(t, path)
			require.NoError(t, os.Chtimes(path, mtime, mtime))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			b := filepath.Join(src, "b.txt")
			write1732(t, b, "")
			prev := &manifest.Manifest{UploadID: "u-1818", SourcePath: src, Files: []manifest.FileEntry{
				{Path: b, Size: tc.size, ModTime: mtime, S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))}}}
			tc.swap(t, b)
			sc, err := NewIncrementalScanner(prev, "")
			require.NoError(t, err)
			files, err := sc.FilterFiles(src)
			require.NoError(t, err)
			assert.Empty(t, files, "what is at b.txt now isn't stored")
			assert.Zero(t, sc.Stats().FilesSkipped, "nor judged unchanged")
			got := sc.NotRegular()
			assert.Equal(t, []NotRegularEntry{{Path: b, Mode: tc.mode, Tracked: true, Previous: prev.Files[0]}}, got)
			if len(got) == 1 {
				assert.Contains(t, got[0].Note(), "not stored; the previous version's copy stands")
			}
		})
	}
}

// TestIncremental_AFIFOAtAnEmptyFilesPathIsntRead pins #1818 review round 1
// (Q1): an empty file recorded with a hash passes the size check when a FIFO
// (size 0) is at its path, and the hash's open by path blocked on the FIFO,
// holding `upload --incremental` until a writer came. It returns at once now,
// with the FIFO kept out of the change set (round 3).
func TestIncremental_AFIFOAtAnEmptyFilesPathIsntRead(t *testing.T) {
	src := t.TempDir()
	b := filepath.Join(src, "b.txt")
	write1732(t, b, "")
	hash, err := manifest.ComputeContentHash(b)
	require.NoError(t, err)
	prev := &manifest.Manifest{UploadID: "u-1818", SourcePath: src, Files: []manifest.FileEntry{
		{Path: b, Size: 0, ContentHash: hash, S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	require.NoError(t, os.Remove(b))
	require.NoError(t, unix.Mkfifo(b, 0o600))
	unblockFIFO1818(t, b)

	sc, err := NewIncrementalScanner(prev, "")
	require.NoError(t, err)
	type result struct {
		files []string
		err   error
	}
	done := make(chan result, 1)
	go func() {
		files, err := sc.FilterFiles(src)
		done <- result{files, err}
	}()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		assert.Empty(t, r.files)
		assert.Equal(t, []NotRegularEntry{{Path: b, Mode: os.ModeNamedPipe, Tracked: true, Previous: prev.Files[0]}}, sc.NotRegular())
	case <-time.After(10 * time.Second):
		t.Fatal("FilterFiles didn't return: the hash read blocked on the FIFO")
	}
}

// TestCompressedAwareScan_DoesntReadAFIFOSwappedIn pins #1818 review round 1
// (N2): with compressed-aware chunking, the estimator sampled each file by
// path, after the walk, so a FIFO swapped in for one held the scan. The
// sample is read as the archiver reads the file now, and a FIFO is refused
// (and estimated at its raw size) at once.
func TestCompressedAwareScan_DoesntReadAFIFOSwappedIn(t *testing.T) {
	src := t.TempDir()
	// No extensions: the estimator samples each file.
	write1732(t, filepath.Join(src, "a"), "cargoship-test 1818 a\n")
	write1732(t, filepath.Join(src, "b"), "cargoship-test 1818 b\n")

	swapped := false
	cfg := &ScannerConfig{RootPath: src, Workers: 1, UseCompressedAwareChunking: true}
	sent, said := scanSwapping1818(t, cfg, nil, func(path string) {
		if !swapped && filepath.Base(path) == "b" {
			swapped = true
			require.NoError(t, os.Remove(path))
			require.NoError(t, unix.Mkfifo(path, 0o600))
			unblockFIFO1818(t, path)
		}
	})
	require.True(t, swapped, "the walk visits b")
	assert.True(t, sent["a"], said)
	assert.True(t, sent["b"], "the archiver refuses it: %s", said)
}
