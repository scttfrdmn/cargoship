//go:build darwin || freebsd

package changetime

import (
	"os"
	"syscall"
	"time"
)

// Of is info's ctime, or the zero time when info carries no stat.
func Of(info os.FileInfo) time.Time {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}
	}
	return time.Unix(st.Ctimespec.Unix())
}
