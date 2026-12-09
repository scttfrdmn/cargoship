package manifest

import (
	"fmt"
	"strings"
)

// The rules of a name Windows can't create, as pure functions of the name,
// tested on every OS (#2072, #2092 review L3). On Windows unwritableName
// applies them, then asks the running Windows (filepath.IsLocal and
// rootName) about a rule that depends on its version, as a device name with
// an extension does.

// windowsCharRule is the Windows rule name, one name of a path, breaks by a
// character it holds, as a clause about it, or "" (#2072). Windows allows none
// of < > : " | ? * nor a control character in a file or directory name, and
// a Linux or macOS source can hold any of them. It reads a backslash as a
// separator between names, so a\b.txt from such a source restored as
// a/b.txt (#2092 review, L1).
func windowsCharRule(name string) string {
	for _, r := range name {
		switch {
		case r < 0x20:
			return fmt.Sprintf("holds a control character (%U), which Windows doesn't allow in a name", r)
		case r == ':':
			return "holds a colon, which Windows reads as a drive or a stream"
		case r == '\\':
			return "holds a backslash, which Windows reads as a separator between names"
		case strings.ContainsRune(`<>"|?*`, r):
			return fmt.Sprintf("holds %q, which Windows doesn't allow in a name", r)
		}
	}
	return ""
}

// windowsDeviceRule is the clause windowsUnwritable gives a name Windows
// reserves for a device.
const windowsDeviceRule = "is one Windows reserves for a device (CON, PRN, AUX, NUL, COM1-9, COM¹-³, LPT1-9, " +
	"LPT¹-³, CONIN$ or CONOUT$, with any spaces or dots after it, and before Windows 11 with an extension too)"

// windowsDeviceName reports whether Windows reserves name for a device:
// always, on every version, for a device name alone, with any spaces or
// dots after it (CON, "CON ", COM¹), or withExt, for a device name with an
// extension (aux.c), which only a Windows before 11 reserves. Names are
// compared without case, as Windows compares them, and as
// internal/filepathlite's isReservedName reads them.
func windowsDeviceName(name string) (always, withExt bool) {
	base := strings.TrimRight(name, ". ") // Windows drops a name's trailing dots and spaces
	stem, _, dotted := strings.Cut(base, ".")
	if !windowsDeviceBase(strings.TrimRight(stem, " ")) {
		return false, false
	}
	return !dotted, dotted
}

// windowsDeviceBase reports whether s, a name without its extension, is one
// Windows reserves for a device.
func windowsDeviceBase(s string) bool {
	u := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		return r
	}, s)
	switch u {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(u) < 4 || u[:3] != "COM" && u[:3] != "LPT" {
		return false
	}
	switch n := u[3:]; n {
	case "¹", "²", "³": // superscript digits are digits to Windows
		return true
	default:
		return len(n) == 1 && n[0] >= '1' && n[0] <= '9'
	}
}

// windowsDirTrailRule is the clause about name, a directory's, when Windows
// names that directory one way when it makes it and another when it opens a
// file under it, or "" (#2072, #2092 review L2). Windows drops every
// trailing dot and space of a path's last name, as when it makes a
// directory. Of a name before it, as when it opens a file under one, it
// drops only a single final dot, one no other dot comes before. So "d " is
// made as d, but d \f.txt is looked for in "d "; d.. is made as d, but
// d..\f.txt is looked for in d.., as the Windows smoke run shows; and d. is
// d both ways.
func windowsDirTrailRule(name string) string {
	made := strings.TrimRight(name, ". ")
	opened := name
	if strings.HasSuffix(name, ".") && !strings.HasSuffix(name, "..") {
		opened = name[:len(name)-1]
	}
	if made == opened {
		return ""
	}
	if made == "" {
		return "is only dots and spaces, which Windows drops when it makes a directory"
	}
	return fmt.Sprintf("ends in %q: Windows makes it as %q, but looks for a file under it in %q",
		name[len(made):], made, opened)
}

// backslashName is the name that holds a backslash of entryPath, a path a
// Linux or macOS source recorded, among the names a restore writes it under
// (its last restored names, as many as restoreSegments gives), or "". dir is
// whether it is a directory's name (#2092 review, L1).
func backslashName(entryPath string, restored int) (name string, dir bool) {
	names := strings.Split(entryPath, "/")
	last := -1
	for i := len(names) - 1; i >= 0 && restored > 0; i-- {
		n := names[i]
		if n == "" || n == "." || n == ".." {
			continue
		}
		if last < 0 {
			last = i
		}
		if strings.ContainsRune(n, '\\') {
			return n, i < last
		}
		restored--
	}
	return "", false
}

// unwritableError is a restore's refusal of a path the destination can't
// create (#2072).
type unwritableError struct{ msg string }

func (e *unwritableError) Error() string { return e.msg }

// windowsUnwritable is the error of a restore of entryPath, which Windows
// can't create, as name, one of the names of its path, breaks a rule (rule, a
// clause about it). dir is whether name is a directory's, which --flatten
// leaves out of the path. The error offers it when flatten is set, as a
// restore that has --flatten (restore, download) sets it (#2072). shell and
// browse have none (#2092 review).
func windowsUnwritable(entryPath, name, rule string, dir, flatten bool) error {
	what, how := "file name", "restore it on Linux or macOS"
	if dir {
		what = "directory name"
		if flatten {
			how = "restore it with --flatten, which leaves its directories out, or on Linux or macOS"
		}
	}
	return &unwritableError{fmt.Sprintf("refusing to restore %q: Windows can't create it: the %s %q %s; %s",
		entryPath, what, name, rule, how)}
}
