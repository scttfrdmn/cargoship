//go:build unix && !linux && !darwin && !freebsd

package pipeline

import (
	"os"

	"golang.org/x/sys/unix"
)

// statIdentity is the identity of name in the directory dir is open on, not
// following a link, or of the file dir is open on when name is "", and its
// type: the device and inode number. Here, unlike Linux, macOS and FreeBSD,
// it carries no birth time (#1732 review round 3), so a file given the inode
// number of one removed since the scan isn't told from it.
func statIdentity(dir int, name string) (string, os.FileMode, error) {
	return fstatIdentity(dir, name, func(*unix.Stat_t) string { return "" })
}
