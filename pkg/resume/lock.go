package resume

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/scttfrdmn/cargoship/internal/filelock"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// LockExtension is the extension of an upload's lock file, beside its state
// file in the state directory (#3137).
const LockExtension = ".lock"

// ErrLockUnwritable means LockUpload could neither find nor create the
// upload's lock file: the state directory can't be written.
var ErrLockUnwritable = errors.New("the local resume state directory can't be written")

// errLockGone is lockError's answer, at a first try, to a lock file that
// was there and that this process may not open, which was gone as it looked
// again: its holder released the lock, and removed it, in between. So the
// lock is tried again (#3155 review, rounds 6 and 7).
var errLockGone = errors.New("the lock file went away as it was looked at")

// UploadLockedError means another run of an upload on this machine holds its
// lock (#3137). The holder's host, pid and start time are what its lock file
// records; zero when it records none.
type UploadLockedError struct {
	UploadID string
	Path     string    // the lock file
	Host     string    // the holder's hostname, "" when the lock file doesn't say
	PID      int       // the holder's process id, 0 when the lock file doesn't say
	Started  time.Time // when the holder took the lock, zero when the lock file doesn't say
}

// Error names the upload, the holder as its lock file records it, and the
// recovery from a lock no process holds.
func (e *UploadLockedError) Error() string {
	return fmt.Sprintf("upload %s is already running on this machine: %s holds its lock, %s. Two runs of one "+
		"upload store at the same keys, and one's failure cleanup can delete what the other's manifest names "+
		"(#3137), so this one is refused. Let that run finish, or stop it, and run this again. %s", e.UploadID,
		e.Holder(), e.Path, e.StaleLock())
}

// Holder is the process that holds the lock, as its lock file records it:
// "another process (pid N on host H, started T)", with what it records of
// those, or "another process" when it records no pid (#3155 review, round
// 3: a delete's refusal names it too).
func (e *UploadLockedError) Holder() string {
	if e.PID <= 0 {
		return "another process"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "pid %d", e.PID)
	if e.Host != "" {
		fmt.Fprintf(&b, " on host %s", e.Host)
	}
	if !e.Started.IsZero() {
		fmt.Fprintf(&b, ", started %s", e.Started.UTC().Format(time.RFC3339))
	}
	return "another process (" + b.String() + ")"
}

// StaleLock is the recovery from a lock no process holds: none, as the
// system releases a lock as its process exits, but where the lock file is
// on a file system that keeps a lock past its process, removing the file.
//
// #3155 review, round 5: a lock file that records no holder is one a run
// may be taking right now, which records itself once it holds the lock, so
// the recovery says first to run again in a moment.
func (e *UploadLockedError) StaleLock() string {
	taking, gone := "", fmt.Sprintf("if no process %d is running", e.PID)
	if e.PID <= 0 {
		taking = "Its lock file records no holder yet, as when a run of it is taking the lock right now, which " +
			"records itself once it holds it: run this again in a moment. "
		gone = "if no run of it is going"
	}
	return fmt.Sprintf("%sA run that crashed holds no lock, since the system releases it as the process exits, "+
		"however it exits; %s, the lock file is on a file system that keeps a lock past its process, as some network "+
		"file systems do: remove it (rm %s), and run this again", taking, gone, shellarg.Quote(e.Path))
}

// UploadLock is a held lock on one upload's runs on this machine (#3137).
type UploadLock struct {
	l *filelock.Lock
}

