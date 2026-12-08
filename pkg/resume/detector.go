package resume

import (
	"fmt"
	"path/filepath"
)

// DetectInterruptedUpload checks if there's a resumable upload for the given
// parameters. Returns the state if found, nil if not found, and the state
// files it skipped, which couldn't be read, for the caller to report (#1906).
func DetectInterruptedUpload(sourceDir, bucket, prefix string) (*UploadState, []SkippedState, error) {
	// Normalize source directory path
	sourceDir = filepath.Clean(sourceDir)

	// Search for matching state
	state, skipped, err := FindStateBySource(sourceDir, bucket, prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to search for interrupted upload: %w", err)
	}
	return state, skipped, nil
}

// ShouldPromptForResume determines if we should prompt the user to resume
// Returns true if:
// - An interrupted upload is found
// - The upload is not complete
// - The upload is recent (not too old)
// - The upload's version wasn't refused (RefusedParent)
//
// #2060 review round 2: a state marked refused is refused by every resume
// before it writes anything (#2055), so offering one only resumed it into
// that refusal. A terminal's "Resume this upload? [Y/n]" did, on Enter, when
// the refusal's way on, `cargoship upload --incremental` again, found it. The
// run starts a new upload instead, as it does for a state it doesn't offer,
// and leaves the marked state for `cargoship resume clean`.
func ShouldPromptForResume(state *UploadState) bool {
	if state == nil {
		return false
	}

	// Don't prompt for completed uploads
	if state.IsComplete() {
		return false
	}

	if state.RefusedParent != "" {
		return false
	}

	// Don't prompt for very old uploads (>7 days)
	maxAge := 7 * 24 * 60 * 60 // 7 days in seconds
	if state.Age().Seconds() > float64(maxAge) {
		return false
	}

	// Don't prompt if upload has barely started (<1%)
	if state.Progress() < 1.0 {
		return false
	}

	return true
}

// ResumeDecision represents the user's choice about resuming
type ResumeDecision int

const (
	ResumeYes      ResumeDecision = iota // Resume the upload
	ResumeNo                             // Start fresh upload
	ResumeValidate                       // Validate files first, then resume
	ResumeCanceled                       // Cancel the operation
)

// String returns a human-readable representation of the decision
func (d ResumeDecision) String() string {
	switch d {
	case ResumeYes:
		return "Resume"
	case ResumeNo:
		return "Start Fresh"
	case ResumeValidate:
		return "Validate & Resume"
	case ResumeCanceled:
		return "Canceled"
	default:
		return "Unknown"
	}
}
