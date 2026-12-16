package pipeline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// errNowLink and errNoLongerDir are openScanDir's errors for a directory the
// walk listed that is, by the time the scan opens it, a link, or something
// other than a directory.
var (
	errNowLink     = errors.New("now a symbolic link")
	errNoLongerDir = errors.New("no longer a directory")
)

// scanTrail is the directories on the scan's current path, root first, each
// opened relative to the one above it without following a link, as
// openBelowRoot opens them (#1732 review round 3). The scan reads each file's
// identity in the directory above it on the trail.
//
// filepath.Walk lists a directory, calls back for it, and then lstats each
// file in it by its path. A directory on that path swapped for a link in
// between had the lstat go through the link, so the scan recorded the
// identity of a file outside the tree, or excluded from it. Renamed into the
// tree after the scan, that file passed the open's identity check. Comparing
// each directory's identity with Walk's lstat of it wouldn't do: Walk lstats a
// directory by its path too, through a link swapped in above it.
//
// The trail holds one handle for each directory on the path, so a walk holds
// as many as the tree is deep.
type scanTrail struct {
	root   string
	dirs   []trailDir
	mounts *smbMounts // the run's (#1732 review round 6)
}

// trailDir is a directory on the trail: its cleaned path, and its handle.
type trailDir struct {
	path string
	dir  scanDir
}

// newScanTrail returns the trail of a walk of root, on the run's mounts.
func newScanTrail(root string, mounts *smbMounts) *scanTrail {
	return &scanTrail{root: filepath.Clean(root), mounts: mounts}
}

// enter opens directory path, which the walk has just listed: the root by
// its path, or, in a run, the directory the run holds (#2273, openRunRoot),
// and any other relative to the directory above it on the trail.
func (t *scanTrail) enter(path string) error {
	path = filepath.Clean(path)
	if path == t.root {
		t.close()
		d, err := openRunRoot(path, t.mounts)
		if err != nil {
			return err
		}
		t.dirs = append(t.dirs, trailDir{path: path, dir: d})
		return nil
	}
	parent, err := t.parent(path)
	if err != nil {
		return err
	}
	d, err := openScanDir(parent, filepath.Base(path), t.mounts)
	if err != nil {
		return err
	}
	t.dirs = append(t.dirs, trailDir{path: path, dir: d})
	return nil
}

// scanStat is what the scan reads of a file in the directory above it on the
// trail: its identity and type, and the size and times the scan records for
// it. They come from one stat (#1732 review round 4): Walk's lstat, by path,
// gave the size and times of whatever file the path led to, outside the
// tree too, and the access time decides a file's storage tier.
type scanStat struct {
	id                  string
	mode                os.FileMode // the type bits
	size                int64
	atime, mtime, ctime time.Time // ctime is the creation time on Windows, as GetFileTimes gives it
}

// identity is what the scan records of the file at path (scanStat), read in
// the directory above it on the trail without following a link.
func (t *scanTrail) identity(path string) (scanStat, error) {
	path = filepath.Clean(path)
	if path == t.root { // a root that is a file
		d, err := openScanRoot(filepath.Dir(path))
		if err != nil {
			return scanStat{}, err
		}
		defer closeScanDir(d)
		return entryIdentity(d, filepath.Base(path), t.mounts)
	}
	parent, err := t.parent(path)
	if err != nil {
		return scanStat{}, err
	}
	return entryIdentity(parent, filepath.Base(path), t.mounts)
}

// parent is the directory above path on the trail, after closing those the
// walk has left: it walks depth first, so the others are on path's own.
func (t *scanTrail) parent(path string) (scanDir, error) {
	dir := filepath.Dir(path)
	for len(t.dirs) > 0 && t.dirs[len(t.dirs)-1].path != dir {
		closeScanDir(t.dirs[len(t.dirs)-1].dir)
		t.dirs = t.dirs[:len(t.dirs)-1]
	}
	if len(t.dirs) == 0 {
		var none scanDir
		return none, fmt.Errorf("scan: the directory of %q isn't open", path)
	}
	return t.dirs[len(t.dirs)-1].dir, nil
}

// close closes the directories on the trail.
func (t *scanTrail) close() {
	for _, d := range t.dirs {
		closeScanDir(d.dir)
	}
	t.dirs = nil
}
