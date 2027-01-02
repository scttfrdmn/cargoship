package resume

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// MinFrameSize is the smallest frame size but 0 (#1627): 64 KiB. A state
// records --frame-size, which is 0 (no frame index) or at least this.
const MinFrameSize int64 = 64 << 10

// ErrIncomplete is the error, wrapped, of a state LoadState and the reads
// of the state summaries refuse for a field missing or out of range that
// every state this release saves records (#3170).
var ErrIncomplete = errors.New("a field every resume state records is missing or out of range")

// incompleteError is a refusal that wraps ErrIncomplete.
type incompleteError struct{ text string }

func (e *incompleteError) Error() string { return e.text }

// Is reports whether target is ErrIncomplete.
func (e *incompleteError) Is(target error) bool { return target == ErrIncomplete }

// requiredFields is what the required-field check reads of a state: the
// fields whose absence a release before v0.58.0 could leave, and a resume
// took for what such a release meant by it (#3170).
type requiredFields struct {
	settings   bool   // it records its settings (#1011)
	frameSize  int64  // settings.frame_size
	previous   string // settings.previous_upload_id
	cycle      string // settings.cycle
	deletions  bool   // settings.deleted_paths holds a path
	mixedRoots bool   // settings.allow_mixed_roots is recorded
}

// requiredOf returns the fields of state the check reads.
func requiredOf(state *UploadState) requiredFields {
	s := state.Settings
	if s == nil {
		return requiredFields{}
	}
	return requiredFields{settings: true, frameSize: s.FrameSize, previous: s.PreviousUploadID, cycle: s.Cycle,
		deletions: len(s.DeletedPaths) > 0, mixedRoots: s.AllowMixedRoots != nil}
}

// refuseIncomplete returns the refusal of the resume state of upload
// uploadID, saved in file, that lacks a field every state this release
// saves records, or records one out of range (#3170); nil when it has them
// all. Every state is saved by pipeline.NewUploadState's, or a resume of
// one:
//
//   - every one records its settings;
//   - only a `cargoship sync` or ghostship cycle records deletions, and
//     every cycle records itself (settings.cycle, CycleSync or
//     CycleGhostship);
//   - one that builds on a version and isn't a cycle's is `upload
//     --incremental`'s, which records --allow-mixed-roots;
//   - --frame-size is 0 or at least MinFrameSize.
//
// A release before v0.58.0 could save one without them, and a resume took
// the absence for what that release meant by it. The format floor refuses
// such a state now, so one without them is damaged: it is refused, with
// the file and the field named, and the way on, `cargoship resume clean
// <id>`, which removes it. Nothing is removed or written.
func refuseIncomplete(uploadID, file string, f requiredFields) error {
	var why string
	switch {
	case !f.settings:
		why = "records no settings"
	case f.cycle != "" && f.cycle != CycleSync && f.cycle != CycleGhostship:
		why = fmt.Sprintf("records a settings.cycle of %q, which is neither %q nor %q", f.cycle, CycleSync, CycleGhostship)
	case f.deletions && f.cycle == "":
		why = "records settings.deleted_paths and no settings.cycle: only a cycle records deletions, and every cycle " +
			"records settings.cycle"
	case f.previous != "" && f.cycle == "" && !f.mixedRoots:
		why = "records settings.previous_upload_id and neither settings.cycle nor settings.allow_mixed_roots: every " +
			"upload that builds on a version records one of them"
	case f.frameSize != 0 && f.frameSize < MinFrameSize:
		why = fmt.Sprintf("records a settings.frame_size of %d bytes, which is neither 0 nor at least %d KiB", f.frameSize,
			MinFrameSize>>10)
	default:
		return nil
	}
	return floor.WithWay(&incompleteError{text: fmt.Sprintf("%s can't be used: its file, %s, %s", stateWhat(uploadID),
		file, why)}, CleanWayOn(uploadID))
}

// CleanWayOn is the way on from a local resume state of upload uploadID
// that can't be used: `cargoship resume clean <id>`, which removes it.
func CleanWayOn(uploadID string) string {
	return fmt.Sprintf("`cargoship resume clean %s` removes it", shellarg.Quote(uploadID))
}

// nonEmptyList is a JSON list decoded only as whether it holds an item, so
// a summary's read of a state's deletions doesn't build them (#1924 review
// round 2).
type nonEmptyList bool

// UnmarshalJSON sets l to whether data is a list that holds an item.
func (l *nonEmptyList) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	*l = len(data) >= 2 && data[0] == '[' && len(bytes.TrimSpace(data[1:len(data)-1])) > 0
	return nil
}

// IncompleteSnapshot is the refusal of the parent snapshot beside upload
// uploadID's local resume state that lacks what every snapshot this release
// saves records (#3170), why saying what, with its file and the way on,
// `cargoship resume clean <id>`, which removes it with the state. Nothing
// is removed or written.
func IncompleteSnapshot(uploadID, why string) error {
	file := uploadID + ParentSnapshotExtension
	if dir, err := GetStateDir(); err == nil {
		if p, perr := parentSnapshotPath(dir, uploadID); perr == nil {
			file = p
		}
	}
	return floor.WithWay(&incompleteError{text: fmt.Sprintf("the parent snapshot of upload %s can't be used: its "+
		"file, %s, %s", uploadID, file, why)}, CleanWayOn(uploadID)+snapshotWith)
}
