//go:build darwin || freebsd

package pipeline

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// statIdentity is the identity of name in the directory dir is open on, not
// following a link, or of the file dir is open on when name is "", and its
// type. The identity is the device and inode number and the birth time,
// st_birthtime (#1732 review round 3): a file system reuses a freed inode
// number for another file, which has another birth time.
func statIdentity(dir int, name string) (string, os.FileMode, error) {
	return fstatIdentity(dir, name, func(st *unix.Stat_t) string {
		return fmt.Sprintf("@%d.%09d", st.Btim.Sec, st.Btim.Nsec)
	})
}
