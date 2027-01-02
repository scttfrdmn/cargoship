package resume

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/jsonkeys"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

const (
	// StateFileExtension is the file extension for state files
	StateFileExtension = ".json"
	// StateTempExtension is used for atomic writes
	StateTempExtension = ".json.tmp"
)

// ErrStateNotFound is LoadState's error when no state is saved for the upload
// ID. Any other error means a state may be saved but can't be read (#1624
// review), which a caller must not take for none. It is fs.ErrNotExist too
// (errors.Is), the one read error keep.MustKeep takes for no record (#3170
// review, round 3).
var ErrStateNotFound error = stateNotFound{}

// stateNotFound is ErrStateNotFound.
type stateNotFound struct{}

func (stateNotFound) Error() string { return "state file not found" }

// Is reports whether target is fs.ErrNotExist.
func (stateNotFound) Is(target error) bool { return target == fs.ErrNotExist }

// GetStateDir returns the directory where state files are stored
// Default: ~/.cargoship/state/
func GetStateDir() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get user home directory: %w", err)
	}
	return filepath.Join(homeDir, ".cargoship", "state"), nil
}

// SaveState saves the upload state atomically using temp file + rename
// This ensures the state file is never corrupted even if the process crashes.
// The state directory is made 0700 and the file 0600 (#1440); a mode it can't
// set is a warning on stderr, once for the state, not an error.
func SaveState(state *UploadState) error {
	return saveState(state, osModes())
}

// saveState is SaveState, setting modes with modes.
func saveState(state *UploadState, modes fileModes) error {
	if state == nil {
		return fmt.Errorf("state cannot be nil")
	}
	if state.UploadID == "" {
		return fmt.Errorf("upload ID cannot be empty")
	}

	// Get state directory
	stateDir, err := GetStateDir()
	if err != nil {
		return fmt.Errorf("failed to get state directory: %w", err)
	}

	// #1440: a state file holds the upload's KMS key ID, bucket, prefix and
	// file names, so the directory and the files are the user's alone (they
	// were 0755 and 0644). A directory an older version created is tightened.
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("failed to create state directory: %w", err)
	}
	modes.dir, modes.upload, modes.warned = stateDir, state.UploadID, &state.notPrivateWarned
	dirErr := modes.chmod(stateDir, 0o700)

	// Update last save time
	state.LastSave = time.Now()
	state.Floor = floor.Mark // #3166

	// Marshal state to JSON. #1851: compact, as a run saves it every 30 s and
	// the access records of a large source take a line each indented.
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("failed to marshal state to JSON: %w", err)
	}

	finalFile, err := statePath(stateDir, state.UploadID)
	if err != nil {
		return err
	}
	// #3170 review, round 3: never over a state a read refuses, as one that
	// became incomplete after this run read it (keep.MustKeep). Item 5: over
	// the bytes this process last saved of it, unchanged, no state is read,
	// as a full read of a state of a million files, the periodic save's
	// every 30 s, took 0.75 s and 563 MB on an M4 Pro. Any other file is read
	// as LoadState reads it.
	rec := stateRecord(state.UploadID, finalFile)
	if read, last := rec.Read, state.lastWrite; last.path == finalFile {
		rec.Read = func() error {
			if last.holds(finalFile) {
				return nil
			}
			return read()
		}
	}
	if err := rec.Replace(func() error {
		return writeAtomic(finalFile, strings.TrimSuffix(finalFile, StateFileExtension)+StateTempExtension, data, modes,
			dirErr)
	}); err != nil {
		return err
	}
	state.lastWrite = writtenState{path: finalFile, size: int64(len(data)), sum: sha256.Sum256(data)}
	return nil
}

// writtenState is a save's record of the bytes it wrote to path: their
// size and SHA-256 (#3170 review, round 3, item 5).
type writtenState struct {
	path string
	size int64
	sum  [sha256.Size]byte
}

