//go:build unix

package config

import (
	"fmt"
	"os"
	"syscall"
)

// cwdOpenFlags are the flags the search opens a config file in the working
// directory with. With O_NONBLOCK, the open of a FIFO someone else put
// there returns, and the file is skipped, as one that isn't a regular file,
// where the open blocked until something wrote to it, and every command run
// there hung (#2709). The other candidates are opened as before: a FIFO a
// secrets or dotfile daemon feeds is read as it writes it (#2709 review).
const cwdOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK

// untrustedConfig says why the config file f in the working directory, open,
// of which info is what f.Stat says, must not be read, or "" when it may be
// (#2709): it isn't owned by the user CargoShip runs as, or its group or
// others can write to it. The reason says what to do about it.
func untrustedConfig(_ *os.File, info os.FileInfo) string {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "CargoShip can't tell who owns it"
	}
	return modeReason(info.Mode().Perm(), int(st.Uid), os.Geteuid())
}

// modeReason is untrustedConfig of a file with permission bits perm, owned
// by uid owner, read by uid me.
func modeReason(perm os.FileMode, owner, me int) string {
	if owner != me {
		return fmt.Sprintf("it is owned by uid %d, not by you (uid %d): move its settings to ~/.cargoship.yaml "+
			"if you trust them", owner, me)
	}
	if perm&0o022 != 0 {
		return fmt.Sprintf("its group or others can write to it (mode %04o): run chmod go-w on it to have it read", perm)
	}
	return ""
}
