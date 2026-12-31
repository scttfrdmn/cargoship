package fleet

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/internal/filelock"
)

// ErrBaselineDirUnwritable means Lock could neither find nor create the lock
// file: the baseline directory can't be written. Save can't write a baseline
// there either, so no agent can replace one there, with or without the lock
// (#1614), and an agent adopts only a config it can save (#1419).
var ErrBaselineDirUnwritable = errors.New("the fleet config baseline directory can't be written")

// ErrBaselineLockNotRegular means something other than a regular file is at a
// writer's lock path: a symbolic link, a directory, a named pipe, a hard link
// (a regular file with another name, #1719 follow-up), or on
// Windows a reparse point (review round 2 of #1614). The agent truncates and
// writes its lock file, so Lock refuses to open one that could name another
// file, and leaves it as it is. It is filelock.ErrNotRegular.
var ErrBaselineLockNotRegular = filelock.ErrNotRegular

// BaselineLockedError means another process holds a writer's baseline lock
// (#1614): an agent for the same writer and control location is running.
//
// The holder's host, pid and start time are what its lock file records. They
// are zero when the file records no holder, or when it couldn't have been
// written: a lock file opened read-only holds only what an earlier holder
// left (review round 2 of #1614).
type BaselineLockedError struct {
	Path     string // the lock file
	WriterID string
	Control  string
	Host     string    // the holder's hostname, "" when the lock file doesn't say
	PID      int       // the holder's process id on Host, 0 when the lock file doesn't say
	Started  time.Time // when the holder took the lock, zero when the lock file doesn't say
}

func (e *BaselineLockedError) Error() string {
	holder := "another process"
	if e.PID > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "pid %d", e.PID)
		if e.Host != "" {
			fmt.Fprintf(&b, " on host %s", e.Host)
		}
		if !e.Started.IsZero() {
			fmt.Fprintf(&b, ", started %s", e.Started.UTC().Format(time.RFC3339))
		}
		holder = "another process (" + b.String() + ")"
	}
	return fmt.Sprintf("%s holds the lock %s for writer %q at %s", holder, e.Path, e.WriterID, e.Control)
}

// BaselineLock is a held lock on one writer's baseline (#1614). The operating
// system releases it when the process exits, however it exits.
type BaselineLock struct {
	l *filelock.Lock
}

// LockPath returns the lock file for writerID at control, next to its
// baseline file.
func (s *BaselineStore) LockPath(control, writerID string) string {
	return strings.TrimSuffix(s.Path(control, writerID), ".json") + ".lock"
}

// Lock takes the exclusive lock on the baseline of writerID at control, without
// waiting, and records this process in the lock file as host=<hostname>
// pid=<n> started=<RFC3339> (#1614). Two agents for one writer share its
// baseline, and the one on an older config could save it over a newer one.
// The lock is advisory, and is held until Close or the process exits. When
// another process holds it, the error is a *BaselineLockedError with the
// holder its lock file records. The lock file stays behind; a later Lock
// reuses it.
//
// A lock file that exists but can't be written, as on a read-only file
// system, is locked opened for reading, and records nothing: a refusal then
// names no holder, as what the file says was left by an earlier one. When
// there is none and it can't be created, the error wraps
// ErrBaselineDirUnwritable. Anything at the lock path that isn't a regular
// file, or is a hard link, is refused with an error wrapping
// ErrBaselineLockNotRegular.
//
// A lock file on a network file system (NFS, SMB) may not be seen as locked
// by another host, so keep the baseline directory on a local disk.
func (s *BaselineStore) Lock(control, writerID string) (*BaselineLock, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create %s: %w", ErrBaselineDirUnwritable, s.dir, err)
	}
	path := s.LockPath(control, writerID)
	l, err := filelock.TryLock(path, filelock.Options{
		Name: "fleet config baseline lock", Owner: "the agent", Again: "start the agent again",
		Unwritable: ErrBaselineDirUnwritable, BeforeLock: s.beforeLock,
	})
	var held *filelock.HeldError
	switch {
	case errors.As(err, &held):
		h := held.Holder
		return nil, &BaselineLockedError{Path: path, WriterID: writerID, Control: control, Host: h.Host, PID: h.PID,
			Started: h.Started}
	case err != nil:
		return nil, err
	}
	return &BaselineLock{l: l}, nil
}

// Close releases the lock.
func (l *BaselineLock) Close() error {
	if l == nil {
		return nil
	}
	return l.l.Close()
}
