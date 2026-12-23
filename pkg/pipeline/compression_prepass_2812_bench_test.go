package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// prepassFiles2812 writes n files of 4 KiB of text, named with ext, in a new
// directory, and returns it and the files as a scan finds them, each with
// the identity the scan records.
func prepassFiles2812(b *testing.B, n int, ext string) (string, []chunking.File, int64) {
	b.Helper()
	dir := b.TempDir()
	body := bytes.Repeat([]byte("cargoship-test-data: a line of a small file\n"), 4096/44)
	m := newSMBMounts()
	files := make([]chunking.File, 0, n)
	var total int64
	for i := range n {
		p := filepath.Join(dir, fmt.Sprintf("f%05d%s", i, ext))
		require.NoError(b, os.WriteFile(p, body, 0o600))
		f, err := os.Open(p)
		require.NoError(b, err)
		id, err := openedIdentity(f, m)
		_ = f.Close()
		require.NoError(b, err)
		files = append(files, chunking.File{Path: p, Size: int64(len(body)), Metadata: map[string]string{sourceIDKey: id}})
		total += int64(len(body))
	}
	return dir, files, total
}

// prepassStage2812 is an archiver over dir, as a run makes one.
func prepassStage2812(b *testing.B, dir string) (*ArchiverStage, chan *Job) {
	b.Helper()
	output := make(chan *Job, 1)
	stage, err := NewArchiverStage(&ArchiverConfig{SourcePath: dir, Workers: 1, CompressionType: "zstd"},
		make(chan *Job, 1), output)
	require.NoError(b, err)
	b.Cleanup(func() { _ = stage.Stop() })
	return stage, output
}

// BenchmarkArchiverPrePass_2812 is the archiver's pre-pass over a chunk of
// 5000 small files (Process's ShouldCompress loop, through the contained
// open the archiver gives it), with a new detector each time, as a run
// starts with one: #2812 reads each one's magic bytes, where v0.54.0 read
// the first of an extension's.
func BenchmarkArchiverPrePass_2812(b *testing.B) {
	for _, ext := range []string{".xyz", ".dat"} {
		b.Run(ext[1:], func(b *testing.B) {
			dir, files, _ := prepassFiles2812(b, 5000, ext)
			stage, _ := prepassStage2812(b, dir)
			for b.Loop() {
				stage.compressionDetector = NewCompressionDetector()
				compressible := 0
				for _, file := range files {
					should, _ := stage.compressionDetector.ShouldCompress(file.Path, func() (*os.File, error) {
						return probeContainedSourceFile(stage.config.SourcePath, file.Path, scannedID(file),
							stage.config.mounts)
					})
					if should {
						compressible++
					}
				}
				if compressible != len(files) {
					b.Fatalf("%d of %d judged compressible", compressible, len(files))
				}
			}
		})
	}
}

// BenchmarkArchiverProcess_2812 archives the same 5000 files as one chunk
// (Process, its pre-pass included), the stream read to its end, so the
// pre-pass reads as a share of an archive.
func BenchmarkArchiverProcess_2812(b *testing.B) {
	for _, ext := range []string{".xyz", ".dat"} {
		b.Run(ext[1:], func(b *testing.B) {
			dir, files, total := prepassFiles2812(b, 5000, ext)
			stage, output := prepassStage2812(b, dir)
			for b.Loop() {
				stage.compressionDetector = NewCompressionDetector()
				job := &Job{ID: 0, Chunk: chunking.Chunk{ID: 0, Files: files, TotalSize: total}}
				require.NoError(b, stage.Process(context.Background(), job))
				out := <-output
				_, err := io.Copy(io.Discard, out.Archive)
				require.NoError(b, err)
				_ = out.Archive.Close()
				if out.Metadata["compression"] != "zstd" {
					b.Fatalf("chunk stored %q", out.Metadata["compression"])
				}
			}
		})
	}
}
