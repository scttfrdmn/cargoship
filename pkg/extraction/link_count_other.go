//go:build !unix

package extraction

import "os"

// soleLink reports whether fi is a file no other hard link names. Where a
// file's link count isn't read, as on Windows, it reports false, so a
// removed file is never credited for bytes it may not free (#2744 review).
func soleLink(os.FileInfo) bool { return false }

// otherLinks reports whether fi is a file another hard link names. Where a
// file's link count isn't read, as on Windows, it reports false: such a
// filesystem, NTFS among them, has no fixed number of inodes to use up
// (#2743).
func otherLinks(os.FileInfo) bool { return false }
