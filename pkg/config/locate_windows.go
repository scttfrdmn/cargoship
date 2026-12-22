//go:build windows

package config

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// cwdOpenFlags are the flags the search opens a config file in the working
// directory with.
const cwdOpenFlags = os.O_RDONLY

// noFollowFlag is the flag the search adds to cwdOpenFlags to open a config
// file in the working directory that isn't a symbolic link: none on Windows,
// where FILE_FLAG_OPEN_REPARSE_POINT would also open a cloud file's
// placeholder, OneDrive's, without its data. The search looks again after
// the open instead (cwdSearch.candidate).
const noFollowFlag = 0

// untrustedConfig says why the config file f in the working directory, open,
// must not be read, or "" when it may be (#2709). On Windows that is when
// its owner, read from the open handle, isn't the user CargoShip runs as,
// nor the Administrators group with that user an elevated member of it, as
// git for Windows has it for a repository: an elevated administrator's
// files are owned by that group. #2709 review: or it has more than one hard
// link (linksReason).
//
// Windows has no group or other write bits, and its ACLs aren't checked: a
// file of the user's own that its ACL lets others write to is read.
func untrustedConfig(f *os.File, _ os.FileInfo) string {
	h := windows.Handle(f.Fd())
	who, err := handleOwner(h)
	switch {
	case err != nil:
		return fmt.Sprintf("CargoShip can't read its owner (%v)", err)
	case who != "":
		return ownerAdvice(who)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Sprintf("CargoShip can't count its hard links (%v)", err)
	}
	return linksReason(uint64(info.NumberOfLinks))
}

// linkReason says why the symbolic link p in the working directory must
// not be followed, or "" when it may be (#2709 review): its own owner, read
// from a handle on the link, fails as untrustedConfig has it.
func linkReason(p string, _ os.FileInfo) string {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return fmt.Sprintf("it is a symbolic link, and CargoShip can't read its owner (%v)", err)
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return fmt.Sprintf("it is a symbolic link, and CargoShip can't read its owner (%v)", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	who, err := handleOwner(h)
	switch {
	case err != nil:
		return fmt.Sprintf("it is a symbolic link, and CargoShip can't read its owner (%v)", err)
	case who != "":
		return "it is a symbolic link " + who + linkAdvice
	}
	return ""
}

// untrustedPath is untrustedConfig of the config file p in the working
// directory, which the search couldn't open (#2709 review): its owner,
// read by its path, which an owner may read whatever the file's ACL says.
// Its hard links can't be counted without a handle, but a file the search
// can't open is never read: every reader fails on it.
func untrustedPath(p string, _ os.FileInfo) string {
	sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Sprintf("CargoShip can't read its owner (%v)", err)
	}
	who, err := descriptorOwner(sd)
	switch {
	case err != nil:
		return fmt.Sprintf("CargoShip can't read its owner (%v)", err)
	case who != "":
		return ownerAdvice(who)
	}
	return ""
}

// hardLinks is how many hard links the file of which info is what os.Lstat
// says has: 1, as os.Lstat doesn't count them on Windows. The search
// counts them on the open handle (untrustedConfig).
func hardLinks(_ os.FileInfo) uint64 {
	return 1
}

// handleOwner says who owns the file open as h, as ownerMismatch says it,
// when untrustedConfig has it fail: "" when it passes.
func handleOwner(h windows.Handle) (string, error) {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return "", err
	}
	return descriptorOwner(sd)
}

// descriptorOwner is handleOwner of a file whose security descriptor, with
// its owner, is sd.
func descriptorOwner(sd *windows.SECURITY_DESCRIPTOR) (string, error) {
	owner, _, err := sd.Owner()
	if err != nil {
		return "", err
	}
	if owner == nil {
		return "", errors.New("it has none")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("read the user CargoShip runs as: %w", err)
	}
	// A zero Token is CheckTokenMembership's NULL: the thread's effective
	// token, in which an unelevated administrator's Administrators SID is
	// deny-only, so not a member.
	return ownerMismatch(owner, user.User.Sid, windows.Token(0).IsMember), nil
}

// ownerReason is untrustedConfig of a file owned by owner, read by user,
// with isMember whether the reader's token is a member of a group.
func ownerReason(owner, user *windows.SID, isMember func(*windows.SID) (bool, error)) string {
	if who := ownerMismatch(owner, user, isMember); who != "" {
		return ownerAdvice(who)
	}
	return ""
}

// ownerAdvice is the reason the search skips a file owned by someone else,
// of which who is ownerMismatch.
func ownerAdvice(who string) string {
	return "it is " + who + ": move its settings to ~/.cargoship.yaml if you trust them"
}

// ownerMismatch says that owner, not user, owns a file, "owned by ..., not
// by you (...)", with isMember whether the reader's token is a member of a
// group: "" when user may read it as theirs.
func ownerMismatch(owner, user *windows.SID, isMember func(*windows.SID) (bool, error)) string {
	if owner.Equals(user) {
		return ""
	}
	if owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		if member, err := isMember(owner); err == nil && member {
			return ""
		}
	}
	return fmt.Sprintf("owned by %s, not by you (%s)", accountName(owner), accountName(user))
}

// accountName returns the account sid names, DOMAIN\name, or the SID itself
// when it can't be looked up.
func accountName(sid *windows.SID) string {
	account, domain, _, err := sid.LookupAccount("")
	switch {
	case err != nil || account == "":
		return sid.String()
	case domain != "":
		return domain + `\` + account
	}
	return account
}

// keepOwner gives the file writeFileAtomic renames into place the owner of
// the one it replaces, under sudo (#2709 review round 7, 2), where a file has
// a uid: not here.
func keepOwner(_ string, _ os.FileInfo, _ int, _ func(name string, uid, gid int) error) error {
	return nil
}

// sharedDir reports whether a user other than you can put a link at a path
// in directory dir while config --edit's editor runs (#2709 review round 7,
// 1). Windows has no mode bits CargoShip reads, and a symbolic link there takes a privilege to make, so the
// editor edits the file itself, as v0.54.0 had it.
func sharedDir(string) bool {
	return false
}
