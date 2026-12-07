package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// content1755 is the content a.txt holds, and the file outside the tree too.
const content1755 = "cargoship-test 1755: content known to whoever swaps the link\n"

// scanSwapping1818 scans with cfg (and p, if set), calling swap (if set) with
// each path the walk has visited, and returns the files the scan sent to be
// archived (by name) and what the scan said on stderr. It fails if the scan
// doesn't finish in 10 seconds: a read that blocks on a FIFO doesn't.
func scanSwapping1818(t *testing.T, cfg *ScannerConfig, p *Pipeline, swap func(path string)) (map[string]bool, string) {
	t.Helper()
	sent := map[string]bool{}
	done := make(chan struct{})
	var said string
	go func() {
		defer close(done)
		said = captureStderr(t, func() {
			output := make(chan *Job, 10)
			s, err := NewScannerStage(cfg, output, p)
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
	return sent, said
}

// dedupScan1755 is scanSwapping1818 with --enable-dedup's index, which it
// returns too.
func dedupScan1755(t *testing.T, src string, swap func(path string)) (map[string]bool, *manifest.FileDeduplicationIndex, string) {
	t.Helper()
	idx := manifest.NewFileDeduplicationIndex()
	p := &Pipeline{config: &PipelineConfig{SourcePath: src}, dedupEnabled: true, dedupIndex: idx}
	sent, said := scanSwapping1818(t, &ScannerConfig{RootPath: src, Workers: 1}, p, swap)
	return sent, idx, said
}

// write1818 writes content to path.
func write1818(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// renameOver1818 renames a new file with content over path, as a rename
// does: path then names another file than it did.
func renameOver1818(t *testing.T, path, content string) {
	t.Helper()
	other := filepath.Join(t.TempDir(), filepath.Base(path))
	write1818(t, other, content)
	require.NoError(t, os.Rename(other, path))
}

// scannedIdentity1818 is the identity the scan records for path.
func scannedIdentity1818(t *testing.T, src, path string) string {
	t.Helper()
	f, err := probeContainedSourceFile(src, path, "", nil)
	require.NoError(t, err)
	id, err := openedIdentity(f, nil)
	require.NoError(t, f.Close())
	require.NoError(t, err)
	return id
}

// chunkingFile1818 is the file the scan sends on for path, found with id.
func chunkingFile1818(path, id string) chunking.File {
	return chunking.File{Path: path, Metadata: map[string]string{sourceIDKey: id}}
}

// TestDedup_RefusesAFileRenamedOverTheOneScanned pins #1818 review round 1
// (S1): --enable-dedup's hash is of the file the scan found. A file with
// a.txt's content renamed over b.txt after the scan is no link and no FIFO,
// so only the identity check tells it from b.txt: without it, b.txt was
// recorded as a duplicate of a.txt, from content the scan never found.
func TestDedup_RefusesAFileRenamedOverTheOneScanned(t *testing.T) {
	src := t.TempDir()
	write1818(t, filepath.Join(src, "a.txt"), content1755)
	write1818(t, filepath.Join(src, "b.txt"), "cargoship-test 1818 b\n")

	swapped := false
	sent, idx, said := dedupScan1755(t, src, func(path string) {
		if !swapped && filepath.Base(path) == "b.txt" {
			swapped = true
			renameOver1818(t, path, content1755)
		}
	})
	require.True(t, swapped, "the walk visits b.txt")
	assert.Zero(t, idx.GetStats().DuplicateFiles, "the file renamed over b.txt isn't hashed")
	assert.True(t, sent["a.txt"])
	assert.True(t, sent["b.txt"], "a file the hash refuses is uploaded, and the archiver refuses it: %s", said)
	// The scan's path: slash-separated on Windows too.
	assert.Contains(t, said, "Deduplication hash error for "+filepath.ToSlash(filepath.Join(src, "b.txt")))
	assert.Contains(t, said, "changed since the scan")
}

// TestStillScanned_RefusesAFileRenamedOverTheOneScanned pins #1818 review
// round 1 (S2): magika is handed only the file the scan found, and a file
// renamed over it is another.
func TestStillScanned_RefusesAFileRenamedOverTheOneScanned(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "b")
	write1818(t, path, "cargoship-test 1818 b\n")
	file := chunkingFile1818(path, scannedIdentity1818(t, src, path))
	s := &ScannerStage{config: &ScannerConfig{RootPath: src}}

	require.True(t, s.stillScanned(file), "the file the scan found")
	renameOver1818(t, path, "cargoship-test 1818 renamed\n")
	assert.False(t, s.stillScanned(file), "a file renamed over it isn't handed to magika")
}

// TestOpenSample_ReadsTheFileTheScanFound pins #1818 review round 1 (N2):
// the compressed-aware chunker's estimate reads only the file the scan found.
// The estimator opened the path by name, so a file renamed over it was
// sampled, a link's target too, and a FIFO held the scan.
func TestOpenSample_ReadsTheFileTheScanFound(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "b")
	write1818(t, path, "cargoship-test 1818 b\n")
	file := chunkingFile1818(path, scannedIdentity1818(t, src, path))
	s := &ScannerStage{config: &ScannerConfig{RootPath: src}}

	r, err := s.openSample(file)
	require.NoError(t, err, "the file the scan found")
	require.NoError(t, r.Close())

	renameOver1818(t, path, "cargoship-test 1818 renamed\n")
	_, err = s.openSample(file)
	require.Error(t, err, "a file renamed over it isn't sampled")
	assert.Contains(t, err.Error(), "changed since the scan")
}
