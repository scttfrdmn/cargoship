package manifest

import (
	"fmt"
	"strings"
)

// restoreTempHexDigits is how many hex digits a restore's temporary file name
// carries between restoreTempPrefix and ".tmp": createAtomic and probeWrite
// draw 12 random bytes and hex-encode them.
const restoreTempHexDigits = 24

// IsRestoreTempName reports whether name, a base name, is of the exact form a
// restore or download names the temporary file it writes a file to before it
// renames it into place: ".cargoship-restore-", 24 lower-case hex digits,
// ".tmp" (#2660). A restore stopped before it could remove it (killed, say)
// left it, full-size, in its destination, and a later upload or sync of that
// directory backed it up as a source file. The scans leave a
// regular file of this name out, and name it. Nothing broader is left out: a
// name with another digit count, upper-case digits or another suffix is any
// file's, and is backed up. Renaming a file of this name backs it up.
func IsRestoreTempName(name string) bool {
	digits, ok := strings.CutPrefix(name, restoreTempPrefix)
	if !ok {
		return false
	}
	digits, ok = strings.CutSuffix(digits, ".tmp")
	if !ok || len(digits) != restoreTempHexDigits {
		return false
	}
	for i := range len(digits) {
		if c := digits[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RestoreTempNote is the line a scan writes for path, a regular file it
// leaves out for IsRestoreTempName (#2660): the whole of what it says, so
// every command that scans says the same.
func RestoreTempNote(path string) string {
	return fmt.Sprintf("⚠️  Not backing up %q: its name is that of a temporary file a stopped restore or download left; "+
		"if it is yours, rename it to back it up (#2660)\n", path)
}
