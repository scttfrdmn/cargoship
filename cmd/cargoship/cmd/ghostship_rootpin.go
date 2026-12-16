package cmd

import (
	"fmt"
	"os"
	"runtime"

	"github.com/scttfrdmn/cargoship/internal/sourcefs"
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
// That left a link put in place after one of those checks and taken away
// before the next: the scans read the tree by its path. #2273: the cycle
// opens the directory once, as its check pins it (holdRoot), and both scans
// read below that one handle, following no link (sourcefs.Root). #2273
// review: the pin's identity is the handle's, so there is no time between
// the pin and the open for a link to come and go in, and each check
// compares the path with the directory the cycle reads.
type rootPin struct {
	watch  string      // the watch path as configured
	dir    string      // the directory the cycle backs up, its sourcePath
	id     os.FileInfo // the identity of the directory the cycle holds open; nil when it couldn't be opened
	notDir os.FileInfo // the lstat of dir as the cycle opened it, when it was no directory then
}

// holdRoot opens dir, the directory a cycle backs up for watch path watch,
// for the cycle's reads, just after the cycle's check of watch (#2273), and
// pins the cycle to the directory it opened: the pin's identity is read from
// the handle. The caller closes the root. A directory that can't be opened
// has no identity: nothing is read through the root, the scan names why
// (#705), and only a link on its path is checked for. #2273 review: one the
// agent can stat but not list, as a share it may not read, was refused as
// replaced, as the pin was a stat of its path and the open failed. One that
// was no directory as it was opened, as a link swapped in for it since the
// check, is refused at each check: the cycle holds nothing it could read.
func holdRoot(watch, dir string) (*rootPin, *sourcefs.Root) {
	root := sourcefs.Open(dir)
	pin := &rootPin{watch: watch, dir: dir}
	switch info, err := root.Stat(); {
	case err != nil:
	case root.Held():
		pin.id = info
	default:
		pin.notDir = info
	}
	return pin, root
}

// holdingRoot is p, a cycle of watch path watch whose sourcePath is the
// directory its check found, holding that directory open for its reads,
// pinned to it (holdRoot): the cycle runs through p.root, which the caller
// closes, and checks its path at each stage (rootPin.check).
func (p syncRunParams) holdingRoot(watch string) syncRunParams {
	pin, root := holdRoot(watch, p.sourcePath)
	p.rootCheck, p.root = pin.check, root
	return p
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
// when the path of the pinned directory doesn't name the one the cycle holds
// open any more: a link is on its path now, it is another directory, or it
// can't be read. nil when it does.
func (r *rootPin) check(stage string) error {
	what, tail := r.refusal(stage)
	if link := linkInPath(r.dir); link != "" {
		return fmt.Errorf("%s is now reached through the link %s, which it wasn't when this cycle checked it, %s",
			what, link, tail)
	}
	if r.notDir != nil {
		was := "no directory"
		if r.notDir.Mode()&os.ModeSymlink != 0 {
			was = "a symbolic link"
		}
		return fmt.Errorf("%s was %s when this cycle opened it, just after its check found a directory there, %s",
			what, was, tail)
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

// refusal is what a refusal of the cycle at stage says: what it refuses, and
// why and what to do.
func (r *rootPin) refusal(stage string) (what, tail string) {
	what = "watch path " + r.watch
	if r.dir != r.watch {
		what += " (the directory " + r.dir + ")"
	}
	tail = fmt.Sprintf("so the cycle stopped %s (#2206): it would back up another directory under this watch "+
		"path's name. Check who can change the directories above it; the next cycle checks the path again", stage)
	return what, tail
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
