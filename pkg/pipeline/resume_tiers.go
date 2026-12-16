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
//
// #1955 review round 2 (F1): under youngest-file too, for a file with no
// record of its first run's access time (recorded false). A resume chunks the
// whole source again, so once the source changed (a file removed, changed or
// new in a stored chunk's range), the other files of that stored chunk are
// uploaded again. #1851 drops a stored file's record, so each was tiered by
// its access time now, which the interrupted run's read can have refreshed,
// and went to STANDARD. It takes its stored chunk's class instead, as the
// warmest of its chunk's files' (selectStorageClass). Under youngest-file a
// chunk is in its warmest file's class, so that class is never colder than
// the file's own was, unless a lifecycle rule has moved the stored chunk
// since (STANDARD to STANDARD_IA at 30 days, say). A file with a record is
// tiered by it, its own tier: a split file keeps its record, and so does
// every file once a save is unsure (saveUnsure). A stored class the selector
// can't pick (INTELLIGENT_TIERING, GLACIER_IR, ONEZONE_IA, which CargoShip's
// intelligent-tiering template moves chunks into at day 0) is ignored, and
// the file is tiered by its access time now.
//
// #2369: id is the identity the scan found the file with, which, where the
// file's entry records a checksum, must be the file the resume's re-read
// found at it (resumeIndex.unchanged), as the skip requires.
func (s *ScannerStage) storedTier(ctx context.Context, path string, size int64, mtime time.Time, id string,
	recorded bool) (types.StorageClass, bool) {
	sel := s.config.TierSelector
	p := s.pipeline
	if p == nil || p.resumeIdx == nil || sel == nil || !sel.Enabled {
		return "", false
	}
	if s.config.TierChunkingStrategy != "tier-aware" && recorded {
		return "", false
	}
	// Part 0: the whole file, or a split file's first part.
	e, ok := p.resumeIdx.entries[chunkFileKey(path, 0)]
	if !ok || !e.ModTime.Equal(mtime) || (e.TotalParts <= 1 && e.Size != size) || !p.resumeIdx.unchanged(e, id) { // #2369
		return "", false
	}
	class := p.resumedClass(ctx, objectKeyFor(p.config.S3Prefix, e.S3Key), "")
	if class == "" || !slices.Contains(sel.ReachableClasses(), class) {
		return "", false
	}
	return class, true
}
