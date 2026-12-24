//go:build unix

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	if reason := modeReason(info.Name(), info.Mode().Perm(), int(st.Uid), int(st.Gid), id); reason != "" {
		return reason
	}
	return linksReason(uint64(st.Nlink))
}

// identity is whom the search reads a config file in the working directory
// for (#2709 review round 6, 1): the user CargoShip runs as, uid, whose
// group it runs as is gid, and (review round 6, 5) under sudo the user who
// ran it, sudoUID, whose primary group is sudoGID, each 0 for none.
type identity struct {
	uid, gid         int
	sudoUID, sudoGID int
	// privateGroup says why gid, uid's primary group, isn't uid's private
	// group, as far as CargoShip can tell, or "" when it is
	// (userPrivateGroup).
	privateGroup func(uid, gid int) string
	// loginGroup is uid's primary group in the user database, or an error
	// where it can't be looked up (userLoginGroup); nil looks up none.
	loginGroup func(uid int) (int, error)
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
	id := identity{uid: euid, gid: egid, privateGroup: userPrivateGroup, loginGroup: userLoginGroup}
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

// groupReason says why group, the group of a file owned by owner, a user
// id owns, isn't that user's own, or "" when it is: their primary group, and
// their private group, as far as CargoShip can tell (privateGroup).
//
// #2709 review round 9, 1: the primary group was only the one CargoShip
// runs as, its egid, or SUDO_GID under sudo. After newgrp or sg, or under a
// setgid wrapper, that is another group, so the user's own 0664 file, of
// their private group, was skipped, and its security.require_encryption
// with it. Now the group the user database gives owner (loginGroup) is
// theirs too, and, where it can't be looked up, a group numbered as owner
// is, as privateGroupReason takes one.
func (id identity) groupReason(owner, group int) string {
	primary, known := id.gid, true
	if owner != id.uid {
		primary, known = id.sudoGID, id.sudoGID != 0
	}
	if known && group == primary {
		return id.privateGroup(owner, group)
	}
	login, err := id.lookupLoginGroup(owner)
	switch {
	case err == nil && group == login:
		return id.privateGroup(owner, group)
	case err != nil && known && group == owner && owner != 0:
		return id.privateGroup(owner, group)
	case !known:
		return fmt.Sprintf("sudo set no SUDO_GID, so CargoShip can't tell the primary group of uid %d, "+
			"who ran it", owner)
	case err == nil && login != primary:
		return fmt.Sprintf("that is neither your primary group, gid %d, nor the group you run as, gid %d, "+
			"so others in it can write to the file", login, primary)
	}
	return fmt.Sprintf("that isn't your primary group, gid %d, so others in it can write to the file", primary)
}

// lookupLoginGroup is uid's primary group in the user database, through
// loginGroup, or an error where there is no lookup.
func (id identity) lookupLoginGroup(uid int) (int, error) {
	if id.loginGroup == nil {
		return 0, errors.New("no user lookup")
	}
	return id.loginGroup(uid)
}

// userLoginGroup is uid's primary group, as the user database gives it.
func userLoginGroup(uid int) (int, error) {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return 0, err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return 0, fmt.Errorf("primary group %q of uid %d: %w", u.Gid, uid, err)
	}
	return gid, nil
}

// userPrivateGroup says why gid, uid's primary group, isn't uid's private
// group, or "" when it is (privateGroupReason, from the user database and
// the files /etc/group and /etc/passwd).
func userPrivateGroup(uid, gid int) string {
	return privateGroupReason(uid, gid, user.LookupId, user.LookupGroupId, os.ReadFile)
}

