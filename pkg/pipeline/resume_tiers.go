package pipeline

import (
	"context"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// storedTier returns the class the upload a tier-aware run resumes already
// stored the file at path in, when the file is unchanged since (#1516). The
// tier-aware chunker groups files by tier before it packs them into chunks,
// and a resume skips a chunk only when a stored chunk holds exactly its files.
// The interrupted run's reads can have updated the files' access times (Linux
// relatime without O_NOATIME, macOS), so grouping a stored file by its access
// time now could put it with warmer files, match no stored chunk, and upload it
// again in a warmer class. Its stored class is the tier the interrupted run
// grouped it in. The class comes from the one listing of the upload's objects
// that the resume already makes for the budget (#1497). A file that changed, a
// key the listing doesn't show, or a class the selector can't pick is grouped
// by its access time.
func (s *ScannerStage) storedTier(ctx context.Context, path string, size int64, mtime time.Time) (types.StorageClass, bool) {
	sel := s.config.TierSelector
	p := s.pipeline
	if p == nil || p.resumeIdx == nil || sel == nil || !sel.Enabled || s.config.TierChunkingStrategy != "tier-aware" {
		return "", false
	}
	// Part 0: the whole file, or a split file's first part.
	e, ok := p.resumeIdx.entries[chunkFileKey(path, 0)]
	if !ok || !e.ModTime.Equal(mtime) || (e.TotalParts <= 1 && e.Size != size) {
		return "", false
	}
	class := p.resumedClass(ctx, objectKeyFor(p.config.S3Prefix, e.S3Key), "")
	if class == "" || !slices.Contains(sel.ReachableClasses(), class) {
		return "", false
	}
	return class, true
}
