// Package sourcefs reads a source tree through one handle on its root, held
// for as long as the tree is read (#2273).
//
// A path is resolved again each time it is used, so a directory on it, or
// the root itself, swapped for a symbolic link between two uses has the
// second read another tree. A ghostship cycle checks its watch path before
// and after its scans (#2206), and a link put in place after one check and
// taken away before the next went unseen: the scans read the tree it
// pointed to. A Root names the directory itself. It is opened once, and the
// names below it are read relative to it, each directory through a handle
// opened in the one above it without following a link, so a swap on its
// path after it was opened changes nothing read through it.
//
// os.Root isn't used: it follows a symbolic link that stays inside the root,
// and the scans follow none (#1239).
package sourcefs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Root is the root of a source tree, opened once (Open). It is safe for
// concurrent use until Close.
type Root struct {
	path string
	info fs.FileInfo // the root as a walk gives it; nil when it couldn't be read
	err  error       // why the root couldn't be read at Open, as a walk of it says
	dir  *os.File    // the directory, held until Close; nil unless the root is one
}

// Open opens the root at path, as filepath.Walk(path) finds it now. A
// directory is opened and held, following links on path as an open does;
// nothing below it is followed. Its info is the stat of the directory
// opened. Anything else, a symbolic link included, is held as its lstat,
// which Walk gives for it, as filepath.Walk does. A root that can't be read
// is no error here: Walk gives the error for the root, as filepath.Walk
// does, and Err says it.
func Open(path string) *Root {
	r := &Root{path: path}
	r.info, r.err = os.Lstat(path)
	if r.err != nil || !r.info.IsDir() {
		return r
	}
	if r.dir, r.err = openRoot(path); r.err != nil {
		return r // given to Walk with the lstat, as filepath.Walk gives a directory it can't list
	}
	if info, err := r.dir.Stat(); err == nil {
		r.info = info
	}
	return r
}

// Path is the path the root was opened at, as it was given.
func (r *Root) Path() string { return r.path }

// Err is why the root couldn't be read when it was opened, nil if it could.
func (r *Root) Err() error { return r.err }

// Held is whether the root is a directory, held open: the only root Reopen
// opens.
func (r *Root) Held() bool { return r.dir != nil }

// Stat is the stat of the directory the root holds, from its handle: its
// identity is that directory's, whatever is at its path now. For a root that
// isn't a directory it is the lstat Open took.
func (r *Root) Stat() (fs.FileInfo, error) {
	if r.err != nil {
		return nil, r.err
	}
	if r.dir == nil {
		return r.info, nil
	}
	return r.dir.Stat()
}

// Close closes the handle on the root. A nil Root has none.
func (r *Root) Close() error {
	if r == nil || r.dir == nil {
		return nil
	}
	return r.dir.Close()
}

// errNotDir is Reopen's error for a root that isn't a directory.
var errNotDir = errors.New("not a directory")

// Reopen opens the directory the root holds again, relative to its handle,
// for the caller to close: the directory itself, even if its path names
// another now. Each Reopen has its own read position, so walks don't share
// one.
func (r *Root) Reopen() (Handle, error) {
	if r.err != nil {
		return invalidHandle, r.err
	}
	if r.dir == nil {
		return invalidHandle, &os.PathError{Op: "open", Path: r.path, Err: errNotDir}
	}
	return reopen(r.dir)
}

// Walk walks the tree as filepath.Walk(r.Path(), fn) does: the root, then
// each directory's names in lexical order, with fn's filepath.SkipDir and
// filepath.SkipAll, and fn given each error. It reads the tree through the
// root's handle: each directory is listed through a handle opened relative
// to the one above it without following a link, and each name is lstat'ed
// in its directory's handle (fstatat on Unix, NtCreateFile with
// FILE_OPEN_REPARSE_POINT on Windows). A directory that is no longer one by
// the time the walk opens it, as a link swapped in since its lstat, is given
// to fn as what it is then; filepath.Walk listed the link's target.
//
// A path as long as the platform's PATH_MAX, or longer, is given to fn with
// ENAMETOOLONG and not walked into, as filepath.Walk's lstat of it fails
// (#2273 review): the relative opens would go on to any depth, holding a
// handle and a path a level, so a tree built deep inside the source would
// use up the agent's descriptors or its memory. Each directory is listed
// through a handle of its own, closed once listed, so a level holds one
// handle while the walk is below it.
//
// On Unix the FileInfo of a name below the root is an fstatat's, whose Sys
// is a *unix.Stat_t, not the *syscall.Stat_t os.Lstat gives: os.SameFile
// takes it for no file, and SameFile compares either.
func (r *Root) Walk(fn filepath.WalkFunc) error {
	var err error
	switch {
	case r.err != nil:
		err = fn(r.path, r.info, r.err)
	case r.dir == nil:
		err = fn(r.path, r.info, nil)
	default:
		var d *os.File
		if d, err = reopenDir(r.dir); err != nil {
			err = fn(r.path, r.info, err) // as filepath.Walk, for a directory it can't list
		} else {
			err = walkDir(d, r.path, r.info, fn)
		}
	}
	if err == filepath.SkipDir || err == filepath.SkipAll {
		return nil
	}
	return err
}

