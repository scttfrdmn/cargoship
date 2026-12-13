//go:build windows

package pipeline

import (
	"os"
	"time"
)

// statusChangeTime is the zero time on Windows (#2200). The stat of an open
// file there gives its size and its last write, access and creation times,
// but no change time, so a file rewritten in place is caught by its size and
// last write time alone: one whose writer sets the last write time back
// (SetFileTime) after a same-size rewrite isn't.
func statusChangeTime(os.FileInfo) time.Time { return time.Time{} }
