package pipeline

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// containedSampleEstimator is the shard estimate's sampleEstimator: it reads
// each sample through probeContainedSourceFile below root (#1711 review), so
// a sample swapped for a link or a FIFO after the estimate's walk is refused
// rather than followed or blocked on. chunking.CompressionEstimator, which it
// replaces here, opened the path by name. It estimates as that one does: zstd
// at its default level on the first 4 KiB, cached by extension.
type containedSampleEstimator struct {
	root    string
	mu      sync.Mutex // guards encoder and cache
	encoder *zstd.Encoder
	cache   map[string]float64
}

// newContainedSampleEstimator returns a containedSampleEstimator for the
// source root.
func newContainedSampleEstimator(root string) (*containedSampleEstimator, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, fmt.Errorf("failed to create zstd encoder: %w", err)
	}
	return &containedSampleEstimator{root: root, encoder: enc, cache: map[string]float64{}}, nil
}

// estimatorSampleSize is how much of a file the estimate compresses.
const estimatorSampleSize = 4096

// EstimateCompressionRatio returns the compressed size of path's first 4 KiB
// over their size: 0.3 means it compresses to 30%. An empty file is 1.0.
func (e *containedSampleEstimator) EstimateCompressionRatio(path string) (float64, error) {
	ext := filepath.Ext(path)
	if ext != "" {
		e.mu.Lock()
		ratio, ok := e.cache[ext]
		e.mu.Unlock()
		if ok {
			return ratio, nil
		}
	}

	// #1732 review round 3: a sample doesn't wait for a lease to be broken.
	f, err := probeContainedSourceFile(e.root, path, "", nil) // no identity to check
	if err != nil {
		return 1.0, fmt.Errorf("failed to open file: %w", err)
	}
	defer func() { _ = f.Close() }()
	sample := make([]byte, estimatorSampleSize)
	n, err := io.ReadFull(f, sample)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return 1.0, fmt.Errorf("failed to read file sample: %w", err)
	}
	if n == 0 {
		return 1.0, nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	var compressed bytes.Buffer
	e.encoder.Reset(&compressed)
	if _, err := e.encoder.Write(sample[:n]); err != nil {
		return 1.0, fmt.Errorf("failed to compress sample: %w", err)
	}
	if err := e.encoder.Close(); err != nil {
		return 1.0, fmt.Errorf("failed to close encoder: %w", err)
	}
	ratio := float64(compressed.Len()) / float64(n)
	if ext != "" {
		e.cache[ext] = ratio
	}
	return ratio, nil
}