// walkDir is filepath.Walk's walk of the directory at path, of info, open
// on d, which it closes.
func walkDir(d *os.File, path string, info fs.FileInfo, fn filepath.WalkFunc) error {
	defer func() { _ = d.Close() }()
	names, err := listDir(d)
	if err != nil {
		names = nil // as filepath.Walk, which walks none of a directory it can't list
	}
	slices.Sort(names)
	err1 := fn(path, info, err)
	if err != nil || err1 != nil {
		return err1
	}
	for _, name := range names {
		filename := filepath.Join(path, name)
		if pathLen(filename) >= pathMax {
			// As filepath.Walk's lstat of it fails, so the walk goes no
			// deeper than a walk by path could (#2273 review).
			err := &os.PathError{Op: "lstat", Path: filename, Err: errNameTooLong}
			if err := fn(filename, nil, err); err != nil && err != filepath.SkipDir {
				return err
			}
			continue
		}
		fi, err := lstatAt(d, name, filename)
		if err != nil {
			if err := fn(filename, fi, err); err != nil && err != filepath.SkipDir {
				return err
			}
			continue
		}
		walked, err := walkEntry(d, name, filename, fi, fn)
		if err != nil && (!walked.IsDir() || err != filepath.SkipDir) {
			return err
		}
	}
	return nil
}

// listDir is the names in the directory d is open on, read through a handle
// opened again on it and closed once they are read, so d keeps no listing's
// state while the walk is below it: darwin keeps a DIR* of its own for a
// handle listed until it is closed, and Linux a buffer (#2273 review).
func listDir(d *os.File) ([]string, error) {
	l, err := reopenDir(d)
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Close() }()
	return l.Readdirnames(-1)
}

// walkEntry walks name, at filename, in the directory open on parent, as
// fi, its lstat there, describes it, and returns what it walked it as: fi,
// or, for a directory that is no longer one, what it is now.
func walkEntry(parent *os.File, name, filename string, fi fs.FileInfo, fn filepath.WalkFunc) (fs.FileInfo, error) {
	if !fi.IsDir() {
		return fi, fn(filename, fi, nil)
	}
	child, err := openDirAt(parent, name, filename)
	if err != nil {
		// No longer a directory, as a link swapped in since the lstat: it
		// is given as what it is now, and isn't walked into.
		if now, serr := lstatAt(parent, name, filename); serr == nil && !now.IsDir() {
			return now, fn(filename, now, nil)
		}
		return fi, fn(filename, fi, err) // as filepath.Walk, for a directory it can't list
	}
	return fi, walkDir(child, filename, fi, fn)
}

// Dir is a directory of a root's tree, open for reading its names and the
// lstat of a name in it: the root's own directory (Root.OpenDir), or one
// below it opened relative to the directory above, following no link
// (Dir.OpenDir). Nothing is read through it by path.
type Dir struct{ f *os.File }

// OpenDir opens the directory the root holds again, relative to its handle,
// for the caller to close: the directory itself, whatever its path names by
// now.
func (r *Root) OpenDir() (*Dir, error) {
	if r.err != nil {
		return nil, r.err
	}
	if r.dir == nil {
		return nil, &os.PathError{Op: "open", Path: r.path, Err: errNotDir}
	}
	f, err := reopenDir(r.dir)
	if err != nil {
		return nil, err
	}
	return &Dir{f: f}, nil
}

// OpenDir opens the directory at path, following a link at path, as os.Open
// does, for the caller to close; nothing below it is followed (Dir.OpenDir).
func OpenDir(path string) (*Dir, error) {
	f, err := openRoot(path)
	if err != nil {
		return nil, err
	}
	return &Dir{f: f}, nil
}

// Path is the directory's path: the root's, joined with the names below it.
func (d *Dir) Path() string { return d.f.Name() }

// Readdirnames is up to n more of the directory's names, as
// os.File.Readdirnames gives them.
func (d *Dir) Readdirnames(n int) ([]string, error) { return d.f.Readdirnames(n) }

// Lstat is the lstat of name in the directory, relative to its handle,
// following no link. name is one name, with no separator in it.
func (d *Dir) Lstat(name string) (fs.FileInfo, error) {
	path := filepath.Join(d.f.Name(), name)
	if err := oneName(name); err != nil {
		return nil, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	return lstatAt(d.f, name, path)
}

// OpenDir opens directory name in the directory, relative to its handle and
// following no link, for the caller to close. name is one name, with no
// separator in it.
func (d *Dir) OpenDir(name string) (*Dir, error) {
	path := filepath.Join(d.f.Name(), name)
	if err := oneName(name); err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f, err := openDirAt(d.f, name, path)
	if err != nil {
		return nil, err
	}
	return &Dir{f: f}, nil
}

// Close closes the directory's handle.
func (d *Dir) Close() error { return d.f.Close() }

// oneName refuses a name that isn't one name in a directory: empty, "." or
// "..", or holding a separator, any of which would read outside it.
func oneName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') ||
		strings.ContainsRune(name, filepath.Separator) {
		return fmt.Errorf("%q is not a name in the directory", name)
	}
	return nil
}
