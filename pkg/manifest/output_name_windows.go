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