// holds reports whether path holds exactly the bytes w records, as the file
// the save that recorded them wrote and nothing changed since. Any error of
// the read is no.
func (w writtenState) holds(path string) bool {
	if w.path != path {
		return false
	}
	f, err := os.Open(path) // #nosec G304 -- the state directory's own file
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != w.size {
		return false
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return bytes.Equal(h.Sum(nil), w.sum[:])
}

// stateRecord is the keep.Record of upload uploadID's state file, file
// (#3170 review, round 3): read as LoadState reads it. The way on from one
// kept is the one its refusal gives, or else `cargoship resume clean <id>`,
// which removes it (RemoveStateAsAsked).
func stateRecord(uploadID, file string) keep.Record {
	return keep.Record{Name: keep.ResumeState, What: stateWhat(uploadID), Path: file,
		Read: func() error {
			_, err := loadStateAt(uploadID, file)
			return err
		},
		WayOn: func(err error) string {
			if floor.WayOn(err) != "" {
				return ""
			}
			return CleanWayOn(uploadID)
		}}
}

// snapshotRecord is the keep.Record of the parent snapshot, file, beside
// upload uploadID's state (#3170 review, round 3): read as
// LoadParentSnapshot reads it. The way on from one kept that a later
// release saved is to upgrade, and from one a release before v0.58.0 saved
// beside a state `cargoship resume clean <id>`, with the state; from every
// other, to remove the file, as a resume takes a snapshot it can't use
// anew, and the clean would remove the upload's progress with it
// (IncompleteSnapshot). orphan is set for a snapshot no state is left for,
// whose way on, but a later release's, is to remove it.
func snapshotRecord(uploadID, file string, orphan bool) keep.Record {
	return keep.Record{Name: keep.ParentSnapshot, What: fmt.Sprintf("the parent snapshot of upload %s", uploadID), Path: file,
		Read: func() error {
			_, err := loadParentSnapshotAt(uploadID, file)
			return err
		},
		WayOn: func(err error) string {
			switch {
			case errors.Is(err, floor.ErrNewer):
				return ""
			case orphan:
				return "remove the file: no resume state is left for it"
			case floor.WayOn(err) != "":
				return ""
			}
			return "remove the file: a resume of the upload takes its snapshot anew"
		}}
}

// fileModes is how a save sets the modes of the state directory and its
// files (#1440): os.Chmod, with a warning on os.Stderr when that fails, but
// in tests. dir is the state directory, and upload the ID of the upload whose
// state or snapshot is saved; *warned is set once a save of it warned.
type fileModes struct {
	chmod  func(name string, mode os.FileMode) error
	warn   io.Writer
	dir    string
	upload string
	warned *bool
	// fsync makes the file renamed into place survive a power loss (#2959);
	// a test replaces its calls.
	fsync fsync.Ops
}

// osModes are the fileModes of SaveState and SaveParentSnapshot.
func osModes() fileModes { return fileModes{chmod: os.Chmod, warn: termsafe.Stderr()} }

// warnNotPrivate warns of err, the chmod of a save that couldn't make the
// state private, once the save is done. #1440: a mode the save can't set, as
// on a directory another user owns or a file system that keeps no modes,
// failed the save, so the run kept no state to resume. The save goes on, and
// warns, unless it has (*m.warned), that other users may read the state.
func (m fileModes) warnNotPrivate(err error) {
	if err == nil || (m.warned != nil && *m.warned) {
		return
	}
	if m.warned != nil {
		*m.warned = true
	}
	_, _ = fmt.Fprintf(m.warn, "⚠️  Warning: the resume state of upload %s is saved, but other users of this machine "+
		"may be able to read it, with its bucket, prefix, KMS key ID and file names: %v. Make %s yours alone, "+
		"mode 0700, and its files 0600\n", m.upload, err, m.dir)
}

// writeAtomic writes data to finalFile through tempFile and a rename, so a
// crash never leaves finalFile half written. Both are the user's alone.
// dirErr is the error of the state directory's chmod: the save warns of it,
// or else of the temp file's, once finalFile is written.
func writeAtomic(finalFile, tempFile string, data []byte, modes fileModes, dirErr error) error {
	f, err := os.OpenFile(tempFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the state directory's own file
	if err != nil {
		return fmt.Errorf("failed to write temp state file: %w", err)
	}
	// #2959: synced before the rename, and the directory after it, or a
	// power loss, the very case resume is for, can leave the state
	// zero-length or stale.
	_, werr := f.Write(data)
	if serr := modes.fsync.SyncFile(f); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tempFile)
		return fmt.Errorf("failed to write temp state file: %w", werr)
	}
	// The open keeps the mode of a temp file a crashed save left behind.
	notPrivate := dirErr
	if err := modes.chmod(tempFile, 0o600); err != nil && notPrivate == nil {
		notPrivate = err
	}

	// Atomic rename
	if err := os.Rename(tempFile, finalFile); err != nil {
		// Clean up temp file on failure
		_ = os.Remove(tempFile)
		return fmt.Errorf("failed to rename temp state file: %w", err)
	}
	// Best-effort once the state is in place (#2960 review round 2): a
	// warning, and the one of a loose mode below is still given.
	if err := modes.fsync.SyncDir(filepath.Dir(finalFile)); err != nil && modes.warn != nil {
		_, _ = fmt.Fprintf(modes.warn, "⚠️  Warning: the resume state of upload %s is saved, but its directory %s "+
			"couldn't be synced, so a power loss may bring back the state before it: %v\n", modes.upload,
			filepath.Dir(finalFile), err)
	}

	modes.warnNotPrivate(notPrivate)
	return nil
}

// ParentSnapshotExtension is the file extension of an upload's parent
// snapshot, saved beside its state file (#1625). ListStates reads only
// StateFileExtension files, so it skips one.
const ParentSnapshotExtension = ".parent"

// ParentSnapshot is the version an incremental upload builds on, as it was
// stored when the upload started (#1625): every object under that version's
// uploads/<id>/, its manifest and its data objects, by key and ETag. The
// upload saves it, and a resume of the upload compares the version with it,
// so a delete or a rewrite of the version between the interruption and the
// resume is seen.
type ParentSnapshot struct {
	// Floor is the format floor's marker (#3166), as UploadState's.
	Floor    string            `json:"format_floor"`
	UploadID string            `json:"upload_id"`
	Objects  map[string]string `json:"objects"`
	// TakenByResume is set on a snapshot a resume took, of an upload that had
	// none it could use (#1625 review round 3): a change before that resume
	// isn't seen, and every later resume says so.
	TakenByResume bool `json:"taken_by_resume,omitempty"`
	// Unlisted holds, by key, what the snapshot knows of each final manifest
	// Objects holds with the "" of a listing that gave no ETag (#2081), as a
	// store's listing may that isn't S3's, or a proxy's in front of S3. A
	// resume's listing gives "" too, so it tells a rewrite of the manifest
	// since the snapshot by a HEAD, against the ETag held, or else by its
	// size and the time it was listed as last modified.
	Unlisted map[string]UnlistedManifest `json:"unlisted,omitempty"`
}

// UnlistedManifest is what a parent snapshot knows of a final manifest its
// listing gave no ETag for (#2081): the ETag a read of it, checked by a HEAD,
// or a HEAD after the listing gave, the size the listing gave, the time it
// listed the manifest as last modified (Modified, #2101 review), and, when
// no ETag was held, why (Headless): a HEAD was denied, the key was gone by
// it, or it gave none either.
type UnlistedManifest struct {
	ETag     string     `json:"etag,omitempty"`
	Size     *int64     `json:"size,omitempty"`
	Modified *time.Time `json:"modified,omitempty"`
	Headless string     `json:"headless,omitempty"`
}

// SaveParentSnapshot saves snap as the parent snapshot of upload uploadID,
// atomically, with the state file's permissions, and warns as SaveState when
// it can't set them. #3170 review, round 3: never over a snapshot a read
// refuses (keep.Record.Replace). A command saves the snapshot it took
// itself with ReplaceParentSnapshot.
func SaveParentSnapshot(uploadID string, snap *ParentSnapshot) error {
	_, err := saveParentSnapshot(uploadID, snap, osModes(), false)
	return err
}

// ReplaceParentSnapshot is SaveParentSnapshot of snap, a fresh snapshot: a
// listing of the version upload uploadID builds on that the caller made
// now, as an upload does when it starts, and a resume does of a version
// whose snapshot it can't use. #3170 review, round 4, rule C: a snapshot is
// a cache's record (keep.KindCache), and a fresh one is its sound
// replacement, so it writes over this release's own older form of the
// snapshot, and a damaged one, too, and returns replaced, the note of that,
// for the caller to say; it keeps one a later release saved, and one it
// can't read. Round 3 kept one, so a resume couldn't replace a snapshot it
// couldn't use, and `resume clean --completed` kept the state beside it.
func ReplaceParentSnapshot(uploadID string, snap *ParentSnapshot) (replaced string, err error) {
	return saveParentSnapshot(uploadID, snap, osModes(), true)
}

