package resume

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// CleanupOrphanedLocks removes the lock files of the uploads' runs that no
// resume state is left for, each under its lock (#3170 review, round 7,
// finding 6). A run that crashed leaves the lock file of its upload's
// runs, which no process holds, and the state's removal, a retire's of a
// failed cycle or one by hand, left it for good. Removing it unlocked would
// break the exclusion the lock is for (#3137), so it takes each one's lock
// as a run takes it, making no state directory (LockUploadExisting), looks
// again holding it that no state is there, and releases it, which removes
// the file. One a run holds is a run's that is going, which saves its state
// once its first chunk is stored, so it is kept, and so is one whose state
// is there by the take. One it can't take, or can't remove, it keeps, and
// names in the error. It returns how many it removed.
func CleanupOrphanedLocks() (removed int, err error) {
	stateDir, err := GetStateDir()
	if err != nil {
		return 0, fmt.Errorf("failed to get state directory: %w", err)
	}
	entries, err := os.ReadDir(stateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to read state directory: %w", err)
	}
	var failed []error
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), LockExtension)
		if !ok || entry.IsDir() {
			continue
		}
		if gone, err := stateGone(stateDir, id); err != nil || !gone {
			failed = appendLockKept(failed, id, err)
			continue
		}
		ok, err := removeOrphanedLock(stateDir, id)
		failed = appendLockKept(failed, id, err)
		if ok {
			removed++
		}
	}
	return removed, errors.Join(failed...)
}

// removeOrphanedLock takes the lock of upload id's runs, and releases it,
// removing its file, when no state of the upload is there holding it. It
// reports whether it removed the file; a lock a run holds, and one of no
// upload, it leaves with no error.
func removeOrphanedLock(stateDir, id string) (bool, error) {
	l, err := LockUploadExisting(id)
	var locked *UploadLockedError
	var noDir *NoStateDirError
	switch {
	case errors.As(err, &locked), errors.As(err, &noDir), errors.Is(err, ErrInvalidUploadID):
		return false, nil // a run's that is going; or no state directory now, or no upload's
	case err != nil:
		return false, err
	}
	if gone, err := stateGone(stateDir, id); err != nil || !gone {
		return false, errors.Join(err, l.Unlock()) // a run saved its state before the take
	}
	return true, l.Release()
}

// stateGone reports whether no resume state of upload id is in stateDir,
// and the error of a look that can't tell.
func stateGone(stateDir, id string) (bool, error) {
	path, err := statePath(stateDir, id)
	if err != nil {
		return false, nil // no upload's: nothing of this release names it so
	}
	_, err = os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case err != nil:
		return false, err
	}
	return false, nil
}

// appendLockKept adds to failed, when err is one, that the lock file of
// upload id's runs is kept, and why.
func appendLockKept(failed []error, id string, err error) []error {
	if err == nil {
		return failed
	}
	return append(failed, fmt.Errorf("kept the lock file of upload %s's runs, which no resume state is left for: %w",
		id, err))
}

// SweepOrphanedLocks is CleanupOrphanedLocks for a command that says what
// it kept on warn: a line, in the CLI's warning form (#1936), for each lock
// file it couldn't take or remove. A lock file kept fails no clean: the
// clean removes states and snapshots, and the next sweep tries it again. It
// returns how many it removed.
func SweepOrphanedLocks(warn io.Writer) int {
	removed, err := CleanupOrphanedLocks()
	for _, e := range unjoin(err) {
		_, _ = fmt.Fprintf(warn, "⚠️  Warning: %s\n", termsafe.Line(e.Error()))
	}
	return removed
}

// unjoin is the errors err joins, or err alone, or none for nil.
func unjoin(err error) []error {
	if err == nil {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}
