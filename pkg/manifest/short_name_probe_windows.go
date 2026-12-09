//go:build windows

package manifest

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// makesShortNames reports whether the volume under destDir, which root
// holds, gives a file it creates an 8.3 short name (#2071). Windows 8 and
// later make them on the system drive only, by default, and the setting is
// a volume's. It creates a file with a long name in destDir and asks Windows
// for its short name. It fails closed: a probe that can't be made or read
// counts as a volume that makes them.
func makesShortNames(root *os.Root, destDir string) bool {
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return true
	}
	name := restoreTempPrefix + "probe-" + hex.EncodeToString(suffix[:]) + ".tmp"
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return true
	}
	_ = f.Close()
	defer func() { _ = root.Remove(name) }()
	abs, err := filepath.Abs(filepath.Join(destDir, name))
	if err != nil {
		return true
	}
	long, err := syscall.UTF16PtrFromString(abs)
	if err != nil {
		return true
	}
	buf := make([]uint16, syscall.MAX_PATH)
	for {
		n, err := syscall.GetShortPathName(long, &buf[0], uint32(len(buf)))
		switch {
		case err != nil || n == 0:
			return true
		case int(n) > len(buf):
			buf = make([]uint16, n)
			continue
		}
		return !strings.EqualFold(filepath.Base(syscall.UTF16ToString(buf[:n])), name)
	}
}
