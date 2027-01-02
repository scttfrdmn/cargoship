package resume

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/jsonkeys"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// MinFrameSize is the smallest frame size but 0 (#1627): 64 KiB. A state
// records --frame-size, which is 0 (no frame index) or at least this.
const MinFrameSize int64 = 64 << 10

// StateSchema and SnapshotSchema are the schema versions of the keys every
// resume state (UploadState) and every parent snapshot (ParentSnapshot)
// this release saves records, which the golden files under
// testdata/required pin (#3170 review, finding 2). A reader refuses a
// state without one of them, so a change to them, a field added without
// omitempty or one that loses it, steps its version, with a decision, made
// then, about the records saved at the old one; a field that may be
// missing is optional, with its default stated where it is read. See the
// jsonkeys package doc.
//
// StateSchema 2 adds settings.track_deletes, which every state records
// since, false too (#3170); at 1 a state recorded it only of a cycle. No
// release saved a state at 1, so one is refused, for the key it lacks, with
// `resume clean`, as a state this release doesn't save.
const (
	StateSchema    = 2
	SnapshotSchema = 1
)

// ErrIncomplete is the error, wrapped, of a state LoadState and the reads
// of the state summaries refuse for a field missing or out of range that
// every state this release saves records (#3170).
var ErrIncomplete = errors.New("a field every resume state records is missing or out of range")

// incompleteError is a refusal that wraps ErrIncomplete.
type incompleteError struct{ text string }

func (e *incompleteError) Error() string { return e.text }

// Is reports whether target is ErrIncomplete, or keep.ErrOlder: a state or
// a snapshot the format floor let through, so this release's, that lacks a
// field is its own older form (#3170 review, round 4, rule A).
func (e *incompleteError) Is(target error) bool {
	return target == ErrIncomplete || target == keep.ErrOlder
}

// requiredFields is what the required-field check reads of a state: the
// keys it lacks that every state records (missing, jsonkeys.Missing of
// UploadState), and the fields whose absence a release before v0.58.0 could
// leave, and a resume took for what such a release meant by it (#3170).
type requiredFields struct {
	missing    []string // the keys every state records that it doesn't
	settings   bool     // it records its settings (#1011)
	frameSize  int64    // settings.frame_size
	previous   string   // settings.previous_upload_id
	cycle      string   // settings.cycle
	deletions  bool     // settings.deleted_paths holds a path
	track      bool     // settings.track_deletes
	mixedRoots bool     // settings.allow_mixed_roots is recorded
}

// requiredOf returns the fields of state, decoded from data, the check reads.
func requiredOf(data []byte, state *UploadState) (requiredFields, error) {
	missing, err := jsonkeys.Missing(data, state)
	if err != nil {
		return requiredFields{}, err
	}
	f := requiredFields{missing: missing}
	if s := state.Settings; s != nil {
		f.settings, f.frameSize, f.previous, f.cycle = true, s.FrameSize, s.PreviousUploadID, s.Cycle
		f.deletions, f.track, f.mixedRoots = len(s.DeletedPaths) > 0, s.TrackDeletes, s.AllowMixedRoots != nil
	}
	return f, nil
}

// refuseIncomplete returns the refusal of the resume state of upload
// uploadID, saved in file, that lacks a field every state this release
// saves records, or records one out of range (#3170); nil when it has them
// all. Every state is saved by pipeline.NewUploadState's, or a resume of
// one:
//
//   - every one records each key whose field has no omitempty: encoding/json
//     writes it, false, 0 and "" too (jsonkeys.Missing). Read as zero, a
//     missing encrypt_manifest resumed an --encrypt-manifest upload with a
//     plaintext manifest, and a missing frame_size framed none;
//   - every one records its settings;
//   - only a `cargoship sync` or ghostship cycle records deletions, one
//     with --track-deletes (settings.track_deletes, which every state
//     records, false too), and every cycle records itself (settings.cycle,
//     CycleSync or CycleGhostship);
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
	why := incompleteWhy(f)
	if why == "" {
		return nil
	}
	return floor.WithWay(&incompleteError{text: fmt.Sprintf("%s can't be used: its file, %s, %s", stateWhat(uploadID),
		file, why)}, CleanWayOn(uploadID))
}

// Unreadable returns the refusal of state, one a writer is about to save,
// that the read of it once saved would give (refuseIncomplete), or nil when
// the read takes it (#3170 review, round 3). A writer that saved one no read
// takes left a state every removal of it then kept (keep.MustKeep), as the
// state of an upload it completed.
func Unreadable(state *UploadState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal the resume state of upload %s: %w", state.UploadID, err)
	}
	var saved UploadState
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("read the resume state of upload %s back: %w", state.UploadID, err)
	}
	f, err := requiredOf(data, &saved)
	if err != nil {
		return err
	}
	if why := incompleteWhy(f); why != "" {
		return &incompleteError{text: fmt.Sprintf("the resume state of upload %s would be saved so that no read "+
			"takes it: it %s", state.UploadID, why)}
	}
	return nil
}

// incompleteWhy is what f, a state's required fields, lacks or records out
// of range, as refuseIncomplete names it, or "" for none.
func incompleteWhy(f requiredFields) string {
	var why string
	switch {
	case len(f.missing) > 0:
		why = "records no " + jsonkeys.List(f.missing)
	case !f.settings:
		why = "records no settings"
	case f.cycle != "" && f.cycle != CycleSync && f.cycle != CycleGhostship:
		why = fmt.Sprintf("records a settings.cycle of %q, which is neither %q nor %q", f.cycle, CycleSync, CycleGhostship)
	case f.deletions && f.cycle == "":
		why = "records settings.deleted_paths and no settings.cycle: only a cycle records deletions, and every cycle " +
			"records settings.cycle"
	case f.deletions && !f.track:
		why = "records settings.deleted_paths and settings.track_deletes false: only a cycle with --track-deletes " +
			"records deletions"
	case f.previous != "" && f.cycle == "" && !f.mixedRoots:
		why = "records settings.previous_upload_id and neither settings.cycle nor settings.allow_mixed_roots: every " +
			"upload that builds on a version records one of them"
	case f.frameSize != 0 && f.frameSize < MinFrameSize:
		why = fmt.Sprintf("records a settings.frame_size of %d bytes, which is neither 0 nor at least %d KiB", f.frameSize,
			MinFrameSize>>10)
	}
	return why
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

// IncompleteSnapshot is the fact of the parent snapshot beside upload
// uploadID's local resume state that lacks what every snapshot this release
// saves records (#3170), why saying what, with its file. It wraps
// ErrIncomplete, and gives no way on: #3170 review, finding 2, a resume
// takes a snapshot it can't use anew, with a warning, as one it can't read,
// and `resume clean <id>` would remove the upload's progress with it.
// Nothing is removed or written.
func IncompleteSnapshot(uploadID, why string) error {
	file := uploadID + ParentSnapshotExtension
	if dir, err := GetStateDir(); err == nil {
		if p, perr := parentSnapshotPath(dir, uploadID); perr == nil {
			file = p
		}
	}
	return &incompleteError{text: fmt.Sprintf("the parent snapshot of upload %s can't be used: its file, %s, %s",
		uploadID, file, why)}
}
