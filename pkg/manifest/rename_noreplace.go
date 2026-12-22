package manifest

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path"
	"sync"
)

// errNoExclusiveRename is renameExclusive's error where it can't rename
// without replacing: the kernel or the filesystem has no such rename, or
// the platform has none renameExclusive makes.
var errNoExclusiveRename = errors.New("the filesystem has no rename that refuses to replace")

// errExclusiveRenameRefused is renameExclusive's error where the kernel's
// rename that refuses to replace answered EPERM: a seccomp filter that
// doesn't know the syscall answers so, as Docker's default profile and older
// ones do, and so does a directory that refuses the rename itself, as a
// sticky or an immutable one does. The rename that replaces tells them apart
// (renameNoReplace).
var errExclusiveRenameRefused = errors.New("the kernel refused the rename that refuses to replace")

// errLookFailed is renameAfterLook's error where its look at newname failed
// with something other than nothing there. The publish renames nothing, and
// the file fails alone, as a refusal does (atomicFile.rename).
var errLookFailed = errors.New("couldn't look for a file at the name")

// device is the filesystem a restore's temporary file is on (deviceOf), when
// known.
type device struct {
	id    uint64
	known bool
}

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
// kernel without that rename, and on Windows, it renames only when an Lstat
// finds nothing at newname (renameAfterLook).
//
// The filesystem's answer that it has no such rename is recorded by dev,
// the filesystem oldname is on, and later publishes there don't ask again
// (the #2640 review): each asked, and opened its directories to, on a
// network filesystem in round trips of its own. It was recorded for the
// whole destination, so one directory there on an NFS mount, or one EPERM,
// turned the rename off for all of it (the second round, item 2). An EPERM
// is recorded only once the rename that replaces works there: then it was a
// seccomp filter's. Until then each publish asks, and one whose rename fails
// fails with the rename's error, as a sticky directory's EPERM.
func renameNoReplace(root *os.Root, p *publishes, dev device, oldname, newname string) error {
	if p == nil {
		p = &publishes{}
	}
	refused := false
	if !p.noExclusiveOn(dev) {
		err := renameExclusive(root, p.renameat, oldname, newname)
		switch {
		case errors.Is(err, errNoExclusiveRename):
			p.recordNoExclusive(dev)
		case errors.Is(err, errExclusiveRenameRefused):
			refused = true
		default:
			return err
		}
	}
	if err := p.renameAfterLook(root, oldname, newname); err != nil {
		return err
	}
	if refused {
		p.recordNoExclusive(dev)
	}
	return nil
}

// renameAfterLook renames oldname to newname, both inside root, only when an
// Lstat finds nothing at newname, holding the lock of newname's directory
// from the Lstat to the rename (publishes.dirLock). A restore's publishes
// into one directory share it, so they look and rename one at a time, and
// the second of a pair finds the first: each frame group and each direct
// object's file is published by a goroutine of its own, and without it both
// of a pair could pass the Lstat before either renamed, so the second
// replaced the first. Publishes into other directories go on meanwhile (the
// #2640 review). What is left open is a file another process writes in the
// moment between the two. On Windows the rename stays root's, which keeps
// it inside the destination: MoveFileEx without MOVEFILE_REPLACE_EXISTING
// takes paths, which a junction planted under the destination meanwhile
// could lead outside it.
//
// Only an Lstat that finds nothing renames (the #2640 review's second round,
// item 1). Any failure was taken for nothing there, so on NFS or SMB an
// ESTALE, an EIO or a timeout while sub/A.txt was there merged sub/a.txt
// into it. Any other failure is the publish's, and wraps errLookFailed.
func (p *publishes) renameAfterLook(root *os.Root, oldname, newname string) error {
	l := p.dirLock(path.Dir(newname))
	l.Lock()
	defer l.Unlock()
	if p.held != nil {
		p.held(newname)
	}
	lstat := root.Lstat
	if p.lstat != nil {
		lstat = func(name string) (fs.FileInfo, error) { return p.lstat(root, name) }
	}
	_, err := lstat(newname)
	switch {
	case err == nil:
		return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: fs.ErrExist}
	case !errors.Is(err, fs.ErrNotExist):
		return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: fmt.Errorf("%w: %w", errLookFailed, err)}
	}
	return root.Rename(oldname, newname)
}

// publishHooks are what a test makes a restore's publishes do in place of
// the kernel and the filesystem (renameNoReplace). The zero value is theirs.
type publishHooks struct {
	// renameat stands in for the kernel's rename that refuses to replace
	// (renameatExcl), as a kernel or filesystem without it answers.
	renameat func(fromDir int, from string, toDir int, to string) error
	// lstat stands in for the look at newname a publish without that
	// rename takes (renameAfterLook), as a network filesystem's that fails
	// does.
	lstat func(root *os.Root, name string) (fs.FileInfo, error)
	// held is called with newname as such a publish holds its directory's
	// lock.
	held func(newname string)
}

// publishStripes is how many locks the publishes into one destination share
// (publishes.dirLock).
const publishStripes = 64

// publishes is what a restore's publishes into one destination share
// (renameNoReplace): the filesystems there that answered that they have no
// rename that refuses to replace, and the locks publishes without one hold
// as they look and rename. Its size is fixed but for the filesystems (the
// #2640 review's second round, item 3): it had a lock for each directory a
// restore published into, which the extractor kept for its life.
type publishes struct {
	publishHooks

	mu          sync.Mutex
	noExclusive map[uint64]bool // by device.id

	locks [publishStripes]sync.Mutex
}

// noExclusiveOn is whether dev answered that it has no rename that refuses
// to replace. An unknown one is asked.
func (p *publishes) noExclusiveOn(dev device) bool {
	if !dev.known {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.noExclusive[dev.id]
}

// recordNoExclusive records that dev has no rename that refuses to replace.
func (p *publishes) recordNoExclusive(dev device) {
	if !dev.known {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.noExclusive == nil {
		p.noExclusive = map[uint64]bool{}
	}
	p.noExclusive[dev.id] = true
}

// dirLock is the lock of the publishes into directory dir, inside the
// destination: one of publishStripes, chosen by a hash of dir's name. A
// directory that ignores case or Unicode normalization takes sub/D and sub/d
// as one, so the name is folded every way a destination folds names
// (foldedKey, as NTFS upcases and as APFS folds), and each spelling of it
// has one lock. Directories that share a lock, by the fold or the hash, only
// have their publishes take turns.
func (p *publishes) dirLock(dir string) *sync.Mutex {
	key := foldedKey(foldedKey(dir, upcases, false), foldsFully, true)
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &p.locks[h.Sum32()%publishStripes]
}
