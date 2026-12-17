//go:build linux || darwin

package manifest

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// mkdirAccess is canAccess's answer from check, a check of dir that is the
// kernel's own, and fallback, one that may be stricter (the #2448 review,
// round 3). check is nil where there is none. One that the kernel doesn't
// have, or that a seccomp filter refuses, answers ENOSYS or EPERM, and
// fallback answers instead. definite reports whether an EACCES is the
// kernel's own: the restore refuses it whatever. Any other error is, as
// EROFS on a read-only volume.
func mkdirAccess(check, fallback func() error) (definite bool, err error) {
	if check != nil {
		if err := check(); !errors.Is(err, syscall.ENOSYS) && !errors.Is(err, syscall.EPERM) {
			return true, err
		}
	}
	return false, fallback()
}

// canMakeIn is the error os.Mkdir gives a directory made in dir, found
// without making one (#2146 review, I1): EACCES when dir can't be written
// to or searched, EROFS on a read-only volume, or nil. os.Mkdir finds the
// new directory's place by the path, so it needs only to search dir.
// destDirRefusal has searched it already, by finding there's nothing there
// yet; the search check is canWriteIn's, for a dir on a read-only volume.
func canMakeIn(dir string) (definite bool, err error) {
	return canWriteIn(dir, unix.X_OK)
}

// canWriteThrough is the error a restore that writes through os.Root, opened
// at root, gets making a file or a directory in dir, root or under it
// (#2459): os.Root opens root and each directory on the way to dir for
// reading, and looks in each (canOpenFrom, #2504), then makes it there
// (canWriteIn).
func canWriteThrough(root, dir string) (definite bool, err error) {
	if definite, err := canOpenFrom(root, dir); err != nil {
		return definite, err
	}
	return canWriteIn(dir, unix.R_OK|unix.X_OK)
}

// canOpenFrom is the error os.Root, opened at root, gets opening each
// directory from root down to dir, which it opens for reading and looks in
// (#2504): EACCES for one without read or search permission, which a
// directory a restore may write in can lack, as a 0333 one. On a read-only
// volume, the restore is refused whatever (canWriteIn). No directory under
// root is a symlink, which the check would follow wherever it points and
// os.Root only within root: writeDirs leaves out each file UnwritableTargets
// refuses, and #2193's blockedThere refuses, one by one, each file whose
// path goes through one (#2508). Root itself may be one: both follow it.
func canOpenFrom(root, dir string) (definite bool, err error) {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, nil // not under root: none the restore opens
	}
	dirs := []string{root}
	if rel != "." {
		d := root
		for _, name := range strings.Split(rel, string(filepath.Separator)) {
			d = filepath.Join(d, name)
			dirs = append(dirs, d)
		}
	}
	for _, d := range dirs {
		if definite, err := canAccess(d, unix.R_OK|unix.X_OK); err != nil {
			if !definite {
				definite = readOnlyMount(d)
			}
			return definite, err
		}
	}
	return false, nil
}

// canWriteIn is the error a restore gets making a file or a directory in
// dir, where it needs search, the access it takes to dir to look in it:
// X_OK for os.Mkdir by the path, R_OK|X_OK for os.Root, which opens dir for
// reading (the #2499 review, I1).
//
// It asks W_OK|X_OK first. The kernel's check looks at a read-only
// filesystem's flag before dir's mode bits, and at a read-only mount's flag
// after them, so on the first it answers EROFS where dir can't be searched,
// and on the second EACCES where dir can't be written to (#2476). mkdir and
// open(O_CREAT) look in dir first, then at either flag: EACCES where dir
// can't be looked in, and EROFS where it can. On a read-only volume nothing
// lets the restore write, so that refusal is made whatever (the #2499
// review, I2 and N1).
func canWriteIn(dir string, search uint32) (definite bool, err error) {
	definite, err = canAccess(dir, unix.W_OK|unix.X_OK)
	switch {
	case errors.Is(err, syscall.EROFS):
	case errors.Is(err, syscall.EACCES) && readOnlyMount(dir):
	default:
		return definite, err
	}
	if _, searchErr := canAccess(dir, search); errors.Is(searchErr, syscall.EACCES) {
		return true, syscall.EACCES
	}
	return true, syscall.EROFS
}
