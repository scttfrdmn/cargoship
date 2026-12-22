package pipeline

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// WorkerCounts holds the calculated worker counts for each pipeline stage
type WorkerCounts struct {
	Scanner  int
	Archiver int
	Uploader int
}

// EstimateWorkload performs a fast metadata-only scan to count files and estimate total size.
// It counts what the scanner stores (storedByScan): regular files of any name,
// dotfiles included. Returns file count and total size in bytes.
func EstimateWorkload(ctx context.Context, sourcePath string) (fileCount int64, totalSize int64, err error) {
	var count, size int64

	err = filepath.WalkDir(sourcePath, func(path string, d fs.DirEntry, err error) error {
		// Check for context cancellation
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if err != nil {
			// If this is the root path, propagate the error
			if path == sourcePath {
				return err
			}
			// For individual files, log but continue - don't fail entire scan
			return nil
		}

		// Count what the scanner stores, by its own rule (scanStores): regular
		// files, dotfiles included. Symlinks, FIFOs, sockets and devices made the
		// counts disagree with the manifest (#1239); skipping dotfiles, which the
		// scanner stores, under-counted a tree with .git or .cache (#1283). A
		// stopped restore's temporary file isn't stored either (#2660).
		if !scanStores(d.Name(), d.Type()) {
			return nil
		}

		// Get file info for size
		info, err := d.Info()
		if err != nil {
			// Log but continue - don't fail entire scan
			return nil
		}

		count++
		size += info.Size()

		return nil
	})

	return count, size, err
}

// workloadOf is the workload the upload of rootPath with cfg stores, as
// EstimateWorkload counts it: the whole tree's, or, when cfg names the files
// to store (IncludeOnlyFiles, an incremental run's change set, #148), those
// files' only (#1628 item 6). An incremental run walked the whole tree a
// second time, beside the scan, and sized its transfer mode, its progress
// totals until the scan's, and the totals its resume state saves until then
// (#1438) by files it doesn't store.
func workloadOf(ctx context.Context, cfg *PipelineConfig, rootPath string) (fileCount, totalSize int64, err error) {
	if len(cfg.IncludeOnlyFiles) == 0 {
		return EstimateWorkload(ctx, rootPath)
	}
	return estimateIncluded(ctx, rootPath, cfg.IncludeOnlyFiles)
}

// estimateIncluded is EstimateWorkload of the files include names, relative
// to root, each by its Lstat, without a walk: a regular file counts
// (scanStores), each name once, as the scan's include set takes it. One
// that is gone, or can't be stat'ed, is passed over, as the walk passes it
// over. A root that can't be stat'ed is the walk's error.
func estimateIncluded(ctx context.Context, root string, include []string) (fileCount, totalSize int64, err error) {
	if _, err := os.Lstat(root); err != nil {
		return 0, 0, err
	}
	seen := make(map[string]bool, len(include))
	for _, rel := range include {
		if err := ctx.Err(); err != nil {
			return fileCount, totalSize, err
		}
		if seen[rel] {
			continue
		}
		seen[rel] = true
		info, err := os.Lstat(filepath.Join(root, rel))
		if err != nil || !scanStores(info.Name(), info.Mode()) {
			continue
		}
		fileCount++
		totalSize += info.Size()
	}
	return fileCount, totalSize, nil
}

// CalculateOptimalWorkers determines optimal worker counts based on workload size and CPU cores.
// The strategy is:
// - Small workloads (<100 files): Minimal workers to reduce overhead
// - Light workloads (100-1000 files): Low worker counts
// - Medium workloads (1000-10000 files): Current defaults
// - Large workloads (10k+ files): Scale with CPU cores up to maximum limits
func CalculateOptimalWorkers(fileCount int64, totalSize int64) WorkerCounts {
	cores := runtime.NumCPU()

	// Small workload: < 100 files
	// Use minimal workers to reduce goroutine overhead
	if fileCount < 100 {
		return WorkerCounts{
			Scanner:  1,
			Archiver: 2,
			Uploader: 2,
		}
	}

	// Light workload: 100-1000 files
	// Use low worker counts
	if fileCount < 1000 {
		return WorkerCounts{
			Scanner:  2,
			Archiver: 4,
			Uploader: 2,
		}
	}

	// Medium workload: 1000-10000 files
	// Use current defaults (baseline performance)
	if fileCount < 10000 {
		return WorkerCounts{
			Scanner:  4,
			Archiver: 8,
			Uploader: 4,
		}
	}

	// Large workload: 10k+ files
	// Scale with CPU cores, respecting maximums for each stage type:
	// - Scanner: I/O bound, diminishing returns beyond 8 workers
	// - Archiver: CPU bound, benefits from parallelism up to 16 workers
	// - Uploader: Network bound, limited by S3 rate limits at 8 workers
	return WorkerCounts{
		Scanner:  min(cores/2, 8), // I/O bound
		Archiver: min(cores, 16),  // CPU bound
		Uploader: min(cores/2, 8), // Network bound
	}
}

// min returns the minimum of two integers
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