// saveParentSnapshot is SaveParentSnapshot, setting modes with modes, or
// ReplaceParentSnapshot, when fresh is set.
func saveParentSnapshot(uploadID string, snap *ParentSnapshot, modes fileModes, fresh bool) (string, error) {
	if snap == nil {
		return "", fmt.Errorf("parent snapshot cannot be nil")
	}
	stateDir, err := GetStateDir()
	if err != nil {
		return "", fmt.Errorf("failed to get state directory: %w", err)
	}
	finalFile, err := parentSnapshotPath(stateDir, uploadID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", fmt.Errorf("failed to create state directory: %w", err)
	}
	modes.dir, modes.upload, modes.warned = stateDir, uploadID, new(bool)
	dirErr := modes.chmod(stateDir, 0o700)
	snap.Floor = floor.Mark // #3166
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to marshal parent snapshot to JSON: %w", err)
	}
	rec := snapshotRecord(uploadID, finalFile, false)
	if fresh {
		return rec.ReplaceSound(func() error { return writeAtomic(finalFile, finalFile+".tmp", data, modes, dirErr) })
	}
	// #3170 review, round 3: never over a snapshot a read refuses.
	return "", rec.Replace(func() error { return writeAtomic(finalFile, finalFile+".tmp", data, modes, dirErr) })
}

// LoadParentSnapshot loads the parent snapshot of upload uploadID. It
// returns nil and no error when the upload saved none: a state saved before
// v0.52.0, or an upload that builds on no other version.
func LoadParentSnapshot(uploadID string) (*ParentSnapshot, error) {
	stateDir, err := GetStateDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get state directory: %w", err)
	}
	path, err := parentSnapshotPath(stateDir, uploadID)
	if err != nil {
		return nil, err
	}
	return loadParentSnapshotAt(uploadID, path)
}

// loadParentSnapshotAt is LoadParentSnapshot of the file path.
func loadParentSnapshotAt(uploadID, path string) (*ParentSnapshot, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the state directory's own file
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read parent snapshot: %w", err)
	}
	// #3170 review, round 4, rule A: the floor's check before the decode,
	// as the state's (loadStateAt).
	what := fmt.Sprintf("the parent snapshot of upload %s", uploadID)
	if ferr := floor.CheckJSON(what, data); ferr != nil {
		return nil, floorRefusalAt(uploadID, ferr, path, snapshotWith) // #3166 review round 6
	}
	var snap ParentSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, keep.AsDamaged(fmt.Errorf("failed to parse parent snapshot (may be corrupted): %w", err))
	}
	if err := floor.Check(what, snap.Floor); err != nil {
		return nil, floorRefusalAt(uploadID, err, path, snapshotWith)
	}
	// #3170: the keys every snapshot records, as the state's. The review,
	// finding 2: a fact, which a resume takes anew, not a refusal.
	switch missing, err := jsonkeys.Missing(data, &snap); {
	case err != nil:
		return nil, keep.AsDamaged(fmt.Errorf("failed to parse parent snapshot (may be corrupted): %w", err))
	case len(missing) > 0:
		return nil, IncompleteSnapshot(uploadID, "records no "+jsonkeys.List(missing))
	}
	return &snap, nil
}

// DeleteParentSnapshot is DeleteParentSnapshotNoting, saying its note on
// stderr.
func DeleteParentSnapshot(uploadID string) error {
	return DeleteParentSnapshotNoting(uploadID, termsafe.Stderr())
}

// DeleteParentSnapshotNoting removes the parent snapshot of upload
// uploadID, if it has one, once the run it was saved for is over and left
// no state to resume (#1625). DeleteState removes it with the state file,
// and CleanupOrphanedParentSnapshots one whose state is gone. #3170 review,
// round 6, finding 5: the run, its owner, is over, so the removal is a
// sound one (keep.Record.RemoveSound): it removes a snapshot that is this
// release's own older form, and a damaged one, too, and says so on warn, a
// line in the CLI's warning form (#1936). It removed such a snapshot with
// a plain removal, which kept it, with no state left for it. One a later
// release saved, one it can't read, and one a release before v0.58.0 saved
// are kept (keep.MustKeep), and that is the error.
func DeleteParentSnapshotNoting(uploadID string, warn io.Writer) error {
	stateDir, err := GetStateDir()
	if err != nil {
		return fmt.Errorf("failed to get state directory: %w", err)
	}
	path, err := parentSnapshotPath(stateDir, uploadID)
	if err != nil {
		return err
	}
	replaced, err := snapshotRecord(uploadID, path, true).RemoveSound(nil)
	if err != nil {
		return fmt.Errorf("failed to delete parent snapshot: %w", err)
	}
	if replaced != "" {
		_, _ = fmt.Fprintf(warn, "⚠️  %s, which no state to resume is left for\n", termsafe.Line(replaced))
	}
	return nil
}

// parentSnapshotPath returns the parent snapshot file of uploadID inside
// stateDir, with statePath's check of the ID.
func parentSnapshotPath(stateDir, uploadID string) (string, error) {
	path, err := statePath(stateDir, uploadID)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(path, StateFileExtension) + ParentSnapshotExtension, nil
}

// MarkManifestMayLand records, in uploadID's state, that its run ended at
// at with its final manifest's write one S3 may yet store
// (UploadState.ManifestMayLandAt, the #3177 review, round 2). An error
// wraps ErrStateNotFound when there is no state.
func MarkManifestMayLand(uploadID string, at time.Time) error {
	state, err := LoadState(uploadID)
	if err != nil {
		return err
	}
	state.ManifestMayLandAt = at
	return SaveState(state)
}

// LoadState loads an upload state from disk
func LoadState(uploadID string) (*UploadState, error) {
	if uploadID == "" {
		return nil, fmt.Errorf("upload ID cannot be empty")
	}

	stateDir, err := GetStateDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get state directory: %w", err)
	}

	stateFile, err := statePath(stateDir, uploadID)
	if err != nil {
		return nil, err
	}
	return loadStateAt(uploadID, stateFile)
}

