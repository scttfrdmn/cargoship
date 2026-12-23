//go:build windows

package migration

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	getVolumePathName = kernel32.NewProc("GetVolumePathNameW")
	getDiskFreeSpace  = kernel32.NewProc("GetDiskFreeSpaceW")
	getDriveType      = kernel32.NewProc("GetDriveTypeW")
)

// getBlockSize returns the cluster of the volume a path is on: its sectors
// per cluster times its bytes per sector, as GetDiskFreeSpace reports them
// for the volume's root, which GetVolumePathName finds, a mounted folder's
// too (#2761). It is 0, none, for a remote drive, as GetDriveType reports
// it, whose cluster is what its server says (trustedDrive, the #2838
// review, 1).
func getBlockSize(path string) (int64, error) {
	p, err := syscall.UTF16FromString(path)
	if err != nil {
		return 0, fmt.Errorf("failed to convert path: %w", err)
	}
	// The volume's root is the path or a prefix of it, with a trailing
	// backslash.
	root := make([]uint16, max(len(p)+1, syscall.MAX_PATH+1))
	if ret, _, err := getVolumePathName.Call(uintptr(unsafe.Pointer(&p[0])), uintptr(unsafe.Pointer(&root[0])),
		uintptr(len(root))); ret == 0 {
		return 0, fmt.Errorf("GetVolumePathName failed: %w", err)
	}
	if driveType, _, _ := getDriveType.Call(uintptr(unsafe.Pointer(&root[0]))); !trustedDrive(uint32(driveType)) {
		return 0, nil
	}
	var sectorsPerCluster, bytesPerSector, freeClusters, totalClusters uint32
	if ret, _, err := getDiskFreeSpace.Call(uintptr(unsafe.Pointer(&root[0])),
		uintptr(unsafe.Pointer(&sectorsPerCluster)), uintptr(unsafe.Pointer(&bytesPerSector)),
		uintptr(unsafe.Pointer(&freeClusters)), uintptr(unsafe.Pointer(&totalClusters))); ret == 0 {
		return 0, fmt.Errorf("GetDiskFreeSpace failed: %w", err)
	}
	return clusterSize(sectorsPerCluster, bytesPerSector), nil
}
