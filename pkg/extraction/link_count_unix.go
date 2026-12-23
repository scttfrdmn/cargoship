//go:build unix

package extraction

import (
	"os"
	"syscall"
)

// soleLink reports whether fi is a file no other hard link names, so that
// removing it frees its bytes (#2744 review).
func soleLink(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

// otherLinks reports whether fi is a file another hard link names, so that
// its inode stays when it is removed (#2743).
func otherLinks(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}
