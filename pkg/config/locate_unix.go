//go:build unix

package config

import (
	"fmt"
	"os"
	"syscall"
)

// untrustedConfig says why the config file p in the working directory, of
// which info is what os.Stat says, must not be read, or "" when it may be
// (#2709): it isn't owned by the user CargoShip runs as, or its group or
// others can write to it. The reason says what to do about it.
func untrustedConfig(_ string, info os.FileInfo) string {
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
