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

// noFollowFlag is the flag the search adds to cwdOpenFlags to open a config
// file in the working directory that isn't a symbolic link: if one is put
// there after the search looked, the open fails, and doesn't follow it
// (#2709 review).
const noFollowFlag = syscall.O_NOFOLLOW

// untrustedConfig says why the config file f in the working directory, open,
// of which info is what f.Stat says, must not be read, or "" when it may be
// (#2709): it isn't owned by the user CargoShip runs as, or its group or
// others can write to it, or (#2709 review) it has more than one hard link
// (linksReason). The reason says what to do about it.
func untrustedConfig(_ *os.File, info os.FileInfo) string {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "CargoShip can't tell who owns it"
	}
	if reason := modeReason(info.Mode().Perm(), int(st.Uid), os.Geteuid()); reason != "" {
		return reason
	}
	return linksReason(uint64(st.Nlink))
}

// untrustedPath is untrustedConfig of the config file p in the working
// directory, which the search couldn't open, of which info is what
// os.Stat says (#2709 review): untrustedConfig judges info alone here.
func untrustedPath(_ string, info os.FileInfo) string {
	return untrustedConfig(nil, info)
}

// linkReason says why the symbolic link p in the working directory, of
// which link is what os.Lstat says, must not be followed, or "" when it may
// be (#2709 review): it isn't owned by the user CargoShip runs as.
func linkReason(_ string, link os.FileInfo) string {
	st, ok := link.Sys().(*syscall.Stat_t)
	if !ok {
		return "it is a symbolic link, and CargoShip can't tell who owns it"
	}
	return linkOwnerReason(int(st.Uid), os.Geteuid())
}

// linkOwnerReason is linkReason of a symbolic link owned by uid owner,
// followed by uid me.
func linkOwnerReason(owner, me int) string {
	if owner == me {
		return ""
	}
	return "it is a symbolic link " + ownedBy(owner, me) + linkAdvice
}

// hardLinks is how many hard links the file of which info is what os.Lstat
// says has.
func hardLinks(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 1
}

// ownedBy says that uid owner, not me, owns a file.
func ownedBy(owner, me int) string {
	return fmt.Sprintf("owned by uid %d, not by you (uid %d)", owner, me)
}

// modeReason is untrustedConfig of a file with permission bits perm, owned
// by uid owner, read by uid me.
func modeReason(perm os.FileMode, owner, me int) string {
	if owner != me {
		return "it is " + ownedBy(owner, me) + ": move its settings to ~/.cargoship.yaml if you trust them"
	}
	if perm&0o022 != 0 {
		return fmt.Sprintf("its group or others can write to it (mode %04o): run chmod go-w on it to have it read", perm)
	}
	return ""
}
