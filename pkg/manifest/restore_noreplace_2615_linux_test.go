package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// fsCasefoldFL is FS_CASEFOLD_FL, the inode flag `chattr +F` sets: the
// directory looks names up without case, on an ext4 or f2fs filesystem made
// with the casefold feature. x/sys/unix doesn't name it.
const fsCasefoldFL = 0x40000000

// makeFolding makes dir, which must be empty, an ext4 casefold directory
// (`chattr +F`), and reports whether it could: the filesystem needs the
// casefold feature, which most don't have (mkfs.ext4 -O casefold). It checks
// the directory then finds a name by another case.
func makeFolding(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	defer func() { _ = f.Close() }()
	flags, err := unix.IoctlGetInt(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		t.Logf("no casefold directory: FS_IOC_GETFLAGS: %v", err)
		return false
	}
	if err := unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, flags|fsCasefoldFL); err != nil {
		t.Logf("no casefold directory: chattr +F: %v", err)
		return false
	}
	probe := filepath.Join(dir, "casefold-probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatalf("write %s: %v", probe, err)
	}
	defer func() { _ = os.Remove(probe) }()
	_, err = os.Stat(filepath.Join(dir, "CASEFOLD-PROBE"))
	return err == nil
}
