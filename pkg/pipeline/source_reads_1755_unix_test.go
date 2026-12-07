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

// content1755 is the content a.txt holds, and the file outside the tree too.
const content1755 = "cargoship-test 1755: content known to whoever swaps the link\n"

// dedupScan1755 scans src with --enable-dedup's index, calling swap (if set)
// with each path the walk has visited, and returns the files the scan sent to
// be archived (by name), the index, and what the scan said on stderr. It
// fails if the scan doesn't finish in 10 seconds: a read that blocks on a
// FIFO doesn't.
func dedupScan1755(t *testing.T, src string, swap func(path string)) (map[string]bool, *manifest.FileDeduplicationIndex, string) {
	t.Helper()
	idx := manifest.NewFileDeduplicationIndex()
	p := &Pipeline{config: &PipelineConfig{SourcePath: src}, dedupEnabled: true, dedupIndex: idx}
	sent := map[string]bool{}
	done := make(chan struct{})
	var said string
	go func() {
		defer close(done)
		said = captureStderr(t, func() {
			output := make(chan *Job, 10)
			s, err := NewScannerStage(&ScannerConfig{RootPath: src, Workers: 1}, output, p)
			if !assert.NoError(t, err) {
				return
			}
			s.visited = swap
			if !assert.NoError(t, s.Start(context.Background())) {
				return
			}
			for job := range output {
				for _, f := range job.Chunk.Files {
					sent[filepath.Base(f.Path)] = true
				}
			}
			assert.NoError(t, s.Stop())
		})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the scan didn't finish: a read by path blocked on the FIFO swapped in")
	}
	return sent, idx, said
}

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
		{Path: b, Size: int64(len(content1755)), ContentHash: hash, S3Key: "k"}}}

	require.NoError(t, os.Remove(b))
	require.NoError(t, os.Symlink(outside, b))
	sc, err := NewIncrementalScanner(prev, "")
	require.NoError(t, err)
	files, err := sc.FilterFiles(src)
	require.NoError(t, err)
	assert.Equal(t, []string{"b.txt"}, files, "the link's target isn't read to compare it")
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
	for _, name := range []string{"plain", "link", "fifo"} {
		write1732(t, filepath.Join(src, name), "cargoship-test 1755 "+name+"\n")
	}
	scanned := map[string]string{}
	for name := range map[string]bool{"plain": true, "link": true, "fifo": true} {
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

	mc := config.MagikaConfig{Enabled: true, BinaryPath: bin, BatchSize: 100, Timeout: "30s"}
	det, err := detection.NewMagikaDetector(mc)
	require.NoError(t, err)
	s := &ScannerStage{config: &ScannerConfig{RootPath: src, MagikaConfig: &mc}, magikaDetector: det}
	var files []chunking.File
	for _, name := range []string{"plain", "link", "fifo"} {
		files = append(files, chunking.File{Path: filepath.Join(src, name), Metadata: map[string]string{sourceIDKey: scanned[name]}})
	}
	files = s.enrichWithMagika(context.Background(), files)
	got := map[string]string{}
	for _, f := range files {
		got[filepath.Base(f.Path)] = f.Metadata["magika_type"]
	}
	assert.Equal(t, map[string]string{"plain": "python", "link": "", "fifo": ""}, got,
		"only the file the scan found is handed to magika")
}
