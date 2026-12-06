package fleet

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// errLockHeld is what lockFile returns when another open file holds the lock.
var errLockHeld = errors.New("lock held")

// ErrBaselineDirUnwritable means Lock could neither find nor create the lock
// file: the baseline directory can't be written. Save can't write a baseline
// there either, so no agent can replace one there, with or without the lock
// (#1614), and an agent adopts only a config it can save (#1419).
var ErrBaselineDirUnwritable = errors.New("the fleet config baseline directory can't be written")

// BaselineLockedError means another process holds a writer's baseline lock
// (#1614): an agent for the same writer and control location is running.
type BaselineLockedError struct {
	Path     string // the lock file
	WriterID string
	Control  string
	PID      int // the holder's process id, 0 when the lock file doesn't say
}

func (e *BaselineLockedError) Error() string {
	holder := "another process"
	if e.PID > 0 {
		holder = fmt.Sprintf("another process (pid %d)", e.PID)
	}
	return fmt.Sprintf("%s holds the lock %s for writer %q at %s", holder, e.Path, e.WriterID, e.Control)
}

// BaselineLock is a held lock on one writer's baseline (#1614). The operating
// system releases it when the process exits, however it exits.
type BaselineLock struct {
	f *os.File
}

// LockPath returns the lock file for writerID at control, next to its
// baseline file.
func (s *BaselineStore) LockPath(control, writerID string) string {
	return strings.TrimSuffix(s.Path(control, writerID), ".json") + ".lock"
}

// Lock takes the exclusive lock on the baseline of writerID at control, without
// waiting, and writes this process's id into the lock file (#1614). Two agents
// for one writer share its baseline, and the one on an older config could save
// it over a newer one. The lock is advisory, and is held until Close or the
// process exits. When another process holds it, the error is a
// *BaselineLockedError naming that process's id. The lock file stays behind;
// a later Lock reuses it.
//
// A lock file that exists but can't be written, as on a read-only file
// system, is locked opened for reading. When there is none and it can't be
// created, the error wraps ErrBaselineDirUnwritable.
//
// A lock file on a network file system (NFS, SMB) may not be seen as locked
// by another host, so keep the baseline directory on a local disk.
func (s *BaselineStore) Lock(control, writerID string) (*BaselineLock, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create %s: %w", ErrBaselineDirUnwritable, s.dir, err)
	}
	path := s.LockPath(control, writerID)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- a fixed name under the agent's own state directory
	if err != nil {
		rf, rErr := os.Open(path) // #nosec G304 -- as above
		switch {
		case errors.Is(rErr, fs.ErrNotExist):
			return nil, fmt.Errorf("%w: create %s: %w", ErrBaselineDirUnwritable, path, err)
		case rErr != nil:
			return nil, fmt.Errorf("open fleet config baseline lock %s: %w", path, err)
		}
		f = rf
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		if errors.Is(err, errLockHeld) {
			return nil, &BaselineLockedError{Path: path, WriterID: writerID, Control: control, PID: lockHolder(path)}
		}
		return nil, fmt.Errorf("lock fleet config baseline %s: %w", path, err)
	}
	// The pid is only for the refusal a second agent prints; the lock is
	// held whether or not it was written.
	if f.Truncate(0) == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return &BaselineLock{f: f}, nil
}

// Close releases the lock.
func (l *BaselineLock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	uErr := unlockFile(l.f)
	cErr := l.f.Close()
	l.f = nil
	if uErr != nil {
		return fmt.Errorf("unlock fleet config baseline: %w", uErr)
	}
	return cErr
}

// lockHolder reads the process id the holder wrote into the lock file, 0 when
// it can't be read: the holder may not have written it yet.
func lockHolder(path string) int {
	data, err := os.ReadFile(path) // #nosec G304 -- a fixed name under the agent's own state directory
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}