// LockUpload takes the lock of upload uploadID's runs on this machine,
// without waiting, for a run of the upload to hold for its lifetime (#3137).
// Two runs of one upload store at the same keys, and one's failure cleanup
// could delete what the other's manifest names. The lock file is
// <uploadID>.lock in the state directory, and records the holder's host, pid
// and start time. When another process holds it, the error is a
// *UploadLockedError.
//
// The operating system releases the lock when its holder exits, however it
// exits, so a run that crashed holds none; the lock file it leaves is taken
// by the next run. The lock is per machine: a run of the upload on another
// host isn't excluded by it. Runs on two hosts are fenced in S3 from v0.59.0
// (#3112). When the lock file can be neither found nor created, as when
// there is no home directory to find the state directory in, or the state
// directory can't be searched or written, the error wraps
// ErrLockUnwritable, and names the directory and its fix.
//
// #3155 review, rounds 6 and 7: a lock file that was there and that this
// process may not open, which is gone as it looks again, or whose create
// was denied and whose reopen found none, is one its holder released, and
// removed, in between; so is a state directory removed as it locks. Each is
// tried once more, from the state directory's MkdirAll. A lock file that is
// gone again says to run again; a create denied again is ErrLockUnwritable.
// Any other fault that keeps it from telling what is there is refused.
func LockUpload(uploadID string) (*UploadLock, error) {
	return lockUpload(uploadID, true)
}

// LockUploadExisting takes the lock of upload uploadID's runs as LockUpload
// does, but makes no state directory (#3155 review, round 8): a dry run's,
// which under sudo, with HOME kept, would leave one root's, and every later
// run of the user refused. When the state directory isn't there, nothing
// is, and the error is a *NoStateDirError: every run takes the lock, so no
// run of this user holds it. Anything else the state directory's MkdirAll
// would refuse, it refuses with the same error.
func LockUploadExisting(uploadID string) (*UploadLock, error) {
	return lockUpload(uploadID, false)
}

// NoStateDirError is LockUploadExisting's error when the state directory,
// Dir, isn't there (#3155 review, round 8).
type NoStateDirError struct {
	Dir string
}

// Error names the directory.
func (e *NoStateDirError) Error() string {
	return "the local resume state directory, " + e.Dir + ", doesn't exist"
}

// lockUpload is LockUpload when mkdir, and LockUploadExisting otherwise.
func lockUpload(uploadID string, mkdir bool) (*UploadLock, error) {
	stateDir, path, err := lockPath(uploadID)
	if err != nil {
		return nil, err
	}
	l, err := takeLock(uploadID, stateDir, path, false, mkdir)
	if errors.Is(err, errLockGone) {
		l, err = takeLock(uploadID, stateDir, path, true, mkdir)
	}
	if err != nil {
		return nil, err
	}
	return &UploadLock{l: l}, nil
}

// takeLock is a try of LockUpload's, last or not, at the lock of upload
// uploadID's runs, at path in stateDir, which it makes when it isn't there
// and mkdir (readyStateDir). Its error is lockError's: errLockGone only for
// a try that isn't the last.
func takeLock(uploadID, stateDir, path string, last, mkdir bool) (*filelock.Lock, error) {
	if err := readyStateDir(stateDir, mkdir); err != nil {
		var missing *NoStateDirError
		if errors.As(err, &missing) {
			return nil, err
		}
		return nil, fmt.Errorf("lock upload %s: %w", uploadID, unwritableDir(stateDir, err))
	}
	l, err := tryLock(path, uploadLockOptions)
	if err != nil {
		return nil, lockError(uploadID, path, err, last)
	}
	return l, nil
}

// readyStateDir makes stateDir, as MkdirAll does, when mkdir. Otherwise it
// makes nothing (#3155 review, round 8): it returns a *NoStateDirError when
// nothing is at stateDir, nil for a directory, and for anything else the
// error MkdirAll would give, so a dry run's refusal is the delete's.
func readyStateDir(stateDir string, mkdir bool) error {
	if mkdir {
		return os.MkdirAll(stateDir, 0o700)
	}
	fi, err := os.Stat(stateDir) // through a link, as MkdirAll looks
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		return &fs.PathError{Op: "mkdir", Path: stateDir, Err: syscall.ENOTDIR}
	}
	_, lErr := lstat(stateDir)
	switch {
	case errors.Is(lErr, fs.ErrNotExist):
		return &NoStateDirError{Dir: stateDir}
	case lErr == nil: // a link to nothing, which MkdirAll's Mkdir finds there
		return &fs.PathError{Op: "mkdir", Path: stateDir, Err: syscall.EEXIST}
	}
	return err
}