// privateGroupReason says why gid, uid's primary group, isn't uid's private
// group, as far as CargoShip can tell, or "" when it is: the user private
// group Debian, Ubuntu, Fedora and RHEL give each user, with a umask of 002,
// so a file the user creates is 0664. lookupUser and lookupGroup, the user
// database, must give uid the primary group gid, named as uid's user is;
// macOS's staff, every user's primary group there, isn't one. Nor is one
// that the files readFile reads give another user (otherInGroup).
//
// #2709 review round 11: a group named as its user can have members
// (usermod -aG alice bob, to share a project directory), and bob could
// then change alice's 0664 ./.cargoship.yaml. /etc/group's member list and
// /etc/passwd's primary groups are read, where readable; members a
// directory service (LDAP, SSSD) adds aren't seen, nor are any where a
// lookup fails and the group's number is taken (below).
//
// #2709 review round 7, 3: a build without cgo, as CargoShip's releases
// are, can't look up an LDAP, SSSD or AD user, so no group was one, and such
// a user's own 0664 file was skipped. Where a lookup fails, a group
// numbered as its user is one, as useradd and SSSD's auto_private_groups
// make it; root's group 0, BSD's and macOS's wheel, isn't. Round 8, 3: only
// there. Round 7 took the number first, without a lookup, so a group "devs"
// that others are in, numbered as one of them, was taken as theirs alone.
func privateGroupReason(uid, gid int, lookupUser func(string) (*user.User, error),
	lookupGroup func(string) (*user.Group, error), readFile func(string) ([]byte, error)) string {
	numbered := gid == uid && uid != 0
	unnumbered := fmt.Sprintf("it isn't numbered as your uid, %d, is, as a user private group is", uid)
	u, err := lookupUser(strconv.Itoa(uid))
	if err != nil {
		if numbered {
			return ""
		}
		return fmt.Sprintf("%s, and CargoShip can't look you up to tell otherwise (%v), as happens to an LDAP, "+
			"SSSD or AD user with a build without cgo", unnumbered, err)
	}
	if u.Gid != strconv.Itoa(gid) {
		return fmt.Sprintf("the user database gives you primary group %s, not it", u.Gid)
	}
	g, err := lookupGroup(u.Gid)
	if err != nil {
		if numbered {
			return ""
		}
		return fmt.Sprintf("%s, and CargoShip can't look the group up to tell otherwise (%v)", unnumbered, err)
	}
	if g.Name != u.Username {
		return fmt.Sprintf("it is %s, not a group named as you (%s) are, so others may be in it", g.Name, u.Username)
	}
	if other := otherInGroup(gid, u.Username, readFile); other != "" {
		return fmt.Sprintf("it is named as you (%s) are, but %s, so they can write to the file", u.Username, other)
	}
	return ""
}

// otherInGroup names a user other than name whom group gid holds, as
// /etc/group lists its members and /etc/passwd its users' primary groups,
// read through readFile (#2709 review round 11): "" for none, and for a
// file it can't read. A NIS entry (+ or -) isn't read.
func otherInGroup(gid int, name string, readFile func(string) ([]byte, error)) string {
	id := strconv.Itoa(gid)
	for _, f := range colonEntries(readFile, "/etc/group", 4) { // name:password:gid:members
		if f[2] != id {
			continue
		}
		for _, m := range strings.Split(f[3], ",") {
			if m = strings.TrimSpace(m); m != "" && m != name {
				return fmt.Sprintf("/etc/group lists %s in it", m)
			}
		}
	}
	for _, f := range colonEntries(readFile, "/etc/passwd", 4) { // name:password:uid:gid:...
		if f[3] == id && f[0] != name {
			return fmt.Sprintf("/etc/passwd makes it %s's primary group too", f[0])
		}
	}
	return ""
}

// colonEntries is the colon-separated entries of the file path, read through
// readFile, that have at least n fields: none when it can't be read.
// Comments, blank lines and NIS entries (+ or -) are left out.
func colonEntries(readFile func(string) ([]byte, error), path string, n int) [][]string {
	data, err := readFile(path)
	if err != nil {
		return nil
	}
	var out [][]string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			continue
		}
		if f := strings.Split(line, ":"); len(f) >= n {
			out = append(out, f)
		}
	}
	return out
}

// keepOwner gives tmp, the file writeFileAtomic renames over path, the one
// of which prior is what Stat said, that file's owner and group, when it
// runs as root, euid 0, through chown (#2709 review round 7, 2). A process
// that isn't root's can't give a file away, and the file it replaces is its
// own to replace; nor is there an owner to give back to a file root owns.
//
// #2709 review round 8, 2: a chown that failed failed the write, though
// FAT, exFAT and NFS with root_squash refuse root's chown (EPERM or
// ENOTSUP) whatever the file. There the file is written root's, and the
// warning returned says so, that a run without sudo skips it, and the chown
// that gives it back. Any other failure fails the write.
func keepOwner(tmp, path string, prior os.FileInfo, euid int,
	chown func(name string, uid, gid int) error) (warning string, err error) {
	if prior == nil || euid != 0 {
		return "", nil
	}
	st, ok := prior.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) == euid {
		return "", nil
	}
	err = chown(tmp, int(st.Uid), int(st.Gid))
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.EOPNOTSUPP):
		return fmt.Sprintf("%s is owned by root now: its filesystem didn't let CargoShip give it back its owner, "+
			"uid %d, and group, gid %d (%v), so a run without sudo skips it; run sudo chown %d:%d %s to give "+
			"it back", path, st.Uid, st.Gid, err, st.Uid, st.Gid, path), nil
	}
	return "", fmt.Errorf("give it the owner, uid %d, and group, gid %d, of the file it replaces: %w",
		st.Uid, st.Gid, err)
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

