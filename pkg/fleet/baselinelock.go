package fleet

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

// errLockHeld is what lockFile returns when another open file holds the lock.
var errLockHeld = errors.New("lock held")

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
// file, and leaves it as it is.
var ErrBaselineLockNotRegular = errors.New("not a regular file")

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
	f *os.File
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
	f, readOnly, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	if s.beforeLock != nil {
		s.beforeLock(path)
	}
	if err := lockFile(f); err != nil {
		defer func() { _ = f.Close() }()
		if !errors.Is(err, errLockHeld) {
			return nil, fmt.Errorf("lock fleet config baseline %s: %w", path, err)
		}
		held := &BaselineLockedError{Path: path, WriterID: writerID, Control: control}
		// A lock file this process can't write, its holder couldn't write
		// either. The record is read from the file this process opened, so
		// a link put at the path since isn't followed.
		if r := readLockRecord(f); r != nil && !readOnly {
			held.Host, held.PID, held.Started = r.Host, r.PID, r.Started
		}
		return nil, held
	}
	// #1769 review: checked again now the lock is held. A name made for the
	// file since the open, or the file's removal, would otherwise go unseen.
	if err := checkLockLinks(f, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	// The record is only for the refusal a second agent prints; the lock is
	// held whether or not it was written. Between the lock and the write the
	// file still holds the previous holder's record, whose start time then
	// gives it away.
	if !readOnly && f.Truncate(0) == nil {
		_, _ = f.WriteAt(lockRecord(time.Now()), 0)
	}
	return &BaselineLock{f: f}, nil
}