// loadStateAt is LoadState of stateFile, upload uploadID's state file.
func loadStateAt(uploadID, stateFile string) (*UploadState, error) {
	// Read state file
	data, err := os.ReadFile(stateFile) // #nosec G304 -- the state directory's own file
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w for upload ID: %s", ErrStateNotFound, uploadID)
		}
		return nil, fmt.Errorf("failed to read state file: %w", err)
	}

	// #3166: a state a release before v0.58.0 saved is refused, before
	// anything in it is trusted (the format floor). #3170 review, round 4,
	// rule A: the floor's check comes before the decode, so a state a later
	// release saved is refused as that even where its body doesn't decode,
	// and what the floor lets through is this release's: a body that
	// doesn't decode, or check, is damage (keep.AsDamaged).
	what := stateWhat(uploadID)
	if ferr := floor.CheckJSON(what, data); ferr != nil {
		return nil, floorRefusalAt(uploadID, ferr, stateFile, "") // #3166 review round 6
	}
	var state UploadState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, keep.AsDamaged(fmt.Errorf("failed to parse state file (may be corrupted): %w", err))
	}
	if err := floor.Check(what, state.Floor); err != nil {
		return nil, floorRefusalAt(uploadID, err, stateFile, "")
	}

	// #3170: the fields every state this release saves records, upload_id
	// among them, before any is read.
	f, err := requiredOf(data, &state)
	if err != nil {
		return nil, keep.AsDamaged(fmt.Errorf("failed to parse state file (may be corrupted): %w", err))
	}
	if err := refuseIncomplete(uploadID, stateFile, f); err != nil {
		return nil, err
	}
	// Validate basic fields
	if state.UploadID != uploadID {
		return nil, keep.AsDamaged(fmt.Errorf("upload ID mismatch: file says %s, expected %s", state.UploadID, uploadID))
	}

	return &state, nil
}

// FloorRefusal is err, a read of upload uploadID's local resume state, when
// the format floor refused that state (#3166), with its file and the way on
// from it; nil when the floor didn't refuse it. One a release before v0.58.0
// saved (floor.ErrBelow) `cargoship resume clean <id>` removes. One a later
// release saved (floor.ErrNewer) that release reads: #3166 review round 3,
// the way on from it is to upgrade, as err says, and nothing removes it.
// Every command that names such a state names it so.
//
// #3166 review round 6: LoadState and the reads of the state summaries
// return their refusal so, as floor.ErrBelow's text is the fact alone, and
// gives no way on; FloorRefusal of one returns it as it is, so the way on
// is given once.
func FloorRefusal(uploadID string, err error) error {
	return floorRefusalOf(uploadID, err, StateFileExtension, statePath, "")
}

// ParentSnapshotFloorRefusal is FloorRefusal of err, a read of the parent
// snapshot beside upload uploadID's local resume state (#3166 review round
// 4): a resume took one the format floor refused for one it couldn't read,
// said so in a warning, and saved a new one over it, one a later release
// saved included. `cargoship resume clean <id>` removes one a release before
// v0.58.0 saved, with the state. LoadParentSnapshot returns its refusal so
// (#3166 review round 6).
func ParentSnapshotFloorRefusal(uploadID string, err error) error {
	return floorRefusalOf(uploadID, err, ParentSnapshotExtension, parentSnapshotPath, snapshotWith)
}

// snapshotWith is what the clean of a parent snapshot a release before
// v0.58.0 saved removes with it.
const snapshotWith = ", with the upload's state"

// floorRefusalOf is FloorRefusal of the file of upload uploadID that path
// names in the state directory, ext its extension, with is what else the
// clean of one a release before v0.58.0 saved removes.
func floorRefusalOf(uploadID string, err error, ext string, path func(string, string) (string, error),
	with string) error {
	file := uploadID + ext
	if dir, derr := GetStateDir(); derr == nil {
		if p, perr := path(dir, uploadID); perr == nil {
			file = p
		}
	}
	return floorRefusalAt(uploadID, err, file, with)
}

// floorWayError is the format floor's refusal of a local file of an
// upload's, with the file and the way on from it (floorRefusalAt, #3166
// review round 6), which floorRefusalAt returns as it is: the way on is
// given once.
type floorWayError struct{ error }

// Unwrap returns the refusal.
func (e floorWayError) Unwrap() error { return e.error }

// floorRefusalAt is floorRefusalOf of file, the file of upload uploadID
// that err, its read, refused; nil when err isn't the floor's refusal.
func floorRefusalAt(uploadID string, err error, file, with string) error {
	if !floor.Refused(err) {
		return nil
	}
	if errors.As(err, new(floorWayError)) {
		return err
	}
	if errors.Is(err, floor.ErrNewer) {
		return floorWayError{fmt.Errorf("%w; its file, %s, is kept as it is", err, file)}
	}
	return floorWayError{floor.WithWay(err, fmt.Sprintf("its file is %s, which `cargoship resume clean %s` removes%s",
		file, shellarg.Quote(uploadID), with))}
}

// stateWhat names the resume state of upload uploadID in a refusal of it.
func stateWhat(uploadID string) string {
	return fmt.Sprintf("the resume state of upload %s", uploadID)
}

// SkippedState is a state file ListStates or ListStateSummaries skipped:
// one it couldn't load (#1906).
type SkippedState struct {
	UploadID string
	Err      error
}

// String says what was skipped, as a warning line, without the newline, and
// how to be rid of it (#2211): `cargoship resume clean <id>` removes a state
// file that can't be read, which nothing else does. A file whose name can't
// be an upload ID (ValidateUploadID) is named in the state directory instead.
// One the format floor refused is named by FloorRefusal (#3166 review round
// 3), which gives the way on from it.
func (s SkippedState) String() string {
	if refused := FloorRefusal(s.UploadID, s.Err); refused != nil {
		return fmt.Sprintf("the format floor refused a local resume state, so it is skipped: %v", refused)
	}
	if errors.Is(s.Err, ErrIncomplete) { // #3170: which gives its way on
		return fmt.Sprintf("a local resume state can't be used, so it is skipped: %v", s.Err)
	}
	way := CleanWayOn(s.UploadID)
	if ValidateUploadID(s.UploadID) != nil {
		way = fmt.Sprintf("remove %s%s from the state directory", s.UploadID, StateFileExtension)
	}
	return fmt.Sprintf("the local resume state of upload %s can't be read, so it is skipped: %v; %s",
		s.UploadID, s.Err, way)
}