// rootTookReason says why a run without sudo would skip path, a config file
// in the working directory config --edit edited as root, euid 0: prior, what
// os.Lstat said of it before the editor ran, was another user's, and now,
// what it says after, is root's, as an editor that saves a new file and
// renames it over the old leaves it (#2709 review round 9, 3). "" when it
// isn't so.
func rootTookReason(path string, prior, now os.FileInfo, euid int) string {
	was, ok := prior.Sys().(*syscall.Stat_t)
	is, isOK := now.Sys().(*syscall.Stat_t)
	if euid != 0 || !ok || !isOK || was.Uid == 0 || is.Uid != 0 {
		return ""
	}
	return fmt.Sprintf("your editor left it owned by root, not by uid %d, as it was, so a run without sudo skips "+
		"it; run sudo chown %d:%d %s to give it back", was.Uid, was.Uid, was.Gid, path)
}

// hardLinks is how many hard links the file p, of which info is what
// os.Lstat says, has.
func hardLinks(_ string, info os.FileInfo) uint64 {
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

// modeReason is untrustedConfig of the file name in the working directory,
// with permission bits perm, owned by uid owner and group gid group, read
// for id.
//
// #2709 review round 6, 1: a file its group can write to was skipped
// whatever the group. Debian, Ubuntu, Fedora and RHEL give each user a
// group of their own and a umask of 002, so the user's own
// ./.cargoship.yaml there is 0664, and was skipped, its
// security.require_encryption with it: an upload ran unencrypted. It is
// read now when the group is the user's own primary group, and their
// private group, as far as CargoShip can tell (identity.groupReason). One
// others can write to is skipped
// always, as is every file on a FAT, exFAT or SMB mount, which shows each
// file as 0777. Review round 7, 3: the warning says why the group isn't
// the user's own, and what to run.
func modeReason(name string, perm os.FileMode, owner, group int, id identity) string {
	if !id.owns(owner) {
		return "it is " + ownedBy(owner, id) + ": " + ownerCheck
	}
	if perm&0o002 != 0 {
		return fmt.Sprintf("others can write to it (mode %04o), as every file on a FAT, exFAT or SMB mount shows: "+
			"none of its settings apply; anyone who can write to it may have changed them, so check "+checkedSettings+
			", then run chmod o-w ./%s to have it read, or move its settings to ~/.cargoship.yaml", perm, name)
	}
	if perm&0o020 == 0 {
		return ""
	}
	if why := id.groupReason(owner, group); why != "" {
		return fmt.Sprintf("its group, gid %d, can write to it (mode %04o), and %s: none of its settings apply; "+
			"anyone in the group may have changed them, so check "+checkedSettings+", then run chmod g-w ./%s to "+
			"have it read", group, perm, why, name)
	}
	return ""
}

// sharedDirReason says why someone other than the user CargoShip runs as, or
// root, can create entries in dir, the directory of the config file config
// --edit opens, or "" when no one can (#2765): a link made there while the
// editor runs can send its save into another file of the user's. "" too
// for a directory that isn't there, where the edit can't create the file.
// It reads the mode and owner, not ACLs (the #2791 review, round 1,
// finding 2), so an ACL entry that lets another user create entries passes
// on macOS, and on Linux is seen only as the group mask's g+w. err is why
// it can't tell (the #2791 review, round 4, finding 1).
func sharedDirReason(dir string) (string, error) {
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("can't tell who owns %s", dir)
	}
	return dirModeReason(info.Mode(), int(st.Uid), int(st.Gid), currentIdentity()), nil
}