// tryLock and lstat are filelock.TryLock and os.Lstat, which a test swaps
// for an answer a file system gives only in a race, or on a fault (#3155
// review, round 6).
var (
	tryLock = filelock.TryLock
	lstat   = os.Lstat
)

// uploadLockOptions are the options of an upload's lock (filelock.TryLock).
var uploadLockOptions = filelock.Options{
	Name: "upload lock", Owner: "cargoship", Again: "run it again", Unwritable: ErrLockUnwritable,
}

// lockPath is the state directory, and the lock file in it, of upload
// uploadID's runs. An ID that can't name a state file is refused with an
// error wrapping ErrInvalidUploadID: no run of it takes a lock.
func lockPath(uploadID string) (stateDir, path string, err error) {
	stateDir, err = GetStateDir()
	if err != nil {
		// #3155 review: no home directory to find, as for a systemd system
		// service with HOME unset, is no state directory to write either.
		return "", "", fmt.Errorf("%w: there is no home directory to find it in (%w): set HOME (USERPROFILE on "+
			"Windows) to the home directory of the user that runs the upload", ErrLockUnwritable, err)
	}
	path, err = statePath(stateDir, uploadID)
	if err != nil {
		return "", "", err
	}
	return stateDir, strings.TrimSuffix(path, StateFileExtension) + LockExtension, nil
}

// lockError is the error of upload uploadID's lock at path for err, what
// filelock.TryLock gave as it took it, at a try that is the last or not: a
// *UploadLockedError when another process holds it, and a
// *LockUnopenableError when the file is there but can't be opened (#3155
// review, round 4).
//
// Rounds 5 to 7: a lock file that can't be created, where its reopen found
// none (ErrLockUnwritable), is the state directory's, which can't be
// written (unwritableDir), at the last try; at a first, it may be one its
// holder removed between the two, so it is tried again (errLockGone). So
// is a lock file that may not be opened, at a first try, when an Lstat of
// it finds none. One that an Lstat is refused too is the state directory's,
// which can't be searched; none found at the last try says to run again
// (goneTwice); any other answer of the Lstat is refused.
func lockError(uploadID, path string, err error, last bool) error {
	var held *filelock.HeldError
	switch {
	case errors.As(err, &held):
		h := held.Holder
		return &UploadLockedError{UploadID: uploadID, Path: path, Host: h.Host, PID: h.PID, Started: h.Started}
	case errors.Is(err, ErrLockUnwritable) && !last:
		return errLockGone
	case errors.Is(err, ErrLockUnwritable):
		return fmt.Errorf("lock upload %s: %w", uploadID, unwritableDir(filepath.Dir(path), err))
	case !errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("lock upload %s: %w", uploadID, err)
	}
	_, lErr := lstat(path)
	switch {
	case lErr == nil:
		return &LockUnopenableError{UploadID: uploadID, Path: path, Err: err}
	case errors.Is(lErr, fs.ErrPermission):
		return fmt.Errorf("lock upload %s: %w", uploadID, unwritableDir(filepath.Dir(path), lErr))
	case errors.Is(lErr, fs.ErrNotExist) && !last:
		return errLockGone
	case errors.Is(lErr, fs.ErrNotExist):
		return goneTwice(uploadID, path)
	}
	return fmt.Errorf("lock upload %s: its lock file, %s, can't be opened (%w), and what is there can't be told "+
		"(%w)", uploadID, path, err, lErr)
}

