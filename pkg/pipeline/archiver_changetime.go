package pipeline

import (
	"os"
	"time"

	"github.com/scttfrdmn/cargoship/internal/changetime"
)

// statusChangeTime is info's status change time, the time of the last change
// to the file's data or its metadata (#2200). The calls that set a file's
// times (utimes, SetFileTime) don't set it, so a writer that restores a
// file's mtime after rewriting it still changes it; package changetime says
// which writers can keep it. On Unix it is the stat's ctime. On Windows
// it is the file's ChangeTime, which only a stat changetime.Stat took
// carries (#2418): each check stats an open file that way. It is zero when
// info carries none, as on a Windows volume that keeps none (FAT, exFAT).
func statusChangeTime(info os.FileInfo) time.Time {
	return changetime.Of(info)
}
