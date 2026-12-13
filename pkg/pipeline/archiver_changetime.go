//go:build !windows

package pipeline

import (
	"os"
	"time"
)

// statusChangeTime is info's ctime, the time of the last change to the file's
// data or its inode (#2200). Unlike the modification time it can't be set
// back, so a writer that restores a file's mtime after rewriting it still
// changes it. It is zero when info carries no stat.
func statusChangeTime(info os.FileInfo) time.Time {
	_, _, ctime, err := GetFileTimes(info)
	if err != nil {
		return time.Time{}
	}
	return ctime
}