// ListStates returns all resumable upload states, sorted by start time
// (newest first), and the state files it skipped, which it couldn't load,
// for the caller to report. #1906: it printed a raw warning on os.Stderr for
// each of them, on every call, outside an agent's log, and over a dashboard
// drawing on the terminal.
func ListStates() ([]*UploadState, []SkippedState, error) {
	stateDir, err := GetStateDir()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get state directory: %w", err)
	}

	// Check if directory exists
	if _, err := os.Stat(stateDir); os.IsNotExist(err) {
		return []*UploadState{}, nil, nil // No states yet
	}

	// Read directory
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read state directory: %w", err)
	}

	var states []*UploadState
	var skipped []SkippedState

	// Load each state file
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		// Skip temp files
		if strings.HasSuffix(entry.Name(), StateTempExtension) {
			continue
		}

		// Only process .json files
		if !strings.HasSuffix(entry.Name(), StateFileExtension) {
			continue
		}

		// Extract upload ID from filename
		uploadID := strings.TrimSuffix(entry.Name(), StateFileExtension)

		// Load state
		state, err := LoadState(uploadID)
		if err != nil {
			skipped = append(skipped, SkippedState{UploadID: uploadID, Err: err})
			continue
		}

		states = append(states, state)
	}

	// Sort by start time (newest first)
	sort.Slice(states, func(i, j int) bool {
		return states[i].StartTime.After(states[j].StartTime)
	})

	return states, skipped, nil
}

// StateSummary is what ListStateSummaries decodes of a saved state: where
// the upload goes, whose cycle it is, and when it was last saved.
type StateSummary struct {
	UploadID  string    `json:"upload_id"`
	StartTime time.Time `json:"start_time"`
	LastSave  time.Time `json:"last_save_time"`
	SourceDir string    `json:"source_dir"`
	Bucket    string    `json:"bucket"`
	Prefix    string    `json:"prefix"`
	Completed bool      `json:"completed,omitempty"`
	// ManifestMayLandAt is UploadState's: when a run ended whose final
	// manifest's write S3 may yet store, zero for none.
	ManifestMayLandAt time.Time `json:"manifest_may_land_at,omitzero"`
	// Cycle and WriterID are UploadSettings', empty in a state saved
	// without them.
	Cycle    string `json:"-"`
	WriterID string `json:"-"`
}

// ListStateSummaries is ListStates of each state's summary, newest first, and
// the state files it skipped, which it couldn't read, for the caller to
// report (#1906). It decodes only the summary's fields, so a state's file
// list, which may hold millions of names, isn't built (#1924 review round 2):
// a ghostship agent lists the states every cycle, beside a pile saved before
// v0.52.0. A state removed while it lists them, as by a resume that finished,
// is neither listed nor skipped.
func ListStateSummaries() ([]StateSummary, []SkippedState, error) {
	stateDir, err := GetStateDir()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get state directory: %w", err)
	}
	entries, err := os.ReadDir(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read state directory: %w", err)
	}
	var out []StateSummary
	var skipped []SkippedState
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasSuffix(name, StateTempExtension) || !strings.HasSuffix(name, StateFileExtension) {
			continue
		}
		uploadID := strings.TrimSuffix(name, StateFileExtension)
		s, err := loadStateSummary(stateDir, uploadID)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			skipped = append(skipped, SkippedState{UploadID: uploadID, Err: err})
		default:
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartTime.After(out[j].StartTime) })
	return out, skipped, nil
}

// LoadStateSummary is ListStateSummaries of uploadID's state alone: its
// summary, as saved now. An error wraps os.ErrNotExist when there is none.
func LoadStateSummary(uploadID string) (StateSummary, error) {
	stateDir, err := GetStateDir()
	if err != nil {
		return StateSummary{}, fmt.Errorf("failed to get state directory: %w", err)
	}
	return loadStateSummary(stateDir, uploadID)
}

