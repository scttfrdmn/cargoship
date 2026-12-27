//go:build windows

package manifest

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// aliasedAtWrite is the refusal of a write of rel, a slash path inside
// root, as its file is published, when a name of its path that has the 8.3
// alias form opens another file or directory there now, as that one's short
// name (#2105 item 4): another process made it after the restore checked
// the destination (aliasedTargets), and the volume gave it the alias. The
// rename would replace that file, or go into that directory. Windows finds
// a name by its long and its short names alike (FindFirstFile), and says
// which one it found. It is asked just before the rename, so another process
// can still make such a file in between; a name that opens nothing, or
// itself, is written. A name it can't look up is refused. The existing-file
// policy asks it too, of a path that opens something (checkExisting, #2105
// review, L2).
//
// #2235 (follow-up to item 2): the name found is compared with the name
// upcased as NTFS upcases them (upcase). strings.EqualFold folds ſ with s
// and the Kelvin sign with k, which NTFS keeps apart (#2192), so a file
// found for an alias-form name whose own name only EqualFold took for it
// would have been replaced through its alias.
func aliasedAtWrite(root *os.Root, rel string) error {
	if !hasAliasForm(rel) {
		return nil
	}
	names := strings.Split(rel, "/")
	for i, name := range names {
		if _, _, _, ok := aliasForm(name); !ok {
			continue
		}
		abs, err := filepath.Abs(filepath.Join(root.Name(), filepath.FromSlash(path.Join(names[:i+1]...))))
		if err == nil {
			var at *uint16
			if at, err = syscall.UTF16PtrFromString(extendedPath(abs)); err == nil {
				var found syscall.Win32finddata
				var h syscall.Handle
				h, err = syscall.FindFirstFile(at, &found)
				switch {
				case errors.Is(err, syscall.ERROR_FILE_NOT_FOUND), errors.Is(err, syscall.ERROR_PATH_NOT_FOUND):
					return nil // nothing is there, nor under it, to replace
				case err == nil:
					_ = syscall.FindClose(h)
					if opened := syscall.UTF16ToString(found.FileName[:]); upcase(opened) != upcase(name) {
						return &aliasedWriteError{aliasRefusal(rel, name, opened, i < len(names)-1)}
					}
					continue // the file or directory of that name, as any is
				}
			}
		}
		return &aliasedWriteError{cantTellRefusal(rel, name, i < len(names)-1, err)}
	}
	return nil
}

// extendedPath is abs, an absolute path, in the form Windows takes past
// MAX_PATH characters (\\?\C:\…, \\?\UNC\server\share\…).
func extendedPath(abs string) string {
	switch {
	case strings.HasPrefix(abs, `\\?\`):
		return abs
	case strings.HasPrefix(abs, `\\`):
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}

// makesShortNames reports whether the volume under destDir, which root
// holds, gives a file it creates an 8.3 short name (#2071). Windows 8 and
// later make them on the system drive only, by default, and the setting is
// a volume's. It creates a file with a long name in destDir and asks Windows
// for its short name. It fails closed: a probe that can't be made or read
// counts as a volume that makes them, and assumed is why (#2128 review). A
// probe it can't remove is said on warn (removeProbe, #2490).
func makesShortNames(root *os.Root, destDir string, warn io.Writer) (makes bool, assumed error) {
	var suffix [restoreTempHexDigits / 2]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return true, fmt.Errorf("short-name probe: %w", err)
	}
	name := shortNameProbeName(suffix) // #2888: a name IsRestoreTempName knows
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return true, fmt.Errorf("short-name probe: %w", err)
	}
	_ = f.Close()
	defer removeProbe(root, name, "makes 8.3 short names", warn) // #2490
	abs, err := filepath.Abs(filepath.Join(destDir, name))
	if err != nil {
		return true, fmt.Errorf("short-name probe: %w", err)
	}
	long, err := syscall.UTF16PtrFromString(abs)
	if err != nil {
		return true, fmt.Errorf("short-name probe: %w", err)
	}
	buf := make([]uint16, syscall.MAX_PATH)
	for {
		n, err := syscall.GetShortPathName(long, &buf[0], uint32(len(buf)))
		switch {
		case err != nil:
			return true, fmt.Errorf("short-name probe: GetShortPathName: %w", err)
		case n == 0:
			return true, errors.New("short-name probe: GetShortPathName returned no name")
		case int(n) > len(buf):
			buf = make([]uint16, n)
			continue
		}
		return upcase(filepath.Base(syscall.UTF16ToString(buf[:n]))) != upcase(name), nil
	}
}
