// Package changetime reads a file's status change time: the time of the
// last change to its data or its metadata. The calls that set a file's
// times, utimes on Unix and SetFileTime on Windows, set its modification
// time but not its change time, so a writer that sets the modification time
// back after a rewrite still moves it. That isn't proof against every
// writer: on Unix one that sets the system clock back keeps the change time
// as it was, and so does one on Windows that sets ChangeTime itself
// (SetFileInformationByHandle) or stops its handle updating it (a ChangeTime
// of -1). The checks that a file didn't change while a run read it (#2200,
// #2235), and that a file a resume skips is the one it re-read (#2369),
// compare it.
//
// On Unix it is the stat's ctime, which os.File.Stat gives. On Windows
// os.File.Stat gives none, though NTFS and ReFS keep one, ChangeTime, so
// Stat reads it from the file's handle (#2418). A Windows volume that keeps
// none, as FAT and exFAT don't, reports 0, and the stat carries no change
// time: Of gives the zero time, and the checks compare a file's size and
// modification time alone, as they did on Windows before #2418.
package changetime

import "time"

// filetimeEpochOffset is the count of 100-nanosecond intervals from 1601,
// the Windows epoch, to 1970, the Unix one.
const filetimeEpochOffset = 116444736000000000

// fromFiletime is t, a Windows FILETIME's count of 100-nanosecond intervals
// since 1601, as a time; the zero time for 0 or less, which a volume that
// keeps no such time reports.
func fromFiletime(t int64) time.Time {
	if t <= 0 {
		return time.Time{}
	}
	return time.Unix(0, (t-filetimeEpochOffset)*100)
}