// dirModeReason is sharedDirReason of a directory of mode mode, owned by uid
// owner and group gid group, for id: it is owned by another user than id's,
// or root; others can create entries in it, sticky or not, since a sticky
// bit stops them removing an entry, not making one; or its group can, and
// that group isn't id's own private group (identity.groupReason), whose
// owner, for a directory root owns, is id's user.
func dirModeReason(mode os.FileMode, owner, group int, id identity) string {
	perm := mode.Perm()
	sticky := ""
	if mode&os.ModeSticky != 0 {
		sticky = ", sticky, which stops others removing an entry, not making one"
	}
	switch {
	case owner != 0 && !id.owns(owner):
		return "it is " + ownedBy(owner, id)
	case perm&0o002 != 0:
		return fmt.Sprintf("others can create entries in it (mode %04o%s)", perm, sticky)
	case perm&0o020 == 0:
		return ""
	}
	who := owner
	if !id.owns(owner) {
		who = id.uid
	}
	why := id.groupReason(who, group)
	if why == "" {
		return ""
	}
	return fmt.Sprintf("its group, gid %d, can create entries in it (mode %04o%s), and %s", group, perm, sticky,
		strings.ReplaceAll(why, "write to the file", "create entries in it"))
}

// maxEditLinks is how many links sharedEditDir follows from the path named,
// as many as Linux's path resolution follows.
const maxEditLinks = 40

// sharedEditDir resolves path as the kernel does, component by component,
// and says why of the first directory, of those it judges, that others can
// create entries in (sharedDirReason), or that others can rename the
// entries of (ancestorReason), and where, how path reaches it: each that
// holds a link the path resolves through, and the directory of the file it
// ends at, which the editor saves into, and the directories above those.
// why is "" for none, and err why the path can't be resolved (#2765).
//
// The #2791 review, round 1, finding 1: only path's own directory was
// judged, the link's, while the editor saves where the link leads. Round 2:
// a link the path resolves through as a directory, ~/cfg in
// ~/cfg/cargoship.yaml, was followed by os.Stat unjudged, so another
// user's link in /tmp it led through could be repointed while the editor
// ran; and a relative target was cleaned lexically, so in
// sub/../cargoship.yaml, sub a link to /tmp/d, the .. was taken in the
// directory sub is in, not in /tmp/d's, where the kernel takes it. So the
// path is resolved as the kernel resolves it: a ".." is taken in the
// directory resolved so far, a link's target is resolved in its stead, its
// directory judged first, and an entry that isn't there ends the
// resolution, as nothing below it can be a link.
//
// Round 3, finding 2: the directories above those it judges weren't
// judged, so in /shared/mine/cargoship.yaml, /shared 0777 and not sticky,
// another user could move /shared/mine aside while the editor ran, make a
// /shared/mine of theirs with a link at cargoship.yaml, and the save went
// where it led. Each directory above one it judges is judged now
// (ancestorReason): it is refused when others can write to it and it isn't
// sticky; a sticky one, as /tmp is, is accepted, and its group bits aren't
// judged.
//
// Round 3, finding 1: only sharedDirReason was a no-op on Windows, so this
// refused there, where the help says nothing is checked, when it couldn't
// resolve the path: a Getwd or EvalSymlinks that fails on a subst or mapped
// drive, an Lstat or Readlink error, a chain of links too long. It is unix
// alone now; on Windows, and where CargoShip can't tell who can create
// entries, it refuses nothing (locate_windows.go, locate_other.go).
//
// Round 4, finding 1: a path it couldn't resolve, a Getwd, EvalSymlinks,
// Lstat, Readlink or Stat that fails, as one of a file taken for a
// directory, or of one CargoShip can't search, does, or a chain of more
// than maxEditLinks links, was refused as a directory others can write to,
// which it needn't be. err says what failed now. Finding 3: the rest of the
// path after an entry that isn't there was cleaned lexically, so in
// missing/../shared/cargoship.yaml the ".." cancelled a name the kernel
// never gets past, and shared was judged. The rest is joined unchanged,
// and when a ".." is in it the path is resolved no further: the directory
// that the entry isn't in, the deepest there, is judged.
func sharedEditDir(path string) (where, why string, err error) {
	above := map[string]bool{} // the directories ancestorReason judged
	// Not filepath.Abs, which cleans the path lexically: a relative path is
	// resolved from the working directory, whose path EvalSymlinks gives
	// without links, so a ".." in it is the kernel's.
	vol := filepath.VolumeName(path)
	resolved := vol + string(filepath.Separator)
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err == nil {
			wd, err = filepath.EvalSymlinks(wd)
		}
		if err != nil {
			return "", "", fmt.Errorf("the working directory: %w", err)
		}
		vol, resolved = filepath.VolumeName(wd), wd
	}
	// judge is why of dir, a directory the path resolves through or ends in,
	// and of those above it, with the risk of each (round 4, finding 2).
	judge := func(dir string) (string, error) {
		why, err := sharedDirReason(dir)
		switch {
		case err != nil:
			return "", err
		case why != "":
			return why + ": a link made there while your editor runs can send its save into another file of yours",
				nil
		}
		return ancestorReason(dir, above)
	}
	queue := pathComponents(path[len(filepath.VolumeName(path)):])
	for hops := 0; len(queue) > 0; {
		c := queue[0]
		queue = queue[1:]
		switch c {
		case ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, c)
		li, err := os.Lstat(next)
		switch {
		case errors.Is(err, fs.ErrNotExist) && slices.Contains(queue, ".."):
			why, err := judge(resolved)
			return fmt.Sprintf("%s goes through %s, which isn't there, so it is resolved no further than %s", path,
				next, resolved), why, err
		case errors.Is(err, fs.ErrNotExist):
			// Unchanged: no ".." is left to cancel a name in it.
			resolved = strings.Join(append([]string{next}, queue...), string(filepath.Separator))
			queue = nil
		case err != nil:
			return "", "", err
		case li.Mode()&fs.ModeSymlink != 0:
			if why, err := judge(resolved); why != "" || err != nil {
				return fmt.Sprintf("%s resolves through the link %s, which is in %s", path, next, resolved), why, err
			}
			if hops++; hops > maxEditLinks {
				return "", "", fmt.Errorf("it leads through more than %d links", maxEditLinks)
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", "", err
			}
			if filepath.IsAbs(target) || filepath.VolumeName(target) != "" {
				v := filepath.VolumeName(target)
				if v == "" {
					v = vol
				}
				resolved, target = v+string(filepath.Separator), target[len(filepath.VolumeName(target)):]
			}
			queue = append(pathComponents(target), queue...)
		default:
			resolved = next
		}
	}
	dir := filepath.Dir(resolved)
	if dir == resolved {
		return "", "", nil
	}
	if why, err = judge(dir); why == "" || err != nil {
		return "", "", err
	}
	if resolved == path {
		return path + " is in " + dir, why, nil
	}
	return fmt.Sprintf("%s resolves to %s, which is in %s", path, resolved, dir), why, nil
}

