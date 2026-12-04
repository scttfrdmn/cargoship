package pipeline

import (
	"context"
	"fmt"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// scanChunkSizes runs one scanner batch of files through a scanner whose
// fixed chunk size is targetMB (0 = adaptive) and returns the size of each
// chunk it produced.
func scanChunkSizes(t *testing.T, targetMB int, files []chunking.File) []int64 {
	t.Helper()
	out := make(chan *Job, len(files))
	s, err := NewScannerStage(&ScannerConfig{Workers: 1, ChunkTargetSizeMB: targetMB}, out, nil)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	if err := s.processBatch(context.Background(), files, total); err != nil {
		t.Fatal(err)
	}
	close(out)
	var sizes []int64
	for j := range out {
		sizes = append(sizes, j.Chunk.TotalSize)
	}
	return sizes
}

// TestScanner_ChunkTargetSizeMB pins #1492: create upload --chunk-size-mb
// set ScannerConfig.ChunkTargetSizeMB, which nothing read, so every upload's
// chunks were sized adaptively whatever was asked for. A set value now fixes
// the chunk size; 0 stays adaptive.
func TestScanner_ChunkTargetSizeMB(t *testing.T) {
	const mb = int64(1 << 20)
	files := make([]chunking.File, 24) // 24 files of 2 MiB: 48 MiB
	for i := range files {
		files[i] = chunking.File{Path: fmt.Sprintf("/src/f%02d", i), Size: 2 * mb, Directory: "/src"}
	}
	adaptive := scanChunkSizes(t, 0, files)

	for _, tc := range []struct {
		name       string
		targetMB   int
		wantChunks int
	}{
		{"6 MiB", 6, 8},   // 3 files a chunk
		{"8 MiB", 8, 6},   // 4 files a chunk
		{"16 MiB", 16, 3}, // 8 files a chunk
	} {
		t.Run(tc.name, func(t *testing.T) {
			sizes := scanChunkSizes(t, tc.targetMB, files)
			if len(sizes) != tc.wantChunks {
				t.Fatalf("--chunk-size-mb %d: %d chunks %v, want %d (adaptive gives %d: %v)",
					tc.targetMB, len(sizes), sizes, tc.wantChunks, len(adaptive), adaptive)
			}
			for _, sz := range sizes {
				if sz > int64(tc.targetMB)*mb {
					t.Errorf("chunk of %d bytes is over the %d MiB target", sz, tc.targetMB)
				}
			}
		})
	}
}