// loadStateSummary is LoadState of uploadID's summary, in stateDir.
func loadStateSummary(stateDir, uploadID string) (StateSummary, error) {
	path, err := statePath(stateDir, uploadID)
	if err != nil {
		return StateSummary{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return StateSummary{}, fmt.Errorf("failed to read state file: %w", err)
	}
	var s struct {
		Floor string `json:"format_floor"`
		StateSummary
		Settings *struct {
			Cycle    string `json:"cycle,omitempty"`
			WriterID string `json:"writer_id,omitempty"`
			// #3170: and what the required-field check reads (refuseIncomplete).
			FrameSize        int64        `json:"frame_size"`
			PreviousUploadID string       `json:"previous_upload_id,omitempty"`
			DeletedPaths     nonEmptyList `json:"deleted_paths,omitempty"`
			TrackDeletes     bool         `json:"track_deletes"`
			AllowMixedRoots  *bool        `json:"allow_mixed_roots,omitempty"`
		} `json:"settings,omitempty"`
	}
	what := stateWhat(uploadID)
	if err := json.Unmarshal(data, &s); err != nil {
		if ferr := floor.CheckJSON(what, data); ferr != nil {
			return StateSummary{}, floorRefusalAt(uploadID, ferr, path, "") // #3166 review round 6
		}
		return StateSummary{}, fmt.Errorf("failed to parse state file (may be corrupted): %w", err)
	}
	if err := floor.Check(what, s.Floor); err != nil {
		return StateSummary{}, floorRefusalAt(uploadID, err, path, "")
	}
	// #3170 review, finding 1: the keys, as LoadState reads them, of the
	// whole state this summary reads a part of.
	missing, err := jsonkeys.Missing(data, &UploadState{})
	if err != nil {
		return StateSummary{}, fmt.Errorf("failed to parse state file (may be corrupted): %w", err)
	}
	f := requiredFields{missing: missing}
	if c := s.Settings; c != nil {
		s.Cycle, s.WriterID = c.Cycle, c.WriterID
		f.settings, f.frameSize, f.previous, f.cycle = true, c.FrameSize, c.PreviousUploadID, c.Cycle
		f.deletions, f.track, f.mixedRoots = bool(c.DeletedPaths), c.TrackDeletes, c.AllowMixedRoots != nil
	}
	if err := refuseIncomplete(uploadID, path, f); err != nil {
		return StateSummary{}, err
	}
	if s.UploadID != uploadID {
		return StateSummary{}, fmt.Errorf("upload ID mismatch: file says %s, expected %s", s.UploadID, uploadID)
	}
	return s.StateSummary, nil
}

// Notes is where a removal of local state says what it did beside the
// removal, a line each in the CLI's warning form (#1936), by kind (#3170
// review, round 7): Replaced, the note of a cache record it removed with
// the state as a sound replacement of it, as a parent snapshot that was
// damaged, or this release's own older form; and Warnings, what it
// couldn't remove. A command says both on the stderr it writes to
// (NotesTo); a cycle keeps each for its heartbeat, and logs each under its
// own label. Neither may be nil: no removal says a thing on a stderr its
// caller didn't give it.
type Notes struct {
	Replaced io.Writer
	Warnings io.Writer
}

// NotesTo is Notes that says both kinds on w.
func NotesTo(w io.Writer) Notes { return Notes{Replaced: w, Warnings: w} }

// DeleteStateNoting removes upload uploadID's state file from disk, and
// the parent snapshot beside it, saying on say what it did beside the
// removal. #3166 review round 5: the two are one unit. #3170 review, round
// 3: each is read first, and when a read refuses either (keep.MustKeep),
// both are kept as they are, and the error names each kept, with the way
// on. A removal judged the state file by its floor alone, which each caller
// judged, or none did, first, and removed the snapshot unread: a retire of
// a failed cycle removed a state it couldn't read at all. `cargoship
// resume clean <id>` removes them as asked (RemoveStateAsAsked). Round 4,
// finding 4: but the snapshot is a cache's record (keep.KindCache), whose
// state, its owner, is going, so one that is this release's own older form,
// or damaged, is removed with the state (keep.RemoveSound), and the note of
// that said on say.Replaced. Round 3 kept the state beside it, and `resume
// clean --completed` failed on a completed state until the snapshot was
// removed by hand. A later release's snapshot, one it can't read, and one a
// release before v0.58.0 saved keep both still. A snapshot it couldn't
// remove once the state is gone is a line on say.Warnings.
//
// Round 7: there is no form that says them on stderr unasked (DeleteState
// was one), so a cycle's removal can't lose them there.
func DeleteStateNoting(uploadID string, say Notes) error {
	return deleteStateNoting(uploadID, say, nil)
}

// deleteStateNoting is DeleteStateNoting, removing the snapshot with
// rmSnap, os.Remove when it is nil: a test's failure of that removal.
func deleteStateNoting(uploadID string, say Notes, rmSnap func(path string) error) error {
	state, snap, err := stateRecords(uploadID)
	if err != nil {
		return err
	}
	if err := keep.CheckSound("removed", state, snap); err != nil {
		return err
	}
	// #3170 review, round 6, finding 5: a snapshot with no state file beside
	// it is an orphan, which its note says.
	orphan := errors.Is(state.Read(), fs.ErrNotExist)
	// Remove state file
	if err := state.Remove(nil); err != nil {
		return fmt.Errorf("failed to delete state file: %w", err)
	}
	// #1625: and the snapshot the upload saved beside it, if any. The state
	// is gone, so one left behind is a warning, and `resume clean` removes it
	// later (CleanupOrphanedParentSnapshots).
	replaced, err := snap.RemoveSound(rmSnap)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(say.Warnings, "⚠️  Warning: the state of upload %s was deleted, but not its parent "+
			"snapshot: %s\n", uploadID, termsafe.Line(err.Error()))
	case replaced != "" && orphan:
		_, _ = fmt.Fprintf(say.Replaced, "⚠️  %s, which no resume state is left for\n", termsafe.Line(replaced))
	case replaced != "":
		_, _ = fmt.Fprintf(say.Replaced, "⚠️  %s, with the resume state of upload %s it was saved beside, which is "+
			"removed\n", termsafe.Line(replaced), uploadID)
	}
	return nil
}

// RemoveStateAsAsked removes upload uploadID's state and the snapshot
// beside it as its user asked, `cargoship resume clean <id>`, which is the
// way on from one a read refuses (#3170 review, round 3): whatever a read
// of either finds, but it keeps both when either is a later release's
// (floor.ErrNewer), which that release reads, and that is the error. A
// snapshot it couldn't remove once the state is gone is a warning line on
// warn (round 7: it was on stderr, unasked).
func RemoveStateAsAsked(uploadID string, warn io.Writer) error {
	state, snap, err := stateRecords(uploadID)
	if err != nil {
		return err
	}
	for _, r := range []keep.Record{state, snap} {
		if err := r.Read(); errors.Is(err, floor.ErrNewer) {
			return r.Kept("removed", err)
		}
	}
	if err := state.RemoveAsAsked(nil); err != nil {
		return fmt.Errorf("failed to delete state file: %w", err)
	}
	if err := snap.RemoveAsAsked(nil); err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  Warning: the state of upload %s was deleted, but not its parent snapshot: %s\n",
			uploadID, termsafe.Line(err.Error()))
	}
	return nil
}

// KeptState is the error of op, a removal of upload uploadID's local resume
// state or a write over it, as "removed", that err, a read of it, keeps
// (keep.MustKeep, #3170 review, round 3): it names the state and its file,
// and the way on, once, as DeleteStateNoting's and SaveState's do. It is for a
// caller that reads the state first, as a ghostship agent's retire of a
// failed cycle does, and a run that resumes an upload.
func KeptState(uploadID, op string, err error) error {
	state, _, serr := stateRecords(uploadID)
	if serr != nil {
		return err
	}
	return state.Kept(op, err)
}

// stateRecords returns the keep.Records of upload uploadID's state file
// and of the parent snapshot beside it.
func stateRecords(uploadID string) (state, snap keep.Record, err error) {
	if uploadID == "" {
		return keep.Record{}, keep.Record{}, fmt.Errorf("upload ID cannot be empty")
	}
	stateDir, err := GetStateDir()
	if err != nil {
		return keep.Record{}, keep.Record{}, fmt.Errorf("failed to get state directory: %w", err)
	}
	stateFile, err := statePath(stateDir, uploadID)
	if err != nil {
		return keep.Record{}, keep.Record{}, err
	}
	snapFile, err := parentSnapshotPath(stateDir, uploadID)
	if err != nil {
		return keep.Record{}, keep.Record{}, err
	}
	return stateRecord(uploadID, stateFile), snapshotRecord(uploadID, snapFile, false), nil
}

