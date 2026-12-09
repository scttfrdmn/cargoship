//go:build windows

package manifest

import (
	"path/filepath"
	"strings"
	"syscall"
)

// SupersededDifference is how an older version's name and a newer one can
// differ and still be one file on a destination: the reason ErrSupersededNames
// and the restore summary give (#1043). On Windows a name's trailing dots and
// spaces are dropped too (#1621 item 1).
const SupersededDifference = "case, Unicode normalization, or trailing dots and spaces"

// rootName is the path the destination's os.Root opens for out, a path
// under destDir (#1621 item 1). os.Root cleans each path it opens with
// GetFullPathName, behind the prefix \\?\?\ (os.rootCleanPath), and so does
// rootName. That drops a name's trailing dots and spaces, so report.txt and
// report.txt., two files on a Linux or macOS source, are one file here, and
// d./f.txt is d/f.txt. A path rootName can't clean as os.Root does is out.
func rootName(destDir, out string) string {
	rel, err := filepath.Rel(destDir, out)
	if err != nil || strings.ContainsRune(rel, '?') {
		return out
	}
	const prefix = `\\?\?\`
	cleaned, err := syscall.FullPath(prefix + rel)
	if err != nil {
		return out
	}
	name, ok := strings.CutPrefix(cleaned, prefix)
	if !ok || name == "" {
		return out
	}
	return filepath.Join(destDir, name)
}

// unwritableName is why Windows can't create out, the path under destDir a
// restore writes entryPath at, or nil (#2072). Such a file failed partway,
// with an error that didn't say why. A directory whose name ends in a space
// was made without it, and the open of the file's temporary name under it,
// which kept it, wasn't found; a device name (CON, and on Windows before 11
// aux.c) or a colon failed with os.Root's "path escapes from parent". Each
// is refused now before anything is written for it, with the rule it breaks
// and a way to restore it.
func unwritableName(destDir, out, entryPath string) error {
	rel, err := filepath.Rel(destDir, out)
	if err != nil {
		return nil
	}
	names := strings.Split(rel, `\`)
	for i, name := range names {
		dir := i < len(names)-1
		if rule := windowsCharRule(name); rule != "" {
			return windowsUnwritable(entryPath, name, rule, dir)
		}
		if !filepath.IsLocal(name) { // a device name, as os.Root and this Windows read one
			return windowsUnwritable(entryPath, name, windowsDeviceRule, dir)
		}
	}
	// A directory os.Root names one way when it makes it, at the end of a
	// path, and another when it opens a path under it (rootName).
	whole := rootName(destDir, out)
	for i := 1; i < len(names); i++ {
		made := rootName(destDir, filepath.Join(append([]string{destDir}, names[:i]...)...))
		if !strings.HasPrefix(whole, made+`\`) {
			return windowsUnwritable(entryPath, names[i-1], windowsSpaceRule, true)
		}
	}
	return nil
}
