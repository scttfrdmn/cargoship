//go:build windows

package migration

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	getDiskFreeSpaceEx = kernel32.NewProc("GetDiskFreeSpaceExW")
)

// getAvailableDiskSpace returns the available disk space for a path on Windows
func getAvailableDiskSpace(path string) (int64, error) {
	var freeBytesAvailable uint64
	var totalBytes uint64
	var totalFreeBytes uint64

	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, fmt.Errorf("failed to convert path: %w", err)
	}

	ret, _, err := getDiskFreeSpaceEx.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(unsafe.Pointer(&freeBytesAvailable)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFreeBytes)),
	)

	if ret == 0 {
		return 0, fmt.Errorf("GetDiskFreeSpaceEx failed: %w", err)
	}
	// #2800 review: a volume that reports no size has no known free space.
	if totalBytes == 0 {
		return 0, fmt.Errorf("%s: %w (GetDiskFreeSpaceEx reports 0 bytes in all)", path, errNoSize)
	}

	return int64(freeBytesAvailable), nil
}

// getInodeStat reports no inodes, as btrfs does: NTFS grows its file table
// as it needs to, so it has no fixed number of them (#2743, entryLimits).
func getInodeStat(string) (files, ffree uint64, kind inodeKind, err error) {
	return 0, 0, inodesDynamic, nil
}