// openLockFile opens the lock file at path for reading and writing, creating
// it, or, when it can't be written, for reading only (readOnly). It refuses,
// with an error wrapping ErrBaselineLockNotRegular, anything at path that
// isn't a regular file (review round 2 of #1614): the open doesn't follow a
// symbolic link (openLock), and what it opened must be a regular file, so the
// agent can't be made to truncate and write another file, or to create one.
func openLockFile(path string) (f *os.File, readOnly bool, err error) {
	f, err = openLock(path, true)
	if err != nil {
		// Checked before the read-only open, which would wait on a named
		// pipe for a writer.
		if fi, lErr := os.Lstat(path); lErr == nil && !fi.Mode().IsRegular() {
			return nil, false, lockNotRegular(path, fi.Mode())
		}
		rf, rErr := openLock(path, false)
		switch {
		case errors.Is(rErr, fs.ErrNotExist):
			return nil, false, fmt.Errorf("%w: create %s: %w", ErrBaselineDirUnwritable, path, err)
		case rErr != nil:
			return nil, false, fmt.Errorf("open fleet config baseline lock %s: %w", path, err)
		}
		f, readOnly = rf, true
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, false, fmt.Errorf("stat fleet config baseline lock %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, false, lockNotRegular(path, fi.Mode())
	}
	if err := checkLockLinks(f, path); err != nil {
		_ = f.Close()
		return nil, false, err
	}
	return f, readOnly, nil
}

// checkLockLinks refuses the open lock file f, at path, unless path is its
// one name (#1719 follow-up): a hard link is a regular file, and the open,
// which doesn't follow a symbolic link, opens it all the same, so the agent
// truncated and wrote the file's other name. A file with no name left, one
// removed since it was opened, is refused too: a lock on it excludes no agent
// that creates the file afresh. Lock checks again once it holds the lock
// (#1769 review), so a name made or removed in between is seen.
func checkLockLinks(f *os.File, path string) error {
	n, err := linkCount(f)
	if err != nil {
		return fmt.Errorf("stat fleet config baseline lock %s: %w", path, err)
	}
	switch {
	case n == 0:
		return fmt.Errorf("fleet config baseline lock %s was removed as it was opened; start the agent again", path)
	case n != 1:
		return lockHardLinked(path, n)
	}
	return nil
}

// lockHardLinked is the refusal of a lock file with n names.
func lockHardLinked(path string, n uint64) error {
	return fmt.Errorf("fleet config baseline lock %s is a hard link (one of %d names of one file), %w of its own (#1614): the agent "+
		"writes its lock file, so it won't open one that could name another file. Remove it, and check what put it "+
		"there; the agent creates the lock file afresh", path, n, ErrBaselineLockNotRegular)
}

// lockNotRegular is the refusal of a lock path that holds mode's kind of file.
func lockNotRegular(path string, mode fs.FileMode) error {
	what := "something else"
	switch {
	case mode&fs.ModeSymlink != 0:
		what = "a symbolic link"
	case mode.IsDir():
		what = "a directory"
	case mode&fs.ModeNamedPipe != 0:
		what = "a named pipe"
	case mode&fs.ModeSocket != 0:
		what = "a socket"
	case mode&fs.ModeDevice != 0:
		what = "a device"
	case mode&fs.ModeIrregular != 0:
		what = "a reparse point"
	}
	return fmt.Errorf("fleet config baseline lock %s is %s, %w (#1614): the agent writes its lock file, so it won't "+
		"open one that could name another file. Remove it, and check what put it there; the agent creates the lock "+
		"file afresh", path, what, ErrBaselineLockNotRegular)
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

// maxLockRecord bounds the lock record read back: a whole one is under 300
// bytes.
const maxLockRecord = 512

// lockHolderRecord is the holder a lock file records (review round 2 of
// #1614): host=<hostname> pid=<n> started=<RFC3339>, the host left out when
// the holder has no hostname a record can carry.
type lockHolderRecord struct {
	Host    string
	PID     int
	Started time.Time
}

// lockRecord is this process's lock record, taken at now.
func lockRecord(now time.Time) []byte {
	rec := fmt.Sprintf("pid=%d started=%s\n", os.Getpid(), now.UTC().Format(time.RFC3339))
	if host, err := os.Hostname(); err == nil && validLockHost(host) {
		rec = "host=" + host + " " + rec
	}
	return []byte(rec)
}

// readLockRecord reads the record at the start of f, nil when there is no
// whole one: the holder may not have written it yet.
func readLockRecord(f *os.File) *lockHolderRecord {
	buf := make([]byte, maxLockRecord+1)
	n, err := f.ReadAt(buf, 0)
	if (err != nil && !errors.Is(err, io.EOF)) || n > maxLockRecord {
		return nil
	}
	return parseLockRecord(buf[:n])
}

// parseLockRecord parses one record line, nil unless it is a whole one: a
// positive pid, an RFC 3339 start time, an optional hostname of the
// characters a hostname has, and nothing else. A refusal quotes the record,
// so nothing else a damaged or planted file says gets into it.
func parseLockRecord(data []byte) *lockHolderRecord {
	line, ok := strings.CutSuffix(string(data), "\n")
	if !ok || strings.ContainsAny(line, "\r\n") {
		return nil
	}
	var r lockHolderRecord
	seen := map[string]bool{}
	for _, field := range strings.Split(line, " ") {
		k, v, ok := strings.Cut(field, "=")
		if !ok || seen[k] {
			return nil
		}
		seen[k] = true
		var err error
		switch k {
		case "host":
			if !validLockHost(v) {
				return nil
			}
			r.Host = v
		case "pid":
			if r.PID, err = strconv.Atoi(v); err != nil || r.PID <= 0 {
				return nil
			}
		case "started":
			if r.Started, err = time.Parse(time.RFC3339, v); err != nil {
				return nil
			}
		default:
			return nil
		}
	}
	if r.PID == 0 || r.Started.IsZero() {
		return nil
	}
	return &r
}

// validLockHost reports whether host is a hostname a lock record carries: 1
// to 253 letters, digits, dots, hyphens and underscores.
func validLockHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, c := range []byte(host) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}
