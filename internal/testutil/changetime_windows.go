//go:build windows

package testutil

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// VolumeKeepsChangeTime reports whether the volume path is on keeps a status
// change time (#2418), and names its file system, as
// GetVolumeInformationByHandleW gives it. On Windows NTFS and ReFS keep one,
// FILE_BASIC_INFO's ChangeTime, and FAT and exFAT keep none. A test that
// reads no change time skips only where the volume keeps none: on NTFS or
// ReFS a zero is a reader that is broken, which a skip would hide (#2424
// review).
func VolumeKeepsChangeTime(path string) (keeps bool, fileSystem string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return false, "", err
	}
	defer func() { _ = f.Close() }()
	rc, err := f.SyscallConn()
	if err != nil {
		return false, "", err
	}
	var name [windows.MAX_PATH + 1]uint16
	var volErr error
	if err := rc.Control(func(h uintptr) {
		volErr = windows.GetVolumeInformationByHandle(windows.Handle(h), nil, 0, nil, nil, nil, &name[0], uint32(len(name)))
	}); err != nil {
		return false, "", err
	}
	if volErr != nil {
		return false, "", &os.PathError{Op: "GetVolumeInformationByHandle", Path: path, Err: volErr}
	}
	fileSystem = windows.UTF16ToString(name[:])
	return strings.EqualFold(fileSystem, "NTFS") || strings.EqualFold(fileSystem, "ReFS"), fileSystem, nil
}
