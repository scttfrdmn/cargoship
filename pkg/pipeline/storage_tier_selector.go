package pipeline

import (
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// StorageTierSelector determines optimal S3 storage class based on file metadata.
// It analyzes file access time (atime) to automatically select cost-effective storage tiers.
type StorageTierSelector struct {
	// Enabled indicates whether automatic tier selection is active
	Enabled bool

	// DefaultClass is the fallback storage class when tier selection is disabled or fails
	DefaultClass types.StorageClass

	// HotDays is the threshold (in days since last access) for STANDARD storage
	// Files accessed within this period are considered "hot" and stored in STANDARD
	// Default: 30 days
	HotDays int

	// ColdDays is the threshold (in days since last access) for GLACIER storage
	// Files not accessed within this period are considered "cold" and moved to GLACIER
	// Default: 90 days
	ColdDays int

	// ArchiveDays is the threshold (in days since last access) for DEEP_ARCHIVE storage
	// Files not accessed within this period are archived to DEEP_ARCHIVE
	// Default: 180 days
	ArchiveDays int

	// MaxTier limits automatic tier selection to not exceed this tier
	// Issue #168: Allows users to cap tier selection (e.g., max GLACIER to avoid DEEP_ARCHIVE)
	// Empty string = no limit (default)
	MaxTier types.StorageClass

	// FallbackToMtime enables using modification time as a fallback when atime is unavailable
	// This is useful for filesystems mounted with noatime or when atime extraction fails
	FallbackToMtime bool

	// PriorAccessTimes are access times CargoShip took before it read the
	// files, for files it read before the scan reached them: the shard
	// estimate's samples (CalculationResult.AccessTimes, #1539). A read can
	// update a file's access time (Linux relatime, macOS), and the scan would
	// then tier the file as just accessed; for a file here, it records this
	// time instead. Nil means none. A resume doesn't record them: they are this
	// run's.
	PriorAccessTimes AccessTimes

	// RecordedAccessTimes are the access times the first run of the upload a
	// resume continues tiered its files by, keyed by each file's
	// slash-separated path relative to the source, as its local resume state
	// records them (resume.TierSettings.AccessTimes, #1825). The scan tiers a
	// file recorded here by its recorded time, before PriorAccessTimes and
	// its own stat: a read between the runs can have refreshed it. A file new
	// since the first run is tiered by its own. Nil means none.
	RecordedAccessTimes AccessTimes

	// RecordedSince is when the first run of the upload a resume continues
	// started (resume.UploadState.StartTime). #1835 review: a file modified
	// after it was written since, which is a real access, so its recorded
	// time doesn't apply, and it is tiered by its own stat, a warmer tier if
	// anything. With RecordedSince unset, none applies.
	RecordedSince time.Time
}

// RecordedAccessTime returns the access time RecordedAccessTimes records for
// the file at rel, its slash-separated path relative to the source, and
// whether it records one that applies: the file's modification time, mtime,
// isn't after RecordedSince (#1835 review). s may be nil.
func (s *StorageTierSelector) RecordedAccessTime(rel string, mtime time.Time) (time.Time, bool) {
	if s == nil || len(s.RecordedAccessTimes) == 0 || s.RecordedSince.IsZero() || mtime.After(s.RecordedSince) {
		return time.Time{}, false
	}
	t, ok := s.RecordedAccessTimes[rel]
	return t, ok
}

// RecordedAccessTimesFrom returns the access times a resume state records
// (resume.TierSettings.AccessTimes, in Unix seconds) as the selector's
// RecordedAccessTimes, nil for none.
func RecordedAccessTimesFrom(record map[string]int64) AccessTimes {
	if len(record) == 0 {
		return nil
	}
	a := make(AccessTimes, len(record))
	for rel, sec := range record {
		a[rel] = time.Unix(sec, 0)
	}
	return a
}

// AccessTimes maps a source file to its access time as CargoShip found it
// before reading the file (#1539): by the path the scan walks it at in
// PriorAccessTimes, and by its slash-separated path relative to the source in
// RecordedAccessTimes (#1825).
type AccessTimes map[string]time.Time

// record adds path's access time from info, a stat taken before any read. A
// time the platform can't report is left out.
func (a AccessTimes) record(path string, info os.FileInfo) {
	if atime, _, _, err := GetFileTimes(info); err == nil && !atime.IsZero() {
		a[filepath.Clean(path)] = atime
	}
}

// PriorAccessTime returns the access time PriorAccessTimes records for path,
// and whether it records one. s may be nil.
func (s *StorageTierSelector) PriorAccessTime(path string) (time.Time, bool) {
	if s == nil || len(s.PriorAccessTimes) == 0 {
		return time.Time{}, false
	}
	t, ok := s.PriorAccessTimes[filepath.Clean(path)]
	return t, ok
}

// SelectTier analyzes file access time and returns the optimal S3 storage class.
//
// The selection algorithm:
//   - 0-HotDays: STANDARD (frequently accessed)
//   - HotDays-ColdDays: STANDARD_IA (infrequently accessed)
//   - ColdDays-ArchiveDays: GLACIER (rarely accessed)
//   - ArchiveDays+: DEEP_ARCHIVE (archived/compliance)
//
// Parameters:
//   - atime: Last access time of the file
//   - mtime: Last modification time of the file (used as fallback)
//
// Returns the appropriate S3 storage class as a string.
func (s *StorageTierSelector) SelectTier(atime, mtime time.Time) types.StorageClass {
	// If tier selection is disabled, use default class
	if !s.Enabled {
		return s.DefaultClass
	}

	// Determine which timestamp to use for tier selection
	accessTime := atime
	if atime.IsZero() {
		if s.FallbackToMtime {
			accessTime = mtime
		} else {
			// No time information available and fallback disabled
			return s.DefaultClass
		}
	}

	// If still zero (both atime and mtime unavailable), use default
	if accessTime.IsZero() {
		return s.DefaultClass
	}

	// Calculate days since last access
	daysSinceAccess := time.Since(accessTime).Hours() / 24

	// Select storage tier based on access age
	var selectedTier types.StorageClass
	switch {
	case daysSinceAccess >= float64(s.ArchiveDays):
		// Very old files (>=180 days default): Deep Archive
		selectedTier = types.StorageClassDeepArchive

	case daysSinceAccess >= float64(s.ColdDays):
		// Old files (>=90 days default): Glacier
		selectedTier = types.StorageClassGlacier

	case daysSinceAccess >= float64(s.HotDays):
		// Moderately old files (>=30 days default): Standard-IA
		selectedTier = types.StorageClassStandardIa

	default:
		// Recently accessed files: Standard
		selectedTier = types.StorageClassStandard
	}

	// Issue #168: Apply MaxTier cap if set
	if s.MaxTier != "" {
		selectedTier = s.capTier(selectedTier, s.MaxTier)
	}

	return selectedTier
}

// ReachableClasses returns the classes s can store an object in, in tier
// order: DefaultClass (the pick for a file with no time), and each tier
// SelectTier picks from, STANDARD, STANDARD_IA, GLACIER and DEEP_ARCHIVE,
// capped at MaxTier. With s off, DefaultClass alone. The budget gate prices an
// --auto-tier upload at the dearest of them (#1443): which class each chunk
// lands in isn't known until it is uploaded.
func (s *StorageTierSelector) ReachableClasses() []types.StorageClass {
	if !s.Enabled {
		return []types.StorageClass{s.DefaultClass}
	}
	var classes []types.StorageClass
	add := func(c types.StorageClass) {
		if c != "" && !slices.Contains(classes, c) {
			classes = append(classes, c)
		}
	}
	add(s.DefaultClass)
	for _, tier := range []types.StorageClass{types.StorageClassStandard, types.StorageClassStandardIa,
		types.StorageClassGlacier, types.StorageClassDeepArchive} {
		if s.MaxTier != "" {
			tier = s.capTier(tier, s.MaxTier)
		}
		add(tier)
	}
	return classes
}

// capTier limits a tier to not exceed the maximum allowed tier
// Issue #168: Tier capping for cost control
func (s *StorageTierSelector) capTier(selectedTier, maxTier types.StorageClass) types.StorageClass {
	// Tier hierarchy (least to most restrictive):
	// STANDARD < STANDARD_IA < GLACIER < DEEP_ARCHIVE
	tierPriority := map[types.StorageClass]int{
		types.StorageClassStandard:    1,
		types.StorageClassStandardIa:  2,
		types.StorageClassGlacier:     3,
		types.StorageClassDeepArchive: 4,
	}

	selectedPriority, selectedExists := tierPriority[selectedTier]
	maxPriority, maxExists := tierPriority[maxTier]

	// If either tier is not in our priority map, return selected as-is
	if !selectedExists || !maxExists {
		return selectedTier
	}

	// If selected tier exceeds max, cap it
	if selectedPriority > maxPriority {
		return maxTier
	}

	return selectedTier
}

// FileWithTimes represents a file with its associated timestamps for tier analysis.
type FileWithTimes struct {
	Path  string
	Size  int64
	Atime time.Time
	Mtime time.Time
}

// TierStats provides statistics about tier distribution across a set of files.
type TierStats struct {
	// TotalFiles is the total number of files analyzed
	TotalFiles int64

	// TotalSize is the total size in bytes across all files
	TotalSize int64

	// Tiers maps storage class to total size in bytes for that tier
	Tiers map[types.StorageClass]int64
}

// GetTierStats analyzes a batch of files and returns tier distribution statistics.
// This is useful for estimating cost savings before upload or generating reports.
func (s *StorageTierSelector) GetTierStats(files []FileWithTimes) TierStats {
	stats := TierStats{
		Tiers: make(map[types.StorageClass]int64),
	}

	for _, file := range files {
		tier := s.SelectTier(file.Atime, file.Mtime)
		stats.Tiers[tier] += file.Size
		stats.TotalFiles++
		stats.TotalSize += file.Size
	}

	return stats
}

// NewStorageTierSelector creates a new StorageTierSelector with default thresholds.
//
// Default thresholds:
//   - HotDays: 30 (files accessed within 30 days → STANDARD)
//   - ColdDays: 90 (files accessed 30-90 days ago → STANDARD_IA)
//   - ArchiveDays: 180 (files accessed 90-180 days ago → GLACIER)
//   - 180+ days → DEEP_ARCHIVE
func NewStorageTierSelector(enabled bool, defaultClass types.StorageClass) *StorageTierSelector {
	return &StorageTierSelector{
		Enabled:         enabled,
		DefaultClass:    defaultClass,
		HotDays:         30,
		ColdDays:        90,
		ArchiveDays:     180,
		FallbackToMtime: true,
	}
}
