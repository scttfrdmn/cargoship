//go:build unix

package config

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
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
// (#2709): it isn't owned by the user CargoShip runs as, or others can write
// to it, or a group can that isn't the user's own (modeReason), or (#2709
// review) it has more than one hard link (linksReason). The reason says
// what to do about it.
func untrustedConfig(_ *os.File, info os.FileInfo) string {
	return untrustedFor(info, currentIdentity())
}

// untrustedFor is untrustedConfig of the file of which info is what Stat
// says, read for id.
func untrustedFor(info os.FileInfo, id identity) string {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "CargoShip can't tell who owns it"
	}
	if reason := modeReason(info.Mode().Perm(), int(st.Uid), int(st.Gid), id); reason != "" {
		return reason
	}
	return linksReason(uint64(st.Nlink))
}

// identity is whom the search reads a config file in the working directory
// for (#2709 review round 6, 1): the user CargoShip runs as, uid, whose
// primary group is gid, and (review round 6, 5) under sudo the user who ran
// it, sudoUID, whose primary group is sudoGID, each 0 for none.
type identity struct {
	uid, gid         int
	sudoUID, sudoGID int
	// ownGroup reports whether gid is a group of uid's alone
	// (userPrivateGroup).
	ownGroup func(uid, gid int) bool
}

// currentIdentity is the identity of the process: its effective uid and
// gid, and the user who ran it under sudo (identityOf).
func currentIdentity() identity {
	return identityOf(os.Geteuid(), os.Getegid(), os.Getenv)
}

// identityOf is the identity of a process of effective uid euid and gid
// egid, whose environment getenv reads. #2709 review round 6, 5: run as
// root with SUDO_UID set to a uid, as sudo sets it, the user who ran sudo
// owns the files the search reads too, as git's safe.directory takes them:
// "sudo cargoship upload" run in the user's own project read none of its
// ./.cargoship.yaml, root's not being. SUDO_GID is that user's primary
// group. A uid that isn't a number, is 0, root's own, or is 4294967295,
// which is -1 as a uid_t, is none; so is any for a process that isn't
// root's, since anyone can set SUDO_UID.
func identityOf(euid, egid int, getenv func(string) string) identity {
	id := identity{uid: euid, gid: egid, ownGroup: userPrivateGroup}
	if euid != 0 {
		return id
	}
	if u, ok := sudoID(getenv("SUDO_UID")); ok {
		id.sudoUID = u
		if g, ok := sudoID(getenv("SUDO_GID")); ok {
			id.sudoGID = g
		}
	}
	return id
}

// sudoID parses s, a uid or gid sudo set in the environment, and reports
// whether it is one: a decimal uid_t other than 0, root's, and 4294967295,
// which is -1.
func sudoID(s string) (int, bool) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n == 0 || n == 1<<32-1 {
		return 0, false
	}
	return int(n), true
}

// owns reports whether owner is the user id reads for, or the user who ran
// it under sudo.
func (id identity) owns(owner int) bool {
	return owner == id.uid || (id.sudoUID > 0 && owner == id.sudoUID)
}

// ownGroupOf reports whether group, the group of a file owned by owner, a
// user id owns, is that user's own: their primary group, and a group of
// theirs alone (ownGroup).
func (id identity) ownGroupOf(owner, group int) bool {
	if owner != id.uid && (id.sudoGID == 0 || group != id.sudoGID) {
		return false
	}
	if owner == id.uid && group != id.gid {
		return false
	}
	return id.ownGroup(owner, group)
}

// userPrivateGroup reports whether gid is a group of uid's alone, as the
// user database tells it: uid's primary group, named as uid's user is. That
// is the user private group Debian, Ubuntu, Fedora and RHEL give each user,
// with a umask of 002, so a file the user creates is 0664. A group that
// isn't named so, such as macOS's staff, every user's primary group there,
// or a user the database doesn't know, isn't one.
func userPrivateGroup(uid, gid int) bool {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil || u.Gid != strconv.Itoa(gid) {
		return false
	}
	g, err := user.LookupGroupId(u.Gid)
	return err == nil && g.Name == u.Username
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
	return linkOwnerReason(int(st.Uid), currentIdentity())
}

// linkOwnerReason is linkReason of a symbolic link owned by uid owner,
// followed for id.
func linkOwnerReason(owner int, id identity) string {
	if id.owns(owner) {
		return ""
	}
	return "it is a symbolic link " + ownedBy(owner, id) + linkAdvice
}

// hardLinks is how many hard links the file of which info is what os.Lstat
// says has.
func hardLinks(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 1
}

// ownedBy says that uid owner, not the user id reads for, owns a file.
func ownedBy(owner int, id identity) string {
	if id.sudoUID > 0 {
		return fmt.Sprintf("owned by uid %d, not by you (uid %d, run by uid %d with sudo)", owner, id.uid, id.sudoUID)
	}
	return fmt.Sprintf("owned by uid %d, not by you (uid %d)", owner, id.uid)
}

// modeReason is untrustedConfig of a file with permission bits perm, owned
// by uid owner and group gid group, read for id.
//
// #2709 review round 6, 1: a file its group can write to was skipped
// whatever the group. Debian, Ubuntu, Fedora and RHEL give each user a
// group of their own and a umask of 002, so the user's own
// ./.cargoship.yaml there is 0664, and was skipped, its
// security.require_encryption with it: an upload ran unencrypted. It is
// read now when the group is the user's own primary group, and a group of
// theirs alone (identity.ownGroup). One others can write to is skipped
// always, as is every file on a FAT, exFAT or SMB mount, which shows each
// file as 0777.
func modeReason(perm os.FileMode, owner, group int, id identity) string {
	if !id.owns(owner) {
		return "it is " + ownedBy(owner, id) + ": move its settings to ~/.cargoship.yaml if you trust them"
	}
	switch {
	case perm&0o002 != 0:
		return fmt.Sprintf("others can write to it (mode %04o), as every file on a FAT, exFAT or SMB mount shows, "+
			"so none of its settings apply: run chmod o-w on it to have it read, or move its settings to "+
			"~/.cargoship.yaml", perm)
	case perm&0o020 != 0 && !id.ownGroupOf(owner, group):
		return fmt.Sprintf("its group, gid %d, which isn't a group of yours alone, can write to it (mode %04o), so "+
			"none of its settings apply: run chmod g-w on it to have it read", group, perm)
	}
	return ""
}
