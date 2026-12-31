package resume

import (
	"errors"
	"fmt"
	"os"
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
func (e *UploadLockedError) StaleLock() string {
	gone := "if no run of it is going"
	if e.PID > 0 {
		gone = fmt.Sprintf("if no process %d is running", e.PID)
	}
	return fmt.Sprintf("A run that crashed holds no lock, since the system releases it as the process exits, "+
		"however it exits; %s, the lock file is on a file system that keeps a lock past its process, as some network "+
		"file systems do: remove it (rm %s), and run this again", gone, shellarg.Quote(e.Path))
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
// wraps ErrLockUnwritable.
func LockUpload(uploadID string) (*UploadLock, error) {
	stateDir, err := GetStateDir()
	if err != nil {
		// #3155 review: no home directory to find, as for a systemd system
		// service with HOME unset, is no state directory to write either.
		return nil, fmt.Errorf("%w: %w", ErrLockUnwritable, err)
	}
	path, err := statePath(stateDir, uploadID)
	if err != nil {
		return nil, err
	}
	path = strings.TrimSuffix(path, StateFileExtension) + LockExtension
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create %s: %w", ErrLockUnwritable, stateDir, err)
	}
	l, err := filelock.TryLock(path, filelock.Options{
		Name: "upload lock", Owner: "cargoship", Again: "run it again", Unwritable: ErrLockUnwritable,
	})
	var held *filelock.HeldError
	switch {
	case errors.As(err, &held):
		h := held.Holder
		return nil, &UploadLockedError{UploadID: uploadID, Path: path, Host: h.Host, PID: h.PID, Started: h.Started}
	case err != nil:
		return nil, fmt.Errorf("lock upload %s: %w", uploadID, err)
	}
	return &UploadLock{l: l}, nil
}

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
