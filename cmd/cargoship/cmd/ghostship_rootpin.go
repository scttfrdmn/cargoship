package cmd

import (
	"fmt"
	"os"
	"runtime"
)

// Where a ghostship cycle checks again that it reads the directory its check
// of the watch path found (#2206): what the refusal names.
const (
	rootBeforeScan   = "before the scan"
	rootAfterScan    = "after the scan"
	rootBeforeUpload = "before the upload"
)

// rootPin is what a ghostship cycle's check of its watch path found (#2206):
// the directory the cycle backs up, and that directory's identity then.
//
// The check (watchRoot, #1359, #1417) runs once a cycle, before the cycle's S3
// round trips, and the scan reads the directory by its path after them,
// following any link on it. A local user who could write to a directory above
// the watch path swapped it for a link in that window, and the cycle backed up
// another tree under the watch path's name. The per-file identity check
// didn't see it: the scan itself found those files. So the cycle checks again
// just before its scan, just after it, and just before its upload, whose
// pipeline scans the directory again: no link may be on its path, and it must
// be the directory the check found, by device and inode (on Windows, volume
// and file ID).
//
// That leaves a link put in place after one of those checks and taken away
// before the next. The scans read the tree by its path, below a root opened
// by its path; scanning relative to a handle opened at the check would close
// that too.
type rootPin struct {
	watch string      // the watch path as configured
	dir   string      // the directory the cycle backs up, its sourcePath
	id    os.FileInfo // dir's identity at the check; nil when it couldn't be read then
}

// pinRoot is the pin of dir, the directory a cycle backs up for watch path
// watch, read just after the cycle's check of watch. A directory that can't be
// read then has no identity: the scan names it (#705), and only a link on its
// path is checked for.
func pinRoot(watch, dir string) *rootPin {
	id, err := rootIdentity(dir)
	if err != nil {
		id = nil
	}
	return &rootPin{watch: watch, dir: dir, id: id}
}

// rootIdentity is what os.SameFile compares of directory dir. Elsewhere than
// Windows, stat gives its device and inode at once. On Windows it is the stat
// of a handle open on dir: os.Stat reads the file ID only once os.SameFile
// asks for it, by the path, so it would be of whatever is there by then.
func rootIdentity(dir string) (os.FileInfo, error) {
	if runtime.GOOS != "windows" {
		return os.Stat(dir)
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Stat()
}

// check returns the refusal of the cycle at stage (rootBeforeScan and so on)
// when the pinned directory isn't the one the check found any more: a link is
// on its path now, it is another directory, or it can't be read. nil when it
// is.
func (r *rootPin) check(stage string) error {
	what := "watch path " + r.watch
	if r.dir != r.watch {
		what += " (the directory " + r.dir + ")"
	}
	tail := fmt.Sprintf("so the cycle stopped %s (#2206): it would back up another directory under this watch "+
		"path's name. Check who can change the directories above it; the next cycle checks the path again", stage)
	if link := linkInPath(r.dir); link != "" {
		return fmt.Errorf("%s is now reached through the link %s, which it wasn't when this cycle checked it, %s",
			what, link, tail)
	}
	if r.id == nil {
		return nil
	}
	now, err := rootIdentity(r.dir)
	if err != nil {
		return fmt.Errorf("%s can't be read now (%w), though it could when this cycle checked it, %s", what, err, tail)
	}
	if !os.SameFile(r.id, now) {
		return fmt.Errorf("%s is another directory than the one this cycle checked: it, or a directory above it, "+
			"was replaced, %s", what, tail)
	}
	return nil
}

// recheckRoot is p.rootCheck(stage), the check that sourcePath is still the
// directory the cycle's check of its watch path found (#2206); nil for a cycle
// with none.
func (p syncRunParams) recheckRoot(stage string) error {
	if p.rootCheck == nil {
		return nil
	}
	return p.rootCheck(stage)
}
