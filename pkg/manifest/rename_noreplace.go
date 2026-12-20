package manifest

import (
	"errors"
	"io/fs"
	"os"
	"sync"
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
// renames only when an Lstat finds nothing at newname, holding mu, when it
// isn't nil, from the Lstat to the rename. A restore's publishes share one
// mu, so they look and rename one at a time, and the second of a pair finds
// the first: each frame group and each direct object's file is published
// by a goroutine of its own, and without it both of a pair could pass the
// Lstat before either renamed, so the second replaced the first. What is
// left open is a file another process writes in the moment between the two.
// On Windows the rename stays root's, which keeps it inside the destination:
// MoveFileEx without MOVEFILE_REPLACE_EXISTING takes paths, which a junction
// planted under the destination meanwhile could lead outside it.
func renameNoReplace(root *os.Root, mu *sync.Mutex, oldname, newname string) error {
	err := renameExclusive(root, oldname, newname)
	if !errors.Is(err, errNoExclusiveRename) {
		return err
	}
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	if _, err := root.Lstat(newname); err == nil {
		return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: fs.ErrExist}
	}
	return root.Rename(oldname, newname)
}
