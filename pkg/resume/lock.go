package resume

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// ErrNoLockHeld is what an error wrapping ErrLockUnwritable also wraps when
// whether a run holds the lock can be told all the same: no lock file is
// there, in a state directory that can be searched, or there is no state
// directory (#3155 review, round 6). A run goes on without a lock it can't
// take for any ErrLockUnwritable; a delete only for this one.
var ErrNoLockHeld = errors.New("no lock file is there, so no run holds the lock")

// errLockGone is lockError's answer to a lock file this process may not
// open, which is gone as it looks again: its holder released the lock, and
// removed it, in between, so the lock is tried again.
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
// there is no home directory to find the state directory in, the error
// wraps ErrLockUnwritable; and ErrNoLockHeld too when no run can hold the
// lock: no lock file is in a state directory this process can search, or
// there is no state directory (#3155 review, round 6).
//
// Round 6: a lock file this process may not open, which is gone as it
// looks again, is tried once more; when that finds the same, the error says
// to run again. Any other fault that keeps it from telling what is there is
// refused, wrapping neither.
func LockUpload(uploadID string) (*UploadLock, error) {
	stateDir, path, err := lockPath(uploadID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("lock upload %s: %w", uploadID, unmadeDir(stateDir, err))
	}
	for range 2 {
		l, err := tryLock(path, uploadLockOptions)
		if err == nil {
			return &UploadLock{l: l}, nil
		}
		if lerr := lockError(uploadID, path, "lock", err); !errors.Is(lerr, errLockGone) {
			return nil, lerr
		}
	}
	return nil, goneTwice(uploadID, path, "lock")
}

// ProbeUpload reports whether a run of upload uploadID on this machine holds
// the lock of its runs, as LockUpload finds it, without taking it or creating
// anything (#3155 review, round 4): a dry run's look, a shared lock released
// at once (filelock.Probe), which reaches LockUpload's verdict on the same
// file (round 5). It returns nil when no lock file is there, or none holds
// it, and the errors LockUpload returns otherwise: a *UploadLockedError when
// a run holds it, a *LockUnopenableError for one that is there but can't be
// opened, and one wrapping ErrLockUnwritable, not ErrNoLockHeld, for a
// state directory that can't be searched, or no home directory to look in
// (round 6).
func ProbeUpload(uploadID string) error {
	_, path, err := lockPath(uploadID)
	if err != nil {
		return err
	}
	for range 2 {
		held, err := probeLock(path, uploadLockOptions)
		if held != nil {
			err = held
		}
		if err == nil {
			return nil
		}
		if lerr := lockError(uploadID, path, "look at the lock of", err); !errors.Is(lerr, errLockGone) {
			return lerr
		}
	}
	return goneTwice(uploadID, path, "look at the lock of")
}

// tryLock, probeLock and lstat are filelock.TryLock, filelock.Probe and
// os.Lstat, which a test swaps for an answer a file system gives only in a
// race, or on a fault (#3155 review, round 6).
var (
	tryLock   = filelock.TryLock
	probeLock = filelock.Probe
	lstat     = os.Lstat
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
// filelock gave as it took or looked at it (doing): a *UploadLockedError
// when another process holds it, and a *LockUnopenableError when the file is
// there but can't be opened (#3155 review, round 4). Round 5: a lock file
// that can't be created is the state directory's, which can't be written
// (ErrLockUnwritable, unwritableDir). Round 6: so is a lock file this
// process may not open only when an Lstat of it is refused too, as in a
// state directory it can't search: whether a run holds the lock can't be
// told then. One that is gone as the Lstat looks is tried again
// (errLockGone), and any other answer of the Lstat is refused. A lock file
// that can't be created, where no lock file is, wraps ErrNoLockHeld.
func lockError(uploadID, path, doing string, err error) error {
	var held *filelock.HeldError
	switch {
	case errors.As(err, &held):
		h := held.Holder
		return &UploadLockedError{UploadID: uploadID, Path: path, Host: h.Host, PID: h.PID, Started: h.Started}
	case errors.Is(err, ErrLockUnwritable):
		return fmt.Errorf("%s upload %s: %w, and %w", doing, uploadID, unwritableDir(filepath.Dir(path), err),
			ErrNoLockHeld)
	case !errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%s upload %s: %w", doing, uploadID, err)
	}
	_, lErr := lstat(path)
	switch {
	case lErr == nil:
		return &LockUnopenableError{UploadID: uploadID, Path: path, Err: err}
	case errors.Is(lErr, fs.ErrPermission):
		return fmt.Errorf("%s upload %s: %w", doing, uploadID, unwritableDir(filepath.Dir(path), lErr))
	case errors.Is(lErr, fs.ErrNotExist):
		return errLockGone
	}
	return fmt.Errorf("%s upload %s: its lock file, %s, can't be opened (%w), and what is there can't be told "+
		"(%w)", doing, uploadID, path, err, lErr)
}

// goneTwice is the error of upload uploadID's lock at path when, at each of
// two tries (doing), the lock file was there, and this process may not open
// it, and it was gone as it looked again (errLockGone): runs of the upload
// are taking the lock, or releasing it, right now (#3155 review, round 6).
func goneTwice(uploadID, path, doing string) error {
	return fmt.Errorf("%s upload %s: its lock file, %s, was there and couldn't be opened, and was gone as it "+
		"looked again, twice: a run of it is taking the lock, or releasing it, right now, so whether one holds it "+
		"can't be told: run this again in a moment", doing, uploadID, path)
}

// unmadeDir is the error of dir, the state directory, which MkdirAll
// couldn't make for err (#3155 review, round 6). It wraps ErrLockUnwritable,
// and ErrNoLockHeld too when dir isn't there, as no lock file is then.
func unmadeDir(dir string, err error) error {
	_, lErr := lstat(dir)
	switch {
	case errors.Is(lErr, fs.ErrNotExist):
		return fmt.Errorf("%w, and %w", unwritableDir(dir, err), ErrNoLockHeld)
	case errors.Is(lErr, fs.ErrPermission):
		return unwritableDir(dir, lErr)
	}
	return unwritableDir(dir, err)
}

// unwritableDir is the error, wrapping ErrLockUnwritable, of dir, the state
// directory, which a lock can't be taken in for err (#3155 review, round 5):
// it names the directory, why, and, for a directory this user may not
// search or write, as one a run under sudo made root's, how to give it, and
// the ~/.cargoship it is in, back.
func unwritableDir(dir string, err error) error {
	why := err
	var pe *fs.PathError
	if errors.As(err, &pe) {
		why = pe.Err
	}
	if !errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w: %s (%v)", ErrLockUnwritable, dir, why)
	}
	return fmt.Errorf("%w: %s can't be searched or written by this user (%v), as when a run under sudo made it, "+
		"or the directory it is in, root's: give them back to this user, and the mode that lets only this user in "+
		"(sudo chown -R \"$USER\" %s, then chmod 700 %s)", ErrLockUnwritable, dir, why,
		shellarg.Quote(filepath.Dir(dir)), shellarg.Quote(dir))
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
