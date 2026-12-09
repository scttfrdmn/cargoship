package manifest

import (
	"fmt"
	"strings"
)

// windowsCharRule is the Windows rule name, one name of a path, breaks by a
// character it holds, as a clause about it, or "" (#2072). Windows allows none
// of < > : " | ? * nor a control character in a file or directory name, and
// a Linux or macOS source can hold any of them.
func windowsCharRule(name string) string {
	for _, r := range name {
		switch {
		case r < 0x20:
			return fmt.Sprintf("holds a control character (%U), which Windows doesn't allow in a name", r)
		case r == ':':
			return "holds a colon, which Windows reads as a drive or a stream"
		case strings.ContainsRune(`<>"|?*`, r):
			return fmt.Sprintf("holds %q, which Windows doesn't allow in a name", r)
		}
	}
	return ""
}

// windowsDeviceRule is the clause windowsUnwritable gives a name Windows
// reserves for a device.
const windowsDeviceRule = "is one Windows reserves for a device (CON, PRN, AUX, NUL, COM1-9, LPT1-9, CONIN$, " +
	"CONOUT$, and before Windows 11 one with an extension too)"

// windowsSpaceRule is the clause windowsUnwritable gives a directory name
// that ends in a space.
const windowsSpaceRule = "ends in a space, which Windows drops when it makes the directory and keeps when it opens " +
	"a file under it"

// unwritableError is a restore's refusal of a path the destination can't
// create (#2072).
type unwritableError struct{ msg string }

func (e *unwritableError) Error() string { return e.msg }

// windowsUnwritable is the error of a restore of entryPath, which Windows
// can't create, as name, one of the names of its path, breaks a rule (rule, a
// clause about it). dir is whether name is a directory's, which --flatten
// leaves out of the path, so the error offers it (#2072).
func windowsUnwritable(entryPath, name, rule string, dir bool) error {
	what, how := "file name", "restore it on Linux or macOS"
	if dir {
		what, how = "directory name", "restore it with --flatten, which leaves its directories out, or on Linux or macOS"
	}
	return &unwritableError{fmt.Sprintf("refusing to restore %q: Windows can't create it: the %s %q %s; %s",
		entryPath, what, name, rule, how)}
}
