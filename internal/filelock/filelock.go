// Package filelock takes an exclusive, advisory lock on a file, without
// waiting, and records in the file the process that holds it: its host, its
// pid and when it took the lock. The fleet agent's config baseline (#1614)
// and an upload's runs on one machine (#3137) are locked with it.
//
// The operating system releases a lock when the process that holds it exits,
// however it exits, so a process that crashed holds none: the lock file it
// leaves behind is taken by the next TryLock. A lock file on a network file
// system (NFS, SMB) may not be seen as locked by another host, and may be
// held past a process that crashed, so keep lock files on a local disk.
package filelock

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

// errHeld is what lockFile returns when another open file holds the lock.
var errHeld = errors.New("lock held")

// ErrNotRegular means something other than a regular file is at a lock path:
// a symbolic link, a directory, a named pipe, a hard link (a regular file
// with another name, #1719 follow-up), or on Windows a reparse point (review
// round 2 of #1614). The holder truncates and writes its lock file, so
// TryLock refuses to open one that could name another file, and leaves it as
// it is.
var ErrNotRegular = errors.New("not a regular file")

// ErrUnwritable is what an error of TryLock wraps when there is no lock file
// and it can't be created, unless Options.Unwritable names another error.
var ErrUnwritable = errors.New("the lock file can't be created")

// Holder is the process a lock file records as holding its lock: its
// hostname, "" when the record has none, its pid on that host, and when it
// took the lock.
type Holder struct {
	Host    string
	PID     int
	Started time.Time
}

// HeldError means another open file holds the lock: another process, or
// another open of the file in this one. Holder is what the lock file
// records, zero when it records no holder (the holder hasn't written it
// yet), or when it couldn't have been written: a lock file opened read-only
// holds only what an earlier holder left (review round 2 of #1614).
type HeldError struct {
	Path   string
	Holder Holder
}

func (e *HeldError) Error() string {
	return "another process holds the lock " + e.Path
}

// Options says how TryLock names a lock in its errors, and what it wraps.
type Options struct {
	// Name names the lock file, as "fleet config baseline lock".
	Name string
	// Owner is what writes the lock file, as "the agent".
	Owner string
	// Again says what to do after a lock file was removed as it was
	// opened, as "start the agent again".
	Again string
	// Unwritable is the error wrapped when there is no lock file and it
	// can't be created; ErrUnwritable when nil.
	Unwritable error
	// BeforeLock, when set, runs between the lock file's open and its lock:
	// a test's hook.
	BeforeLock func(path string)
}

func (o Options) unwritable() error {
	if o.Unwritable != nil {
		return o.Unwritable
	}
	return ErrUnwritable
}

// Lock is a held lock. The operating system releases it when the process
// exits, however it exits.
type Lock struct {
	f    *os.File
	path string
	name string
}

// TryLock takes the exclusive lock on the file at path, creating it, without
// waiting, and records this process in it as host=<hostname> pid=<n>
// started=<RFC3339>. The lock is advisory, and is held until Close or Remove,
// or until the process exits. When another open file holds it, the error is
// a *HeldError with the holder the lock file records.
//
// A lock file that exists but can't be written, as on a read-only file
// system, is locked opened for reading, and records nothing: a refusal then
// names no holder, as what the file says was left by an earlier one. When
// there is none and it can't be created, the error wraps o.Unwritable.
// Anything at path that isn't a regular file, or is a hard link, is refused
// with an error wrapping ErrNotRegular.
func TryLock(path string, o Options) (*Lock, error) {
	f, readOnly, err := openLockFile(path, o)
	if err != nil {
		return nil, err
	}
	if o.BeforeLock != nil {
		o.BeforeLock(path)
	}
	if err := lockFile(f); err != nil {
		defer func() { _ = f.Close() }()
		if !errors.Is(err, errHeld) {
			return nil, fmt.Errorf("lock %s %s: %w", o.Name, path, err)
		}
		held := &HeldError{Path: path}
		// A lock file this process can't write, its holder couldn't write
		// either. The record is read from the file this process opened, so
		// a link put at the path since isn't followed.
		if r := readRecord(f); r != nil && !readOnly {
			held.Holder = *r
		}
		return nil, held
	}
	// #1769 review: checked again now the lock is held. A name made for the
	// file since the open, or the file's removal, would otherwise go unseen.
	if err := checkLinks(f, path, o); err != nil {
		_ = f.Close()
		return nil, err
	}
	// The record is only for the refusal a second holder prints; the lock is
	// held whether or not it was written. Between the lock and the write the
	// file still holds the previous holder's record, whose start time then
	// gives it away.
	if !readOnly && f.Truncate(0) == nil {
		_, _ = f.WriteAt(record(time.Now()), 0)
	}
	return &Lock{f: f, path: path, name: o.Name}, nil
}