// pathComponents returns the names in p, a path, in order, without the
// empty ones its separators leave.
func pathComponents(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r < 0x80 && os.IsPathSeparator(uint8(r)) })
}

// ancestorReason says why others can rename the entries of a directory
// above dir, one sharedEditDir judges, or "" when they can't (the #2791
// review, round 3, finding 2): they can move the directory below it aside
// while the editor runs, and put one of theirs in its place, with a link
// where the editor saves. dir is absolute and resolved. One that isn't
// there is passed, as are those above one in above, those already judged.
// err is why it can't tell (round 4, finding 1).
func ancestorReason(dir string, above map[string]bool) (string, error) {
	for d := filepath.Dir(dir); ; d = filepath.Dir(d) {
		if above[d] {
			return "", nil
		}
		above[d] = true
		info, err := os.Stat(d)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return "", err
		default:
			if why := ancestorModeReason(d, info.Mode()); why != "" {
				return why + ": they can move the directory below it aside while your editor runs, and put one " +
					"of theirs in its place, with a link where your editor saves that sends the save into " +
					"another file of yours", nil
			}
		}
		if filepath.Dir(d) == d {
			return "", nil
		}
	}
}

// ancestorModeReason is ancestorReason of name, a directory above one
// sharedEditDir judges, of mode mode: others can write to it (o+w), and it
// isn't sticky. A sticky one, as /tmp is, is fine: others can make entries
// in it, but not rename the user's. Its group bits and owner aren't judged:
// on macOS staff, every local user's primary group, can write to a volume
// mounted noowners (drwxrwxr-x you:staff), which can't be told from a
// shared one, so only the provably bad case is refused.
func ancestorModeReason(name string, mode os.FileMode) string {
	if mode&os.ModeSticky != 0 || mode.Perm()&0o002 == 0 {
		return ""
	}
	return fmt.Sprintf("others can rename the entries of %s, above it (mode %04o, not sticky)", name, mode.Perm())
}
