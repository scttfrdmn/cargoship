//go:build windows

package config

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// cwdOpenFlags are the flags the search opens a config file in the working
// directory with.
const cwdOpenFlags = os.O_RDONLY

// untrustedConfig says why the config file f in the working directory, open,
// must not be read, or "" when it may be (#2709). On Windows that is when
// its owner, read from the open handle, isn't the user CargoShip runs as,
// nor the Administrators group with that user an elevated member of it, as
// git for Windows has it for a repository: an elevated administrator's
// files are owned by that group.
//
// Windows has no group or other write bits, and its ACLs aren't checked: a
// file of the user's own that its ACL lets others write to is read.
func untrustedConfig(f *os.File, _ os.FileInfo) string {
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Sprintf("CargoShip can't read its owner (%v)", err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return fmt.Sprintf("CargoShip can't read its owner (%v)", err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Sprintf("CargoShip can't read the user it runs as (%v)", err)
	}
	// A zero Token is CheckTokenMembership's NULL: the thread's effective
	// token, in which an unelevated administrator's Administrators SID is
	// deny-only, so not a member.
	return ownerReason(owner, user.User.Sid, windows.Token(0).IsMember)
}

// ownerReason is untrustedConfig of a file owned by owner, read by user,
// with isMember whether the reader's token is a member of a group.
func ownerReason(owner, user *windows.SID, isMember func(*windows.SID) (bool, error)) string {
	if owner.Equals(user) {
		return ""
	}
	if owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		if member, err := isMember(owner); err == nil && member {
			return ""
		}
	}
	return fmt.Sprintf("it is owned by %s, not by you (%s): move its settings to ~/.cargoship.yaml if you trust them",
		accountName(owner), accountName(user))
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