// MarkCompleted records in uploadID's state that its upload completed, for a
// state file that couldn't be deleted when it did (#1438): IsComplete then
// reports it, so no command offers to resume it and `resume clean --completed`
// removes it.
func MarkCompleted(uploadID string) error {
	state, err := LoadState(uploadID)
	if err != nil {
		return err
	}
	state.Completed = true
	return SaveState(state)
}

// MarkRefused records in uploadID's state that a run's check of parent, the
// version it builds on, refused the version it stored (#2055): what the check
// found of parent, and why it couldn't run, checkErr, when it couldn't
// (UploadState.RefusedParent, RefusedWhat and RefusedErr). It returns an
// error wrapping ErrStateNotFound when the upload has no state.
func MarkRefused(uploadID, parent, what, checkErr string) error {
	state, err := LoadState(uploadID)
	if err != nil {
		return err
	}
	state.RefusedParent, state.RefusedWhat, state.RefusedErr = parent, what, checkErr
	return SaveState(state)
}

// MarkFoundCompleted marks uploadID's local state completed (MarkCompleted)
// when a resume of the upload finds its final manifest stored (#1756), so
// there is nothing to resume. It returns what to say of the state, "" when
// there is none on this machine, or, when the state couldn't be marked, an
// error that names the files to delete. An upload killed between storing its
// manifest and removing its state (kill -9, the OOM killer, a crash, a closed
// SSH session) left a state not marked completed, which `resume clean
// --completed` didn't remove, and which every run of the source offered to
// resume, to be refused again.
//
// #1786 review round 2: the files named are the state file and the parent
// snapshot beside it (ParentSnapshotExtension), which an incremental upload
// saves; deleting the state file alone left that.
//
// #3166 review round 4: a state the format floor refuses is named by the
// floor (FloorRefusal), with the way on from it: it said to delete the
// files, one a later release saved, which that release reads, included.
func MarkFoundCompleted(uploadID string) (string, error) {
	err := MarkCompleted(uploadID)
	switch {
	case err == nil:
		return "Its local resume state is marked completed now, so nothing offers to resume it again, and " +
			"`cargoship resume clean --completed` removes it", nil
	case errors.Is(err, ErrStateNotFound):
		return "", nil
	}
	if refused := FloorRefusal(uploadID, err); refused != nil {
		return "", fmt.Errorf("the local resume state of upload %s couldn't be marked completed: %w", uploadID, refused)
	}
	where := "its state file, and the parent snapshot beside it if there is one"
	if dir, derr := GetStateDir(); derr == nil {
		p, perr := statePath(dir, uploadID)
		snap, serr := parentSnapshotPath(dir, uploadID)
		if perr == nil && serr == nil {
			where = fmt.Sprintf("%s, and %s if it is there", p, snap)
		}
	}
	return "", fmt.Errorf("the local resume state of upload %s couldn't be marked completed (%w), so `cargoship "+
		"resume clean --completed` doesn't remove it: delete %s", uploadID, err, where)
}

// CleanupOldStates removes state files older than the specified duration,
// and writes a warning line on warn for each state file it skipped, couldn't
// load or couldn't remove, and for parent snapshots it couldn't remove
// (#1906: they were printed on os.Stderr). Each starts "⚠️  Warning: ", as
// the CLI's own warnings do (#1936 review round 3). When it couldn't remove
// one, it returns the number it removed and an error that matches
// ErrNotRemoved (#2319).
func CleanupOldStates(maxAge time.Duration, warn io.Writer) (int, error) {
	states, skipped, err := ListStates()
	if err != nil {
		return 0, fmt.Errorf("failed to list states: %w", err)
	}
	for _, s := range skipped {
		_, _ = fmt.Fprintf(warn, "⚠️  Warning: %s\n", s)
	}

	cutoffTime := time.Now().Add(-maxAge)
	var ids []string
	for _, state := range states {
		// Delete if older than cutoff OR already complete
		if state.StartTime.Before(cutoffTime) || state.IsComplete() {
			ids = append(ids, state.UploadID)
		}
	}
	removed, err := RemoveStates(ids, maxAge, warn)
	return len(removed), err
}

// RemoveStates removes the state files of the uploads ids, as
// CleanupOldStates removes those it chose, then the parent snapshots no
// state is left for, last written more than maxAge ago, and writes a
// warning line on warn for each it couldn't remove. It returns the ids
// of the states it removed, and, when it couldn't remove one, an error
// that matches ErrNotRemoved. A caller that marks what it removes chooses
// the ids once, and removes exactly those (#3046 review, round 3), and
// takes as gone exactly the ones returned (round 4): a state directory
// that can't be searched fails both a removal and a look for the file.
//
// #3166 review round 4: an orphaned parent snapshot a later release saved,
// which CleanupOrphanedParentSnapshots keeps, is no warning: the error
// names it with the floor's refusal. #3170 review, round 3: as is one a
// release before v0.58.0 saved, which it keeps too, with the way on.
func RemoveStates(ids []string, maxAge time.Duration, warn io.Writer) ([]string, error) {
	var removed []string
	var refused []error
	failed := 0
	for _, id := range ids {
		if err := DeleteStateNoting(id, NotesTo(warn)); err != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  Warning: failed to delete old state %s: %v\n", id, err)
			failed++
			continue
		}
		removed = append(removed, id)
	}
	// #1625: and the parent snapshots no state is left for.
	_, notes, err := CleanupOrphanedParentSnapshots(maxAge)
	for _, note := range notes {
		_, _ = fmt.Fprintf(warn, "⚠️  %s\n", termsafe.Line(note)) // the CLI's warning form (#1936)
	}
	if err != nil {
		// #1936 review: a line for each snapshot it couldn't remove.
		errs := []error{err}
		if j, ok := err.(interface{ Unwrap() []error }); ok {
			errs = j.Unwrap()
		}
		for _, e := range errs {
			if floor.Refused(e) {
				refused = append(refused, e)
				continue
			}
			_, _ = fmt.Fprintf(warn, "⚠️  Warning: %v\n", e)
			failed++
		}
	}

	// #3170 review, round 7, finding 6: and the lock files no state is left
	// for, a crashed run's, each under its lock.
	SweepOrphanedLocks(warn)
	return removed, floor.Join(append([]error{NotRemovedError(failed)}, refused...)...) // #3166 review round 8
}

