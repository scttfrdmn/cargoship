//go:build linux

package migration

import (
	"fmt"
	"syscall"
)

// getBlockSize returns the allocation unit of the filesystem a path is on,
// statfs's f_frsize for a local filesystem of a type migrate knows reports
// it there, and 0 for any other (blockOfMagic, #2761).
func getBlockSize(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	// f_type is a 32-bit magic number in an integer of the architecture's
	// width and sign.
	return blockOfMagic(uint32(stat.Type), int64(stat.Frsize)), nil
}