// Probe reports whether another open file holds the lock on the file at
// path, without taking it from anyone or creating anything (#3155 review,
// round 4): a dry run's look at a lock a run takes. With no file at path, no
// lock is held, and the error is nil. When one is held, the *HeldError has
// the holder the file records. The file is opened for reading only, and
// closed, never removed; anything at path that isn't a regular file, or is a
// hard link, is refused as TryLock refuses it.
//
// The look is a shared lock, taken without waiting and released at once, so
// two looks don't refuse each other, and it finds what TryLock would find
// of the same file (#3155 review, round 5): an empty lock file, as one a
// holder that crashed between creating it and writing its record leaves, is
// held only when a process holds its lock. A TryLock that meets the look is
// refused, as by any holder: one of a lock file a holder that crashed left,
// or of one it has just created, which records no holder yet.
func Probe(path string, o Options) (*HeldError, error) {
	if fi, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err == nil && !fi.Mode().IsRegular() {
		return nil, notRegular(path, fi.Mode(), o)
	}
	f, err := openLock(path, false)
	switch {
	case errors.Is(err, fs.ErrNotExist): // released, and removed, since
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("open %s %s: %w", o.Name, path, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s %s: %w", o.Name, path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, notRegular(path, fi.Mode(), o)
	}
	if err := checkLinks(f, path, o); err != nil {
		return nil, err
	}
	if o.BeforeLock != nil {
		o.BeforeLock(path)
	}
	held, err := sharedLockHeld(f)
	if err != nil {
		return nil, fmt.Errorf("look at %s %s: %w", o.Name, path, err)
	}
	if !held {
		return nil, nil
	}
	h := &HeldError{Path: path}
	if r := readRecord(f); r != nil {
		h.Holder = *r
	}
	return h, nil
}

// openLockFile opens the lock file at path for reading and writing, creating
// it, or, when it can't be written, for reading only (readOnly). It refuses,
// with an error wrapping ErrNotRegular, anything at path that isn't a
// regular file (review round 2 of #1614): the open doesn't follow a symbolic
// link (openLock), and what it opened must be a regular file, so the holder
// can't be made to truncate and write another file, or to create one.
func openLockFile(path string, o Options) (f *os.File, readOnly bool, err error) {
	f, err = openLock(path, true)
	if err != nil {
		// Checked before the read-only open, which would wait on a named
		// pipe for a writer.
		if fi, lErr := os.Lstat(path); lErr == nil && !fi.Mode().IsRegular() {
			return nil, false, notRegular(path, fi.Mode(), o)
		}
		rf, rErr := openLock(path, false)
		switch {
		case errors.Is(rErr, fs.ErrNotExist):
			return nil, false, fmt.Errorf("%w: create %s: %w", o.unwritable(), path, err)
		case rErr != nil:
			return nil, false, fmt.Errorf("open %s %s: %w", o.Name, path, err)
		}
		f, readOnly = rf, true
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, false, fmt.Errorf("stat %s %s: %w", o.Name, path, err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, false, notRegular(path, fi.Mode(), o)
	}
	if err := checkLinks(f, path, o); err != nil {
		_ = f.Close()
		return nil, false, err
	}
	return f, readOnly, nil
}

// checkLinks refuses the open lock file f, at path, unless path is its one
// name (#1719 follow-up): a hard link is a regular file, and the open, which
// doesn't follow a symbolic link, opens it all the same, so the holder
// truncated and wrote the file's other name. A file with no name left, one
// removed since it was opened, is refused too: a lock on it excludes no
// process that creates the file afresh. TryLock checks again once it holds
// the lock (#1769 review), so a name made or removed in between is seen.
func checkLinks(f *os.File, path string, o Options) error {
	n, err := linkCount(f)
	if err != nil {
		return fmt.Errorf("stat %s %s: %w", o.Name, path, err)
	}
	switch {
	case n == 0:
		return fmt.Errorf("%s %s was removed as it was opened; %s", o.Name, path, o.Again)
	case n != 1:
		return fmt.Errorf("%s %s is a hard link (one of %d names of one file), %w of its own: %s writes its lock "+
			"file, so it won't open one that could name another file. Remove it, and check what put it there; %s "+
			"creates the lock file afresh", o.Name, path, n, ErrNotRegular, o.Owner, o.Owner)
	}
	return nil
}

// notRegular is the refusal of a lock path that holds mode's kind of file.
func notRegular(path string, mode fs.FileMode, o Options) error {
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
	return fmt.Errorf("%s %s is %s, %w: %s writes its lock file, so it won't open one that could name another "+
		"file. Remove it, and check what put it there; %s creates the lock file afresh", o.Name, path, what,
		ErrNotRegular, o.Owner, o.Owner)
}

// Close releases the lock, and leaves the lock file for the next TryLock.
func (l *Lock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	uErr := unlockFile(l.f)
	cErr := l.f.Close()
	l.f = nil
	if uErr != nil {
		return fmt.Errorf("unlock %s %s: %w", l.name, l.path, uErr)
	}
	return cErr
}

// Remove releases the lock and removes the lock file, for a lock no later
// holder reuses. Where an open file can be removed (Unix), it is removed
// while the lock is still held: a process that opened it before then and
// takes the lock after finds it has no name, and is refused (checkLinks), so
// it never holds a lock beside one on the file created afresh. Elsewhere
// (Windows) it is removed once released, unless another process has opened
// it since, which then holds a lock on it that is as good as any. A file
// that can't be removed is left, as Close leaves it.
func (l *Lock) Remove() error {
	if l == nil || l.f == nil {
		return nil
	}
	var rErr error
	if removeHeld {
		rErr = removeLockFile(l.path)
	}
	err := l.Close()
	if !removeHeld {
		rErr = removeLockFile(l.path)
	}
	return errors.Join(err, rErr)
}

// removeLockFile removes the lock file at path; one already gone is no error.
func removeLockFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// maxRecord bounds the lock record read back: a whole one is under 300
// bytes.
const maxRecord = 512

// record is this process's lock record, taken at now: host=<hostname>
// pid=<n> started=<RFC3339>, the host left out when this host has no
// hostname a record can carry.
func record(now time.Time) []byte {
	rec := fmt.Sprintf("pid=%d started=%s\n", os.Getpid(), now.UTC().Format(time.RFC3339))
	if host, err := os.Hostname(); err == nil && validHost(host) {
		rec = "host=" + host + " " + rec
	}
	return []byte(rec)
}

// readRecord reads the record at the start of f, nil when there is no whole
// one: the holder may not have written it yet.
func readRecord(f *os.File) *Holder {
	buf := make([]byte, maxRecord+1)
	n, err := f.ReadAt(buf, 0)
	if (err != nil && !errors.Is(err, io.EOF)) || n > maxRecord {
		return nil
	}
	return parseRecord(buf[:n])
}

// parseRecord parses one record line, nil unless it is a whole one: a
// positive pid, an RFC 3339 start time, an optional hostname of the
// characters a hostname has, and nothing else. A refusal quotes the record,
// so nothing else a damaged or planted file says gets into it.
func parseRecord(data []byte) *Holder {
	line, ok := strings.CutSuffix(string(data), "\n")
	if !ok || strings.ContainsAny(line, "\r\n") {
		return nil
	}
	var r Holder
	seen := map[string]bool{}
	for _, field := range strings.Split(line, " ") {
		k, v, ok := strings.Cut(field, "=")
		if !ok || seen[k] || !r.set(k, v) {
			return nil
		}
		seen[k] = true
	}
	if r.PID == 0 || r.Started.IsZero() {
		return nil
	}
	return &r
}

// set sets r's field k from v, reporting whether k is one of a record's
// fields and v a value it takes.
func (r *Holder) set(k, v string) bool {
	var err error
	switch k {
	case "host":
		r.Host = v
		return validHost(v)
	case "pid":
		r.PID, err = strconv.Atoi(v)
		return err == nil && r.PID > 0
	case "started":
		r.Started, err = time.Parse(time.RFC3339, v)
		return err == nil
	}
	return false
}

// validHost reports whether host is a hostname a lock record carries: 1 to
// 253 letters, digits, dots, hyphens and underscores.
func validHost(host string) bool {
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
