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
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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

// Close closes the handle on the root.
func (r *Root) Close() error {
	if r.dir == nil {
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
	names, err := d.Readdirnames(-1)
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