// goneTwice is the error of upload uploadID's lock at path when, at each of
// two tries, the lock file was there, and this process may not open it,
// and it was gone as it looked again (errLockGone): runs of the upload are
// taking the lock, or releasing it, right now (#3155 review, round 6).
func goneTwice(uploadID, path string) error {
	return fmt.Errorf("lock upload %s: its lock file, %s, was there and couldn't be opened, and was gone as it "+
		"looked again, twice: a run of it is taking the lock, or releasing it, right now, so whether one holds it "+
		"can't be told: run this again in a moment", uploadID, path)
}

// unwritableDir is the error, wrapping ErrLockUnwritable, of dir, the state
// directory, which a lock can't be taken in for err (#3155 review, round
// 5): it names the directory, why, and the fix. Round 7: for a directory
// this user may not search, write or make, as one a run under sudo made
// root's, or a home directory it can't write, the fix makes the directory,
// and gives it, and the ~/.cargoship it is in, back to this user, at their
// own paths, whatever of them is there; for one that is there but isn't a
// directory, as a symbolic link to nothing, it moves it aside.
func unwritableDir(dir string, err error) error {
	why := err
	var pe *fs.PathError
	if errors.As(err, &pe) {
		why = pe.Err
	}
	parent := filepath.Dir(dir)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%w: %s can't be searched or written by this user (%v), as when a run under sudo made "+
			"it, or the directory it is in, root's, or this user can't write its home directory: make it, and give "+
			"it, and %s, back to this user, with the mode that lets only this user in (sudo mkdir -p %s, then "+
			"sudo chown -R \"$USER\" %s, then chmod 700 %s %s)", ErrLockUnwritable, dir, why, parent,
			shellarg.Quote(dir), shellarg.Quote(parent), shellarg.Quote(parent), shellarg.Quote(dir))
	case errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTDIR):
		bad := dir
		if fi, lErr := lstat(dir); lErr != nil || fi.IsDir() {
			bad = parent // it is the directory dir is in that isn't one
		}
		return fmt.Errorf("%w: %s is there but isn't a directory (%v), as a symbolic link to nothing isn't: move "+
			"it aside (mv %s %s), and run this again", ErrLockUnwritable, bad, why, shellarg.Quote(bad),
			shellarg.Quote(bad+".old"))
	}
	return fmt.Errorf("%w: %s (%v)", ErrLockUnwritable, dir, why)
}

// LockUnopenableError means the lock file of upload UploadID's runs on this
// machine is there, at Path, but this process may not open it (Err), as one
// a run of the upload as another user left, root's under sudo (#3155 review,
// round 4). Whether a run holds the lock can't be told, and a run of the
// upload as that user may still be going, so what needs the lock is refused.
type LockUnopenableError struct {
	UploadID string
	Path     string
	Err      error
}

// Error names the file, why it can't be opened, and the way on: as for a
// stale lock (UploadLockedError.StaleLock), check that no run of the upload
// is going, then remove the file.
func (e *LockUnopenableError) Error() string {
	why := e.Err
	var pe *fs.PathError
	if errors.As(e.Err, &pe) {
		why = pe.Err
	}
	return fmt.Sprintf("the lock file of upload %s's runs on this machine, %s, is there but can't be opened (%v), so "+
		"whether a run of it holds the lock can't be told: a run of it as another user, as root under sudo, leaves "+
		"such a file, and may still be going. Check that no cargoship process of upload %s is running, as any user; "+
		"then remove the file (rm %s, with sudo if rm is refused), and run this again", e.UploadID, e.Path, why,
		e.UploadID, shellarg.Quote(e.Path))
}

// Unwrap returns why the file can't be opened.
func (e *LockUnopenableError) Unwrap() error { return e.Err }

// Release releases the lock and removes its lock file. It is safe to call
// more than once.
func (u *UploadLock) Release() error {
	if u == nil || u.l == nil {
		return nil
	}
	err := u.l.Remove()
	u.l = nil
	return err
}
