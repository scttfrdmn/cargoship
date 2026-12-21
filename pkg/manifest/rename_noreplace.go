package manifest

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"sync"
	"sync/atomic"
)

// errNoExclusiveRename is renameExclusive's error where it can't rename
// without replacing: the kernel or the filesystem has no such rename, or
// the platform has none renameExclusive makes.
var errNoExclusiveRename = errors.New("the filesystem has no rename that refuses to replace")

// renameNoReplace renames oldname to newname, both inside root, unless
// something is at newname, or at a name newname's directory takes as the
// same one: then it renames nothing, and fails with an error that wraps
// fs.ErrExist (#2615). A restore's publish took root.Rename, which replaces
// what is there, and its check for two names that are one file ran only
// at the destination's top (collisionsProbing). So in a directory under it
// that ignores case or Unicode normalization, as an ext4 casefold directory,
// or a FAT, exFAT, SMB or case-insensitive APFS volume mounted there, does,
// the second of sub/A.txt and sub/a.txt replaced the first, and both counted
// as restored.
//
// On Linux and macOS the rename itself refuses (renameExclusive), so nothing
// written meanwhile is replaced either. Where it can't, on a filesystem or a
// kernel without that rename (errNoExclusiveRename), and on Windows, it
// renames only when an Lstat finds nothing at newname, holding the lock of
// newname's directory in p, when p isn't nil, from the Lstat to the rename
// (publishes.dirLock). A restore's publishes into one directory share it, so
// they look and rename one at a time, and the second of a pair finds the
// first: each frame group and each direct object's file is published by a
// goroutine of its own, and without it both of a pair could pass the Lstat
// before either renamed, so the second replaced the first. Publishes into
// other directories go on meanwhile (the #2640 review). What is left open
// is a file another process writes in the moment between the two. On
// Windows the rename stays root's, which keeps it inside the destination:
// MoveFileEx without MOVEFILE_REPLACE_EXISTING takes paths, which a junction
// planted under the destination meanwhile could lead outside it.
//
// Once the kernel or the filesystem answers that it has no such rename, p
// records it, and later publishes don't ask again (the #2640 review): each
// asked, and opened its directories to, on a network filesystem in round
// trips of its own.
func renameNoReplace(root *os.Root, p *publishes, oldname, newname string) error {
	if p == nil || !p.noExclusive.Load() {
		err := renameExclusive(root, oldname, newname)
		if !errors.Is(err, errNoExclusiveRename) {
			return err
		}
		if p != nil {
			p.noExclusive.Store(true)
		}
	}
	if p != nil {
		l := p.dirLock(path.Dir(newname))
		l.Lock()
		defer l.Unlock()
	}
	if publishHeld != nil {
		publishHeld(newname)
	}
	if _, err := root.Lstat(newname); err == nil {
		return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: fs.ErrExist}
	}
	return root.Rename(oldname, newname)
}

// publishes is what a restore's publishes into one destination share
// (renameNoReplace): whether the kernel or the filesystem there has answered
// that it has no rename that refuses to replace, and the locks of the
// directories publishes look and rename in without one.
type publishes struct {
	noExclusive atomic.Bool

	mu   sync.Mutex
	dirs map[string]*sync.Mutex
}

// dirLock is the lock of the publishes into directory dir, inside the
// destination. A directory that ignores case or Unicode normalization takes
// sub/D and sub/d as one, so dir is folded every way a destination folds
// names (foldedKey, as NTFS upcases and as APFS folds), and each spelling of
// it has one lock. A fold that takes two directories as one only has their
// publishes take turns.
func (p *publishes) dirLock(dir string) *sync.Mutex {
	key := foldedKey(foldedKey(dir, upcases, false), foldsFully, true)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dirs == nil {
		p.dirs = map[string]*sync.Mutex{}
	}
	l := p.dirs[key]
	if l == nil {
		l = &sync.Mutex{}
		p.dirs[key] = l
	}
	return l
}

// publishHeld, when a test sets it, is called with newname as a publish
// without the kernel's rename holds its directory's lock (renameNoReplace).
var publishHeld func(newname string)