// ErrNotRemoved marks a cleanup that removed what it could, but not every
// state or parent snapshot it meant to (#2319). Each one it couldn't remove
// was warned of. Such a cleanup reported success, and resume clean exited 0.
var ErrNotRemoved = errors.New("not everything could be removed")

// NotRemovedError is the error of a cleanup that couldn't remove n of the
// states and parent snapshots it meant to: nil when n is 0, else one that
// matches ErrNotRemoved.
func NotRemovedError(n int) error {
	if n == 0 {
		return nil
	}
	return fmt.Errorf("%w: %d state file(s) or parent snapshot(s) are still in the state directory; "+
		"the warnings above name each, and why", ErrNotRemoved, n)
}

// CleanupOrphanedParentSnapshots removes the parent snapshots that no state
// file is left for, last written more than olderThan ago, and returns how many
// it removed (#1625). A snapshot outlives its state when the upload was killed
// before its first save, or when DeleteStateNoting couldn't remove it. A recent one
// may be a running upload's, which saves its state only once its first chunk
// is stored, so it is kept.
//
// The error says why the state directory can't be read, when it can't, and
// otherwise names each snapshot that couldn't be removed; the rest are
// removed and counted. #1906: those were printed on os.Stderr, and the error
// was nil, so an agent's log never had them.
//
// #3166 review round 4: one a later release saved (floor.ErrNewer) it
// keeps, as nothing removes what a later release wrote, and names in the
// error with the floor's refusal (ParentSnapshotFloorRefusal): it removed
// it unread. That release's clean removes it. #3170 review, round 3: so it
// keeps every one a read refuses (keep.MustKeep), and names each in the
// error, with the way on: to remove the file, no state being left for it,
// or, for a later release's, to upgrade.
//
// Round 4: but a snapshot is a cache's record (keep.KindCache), and an
// orphan's owner, its state, is gone, so one that is this release's own
// older form, or damaged, it removes soundly (keep.RemoveSound), and
// returns the note of each in notes, for the caller to say. It kept one,
// and the clean failed on it until the file was removed by hand. One a
// later release saved, one it can't read, and one a release before v0.58.0
// saved it keeps, as before.
func CleanupOrphanedParentSnapshots(olderThan time.Duration) (removed int, notes []string, err error) {
	stateDir, err := GetStateDir()
	if err != nil {
		return 0, nil, fmt.Errorf("failed to get state directory: %w", err)
	}
	entries, err := os.ReadDir(stateDir)
	if os.IsNotExist(err) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("failed to read state directory: %w", err)
	}
	cutoff := time.Now().Add(-olderThan)
	var failed []error
	for _, entry := range entries {
		uploadID, ok := strings.CutSuffix(entry.Name(), ParentSnapshotExtension)
		if !ok || entry.IsDir() || StateExists(uploadID) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		path, err := parentSnapshotPath(stateDir, uploadID)
		if err != nil {
			continue // not an upload's: nothing of this release's names it so
		}
		replaced, err := snapshotRecord(uploadID, path, true).RemoveSound(nil)
		switch {
		case errors.Is(err, keep.ErrKept):
			failed = append(failed, err)
			continue
		case err != nil:
			failed = append(failed, fmt.Errorf("failed to delete orphaned parent snapshot %s: %w", uploadID, err))
			continue
		case replaced != "":
			notes = append(notes, replaced+", which no resume state is left for")
		}
		removed++
	}
	return removed, notes, errors.Join(failed...)
}

// StateExists checks if a state file exists for the given upload ID
func StateExists(uploadID string) bool {
	if uploadID == "" {
		return false
	}

	stateDir, err := GetStateDir()
	if err != nil {
		return false
	}

	stateFile, err := statePath(stateDir, uploadID)
	if err != nil {
		return false
	}
	_, err = os.Stat(stateFile)
	return err == nil
}

// FindStateBySource finds a state file matching the source directory and
// destination. Returns nil if no matching state is found, and the state files
// ListStates skipped, which may be the one (#1906).
func FindStateBySource(sourceDir, bucket, prefix string) (*UploadState, []SkippedState, error) {
	states, skipped, err := ListStates()
	if err != nil {
		return nil, nil, err
	}

	// Normalize paths for comparison
	sourceDir = filepath.Clean(sourceDir)

	for _, state := range states {
		stateSrc := filepath.Clean(state.SourceDir)
		if stateSrc == sourceDir && state.Bucket == bucket && state.Prefix == prefix {
			return state, skipped, nil
		}
	}

	return nil, skipped, nil // No match found
}

// ErrInvalidUploadID is ValidateUploadID's error, and so that of every
// function here given an upload ID that can't name a state file.
var ErrInvalidUploadID = errors.New("invalid upload ID")

// ValidateUploadID returns an error wrapping ErrInvalidUploadID when uploadID
// can't name a state file: it is empty, "." or "..", or holds a path
// separator or "..", so it would place the file outside the state directory
// (#921). A command that takes an upload ID checks it with this before it
// makes a request (#1624 review), so a bad one is a usage error.
func ValidateUploadID(uploadID string) error {
	if uploadID == "" || uploadID == "." || uploadID == ".." ||
		strings.ContainsAny(uploadID, `/\`) || strings.Contains(uploadID, "..") {
		return fmt.Errorf("%w %q", ErrInvalidUploadID, uploadID)
	}
	return nil
}

// statePath returns the state file for uploadID inside stateDir, refusing an
// ID that would place it elsewhere (#921). The ID comes from user input or from
// the JSON of a state file found on disk, and was joined unchecked, so a crafted
// ID like "../x" made a removal of a state remove a file outside the state directory.
func statePath(stateDir, uploadID string) (string, error) {
	if err := ValidateUploadID(uploadID); err != nil {
		return "", err
	}
	return filepath.Join(stateDir, uploadID+StateFileExtension), nil
}
